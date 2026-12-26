package runtime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"golang.org/x/net/quic"
)

// Call only in a test subprocess with x509usefallbackroots enabled.
func managedTestIssuer(t *testing.T) func(uint64, x509.Certificate) (*v1.CertificateSyncCommand, tls.Certificate) {
	t.Helper()
	pub, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "rotation test CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(authority)
	x509.SetFallbackRoots(roots)
	return func(version uint64, leaf x509.Certificate) (*v1.CertificateSyncCommand, tls.Certificate) {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf.SerialNumber = big.NewInt(int64(version + 10))
		leaf.NotBefore, leaf.NotAfter = ca.NotBefore, ca.NotAfter
		leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		der, err := x509.CreateCertificate(rand.Reader, &leaf, authority, pub, caKey)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		pk, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		chain := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		private := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})
		pair, err := tls.X509KeyPair(chain, private)
		if err != nil {
			t.Fatal(err)
		}
		return &v1.CertificateSyncCommand{CertificateID: "cert_edge", Version: version, LeafSHA256: fingerprint(cert), FullchainPem: string(chain), PrivkeyPem: string(private), Engines: []*v1.CertificateEngineTarget{}}, pair
	}
}

// Isolate fallback roots in a child process. The real verifier and QUIC client
// exercise their normal system trust checks without modifying the host trust store.
func TestPanelCertificateRotation(t *testing.T) {
	if os.Getenv("VIORKA_TEST_ROTATION_CHILD") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPanelCertificateRotation$")
		cmd.Env = append(os.Environ(), "VIORKA_TEST_ROTATION_CHILD=1", "GODEBUG=x509usefallbackroots=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("rotation: %v\n%s", err, output)
		}
		return
	}
	issue := managedTestIssuer(t)
	makeCertificate := func(v uint64) (*v1.CertificateSyncCommand, tls.Certificate) {
		return issue(v, x509.Certificate{DNSNames: []string{"one.example", "two.example", "*.jp.example", "jp.example"}})
	}
	old, pair1 := makeCertificate(1)
	next, pair2 := makeCertificate(2)
	third, _ := makeCertificate(3)
	var served atomic.Pointer[tls.Certificate]
	served.Store(&pair1)
	var endpoints []*quic.Endpoint
	for range 2 {
		e, err := quic.Listen("udp4", "127.0.0.1:0", &quic.Config{TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{"h3"}, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return served.Load(), nil }}})
		if err != nil {
			t.Fatal(err)
		}
		endpoints = append(endpoints, e)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			e.Close(ctx)
		})
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VIORKA_ENGINE_TLS_DIR", filepath.Join(root, "certs"))
	m := newManagedWithMockVersion()
	m.openrc = false
	m.supported = func() bool { return true }
	m.root = filepath.Join(root, "engines")
	m.units = filepath.Join(root, "units")
	dir := filepath.Join(m.root, "xray")
	for _, d := range []string{dir, m.units} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, leaf := range map[string]x509.Certificate{
		"CA leaf":    {DNSNames: []string{"one.example"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign},
		"no DNS SAN": {Subject: pkix.Name{CommonName: "one.example"}},
	} {
		t.Run(name, func(t *testing.T) {
			material, _ := issue(7, leaf)
			if r := m.SyncCertificate(t.Context(), material); r.ErrorCode != "cert_invalid_payload" || r.StagedVersion != 0 {
				t.Fatal("staged unsuitable leaf", r.ErrorCode)
			}
		})
	}
	if err := verifyCertificate([]byte(old.FullchainPem), []byte(old.PrivkeyPem), "one.example", ""); err == nil {
		t.Fatal("accepted an unpinned certificate")
	}
	if r := m.SyncCertificate(t.Context(), old); r.ErrorCode != "" || r.StagedVersion != 1 || r.ActiveVersion != 0 {
		t.Fatalf("stage: %+v", r)
	}
	// Check the actual QUIC handshake for a service-specific DNS name on a
	// shared certificate, independently of the optional native engine fixtures.
	for _, tc := range []struct{ protocol, name string }{
		{"hysteria2", "osaka.jp.example"}, {"tuic", "jp.example"},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			svc := &v1.EngineService{ID: "service", Name: "service", Enabled: true, Protocol: tc.protocol, ListenHost: "127.0.0.1", ListenPort: uint64(endpoints[0].LocalAddr().Port()), ServerName: tc.name, CertificateID: old.CertificateID, CertificateSource: "panel", CertificateVersion: &old.Version, CertificateSHA256: old.LeafSHA256, Password: "fixture"}
			if tc.protocol == "tuic" {
				svc.Uuid = "12345678-1234-4234-8234-123456789012"
			}
			cmd := renderCommand(t, "sing-box")
			cmd.Services = []*v1.EngineService{svc}
			cfg, err := Render(cmd)
			if err != nil || !bytes.Contains(cfg, []byte(versionDirectory(old.CertificateID, 1))) || !bytes.Contains(cfg, []byte(tc.name)) {
				t.Fatal("missing panel certificate path or SNI", err)
			}
			if err := validateCertificate(svc); err != nil {
				t.Fatal(err)
			}
			if fp, err := probeCertificate(t.Context(), svc.ListenHost, svc); err != nil || fp != old.LeafSHA256 {
				t.Fatal("unverified QUIC handshake", err)
			}
			for _, change := range []func(*v1.EngineService){
				func(s *v1.EngineService) { s.ServerName = "nested.osaka.jp.example" },
				func(s *v1.EngineService) { s.ServerName = "other.example" },
				func(s *v1.EngineService) { s.CertificateSHA256 = next.LeafSHA256 },
				func(s *v1.EngineService) { s.CertificateSource = "local" },
				func(s *v1.EngineService) { s.CertificateVersion = nil },
			} {
				bad := *svc
				change(&bad)
				if validateCertificate(&bad) == nil {
					t.Fatal("invalid panel certificate accepted")
				}
			}
		})
	}
	info, err := os.Stat(filepath.Join(versionDirectory(old.CertificateID, 1), "privkey.pem"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("private key permissions", err)
	}
	conflict := *next
	conflict.Version = 1
	if r := m.SyncCertificate(t.Context(), &conflict); r.ErrorCode != "cert_revision_mismatch" {
		t.Fatal("overwrote immutable version")
	}
	command := v1.EngineCommand{Name: "xray", Version: v1.EngineMinimumVersion("xray"), Revision: 7, RunIntent: "running"}
	for i, name := range []string{"one", "two"} {
		s := &v1.EngineService{ID: name, Name: name, Enabled: true, Protocol: "hysteria2", ListenHost: "127.0.0.1", ListenPort: uint64(endpoints[i].LocalAddr().Port()), ServerName: name + ".example", CertificateID: old.CertificateID, CertificateSource: "panel", CertificateVersion: &old.Version, CertificateSHA256: old.LeafSHA256, Password: "fixture"}
		command.Services = append(command.Services, s)
	}
	cfg, err := Render(command)
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{filepath.Join(dir, "config.json"): cfg, filepath.Join(dir, "xray"): []byte("fixture"), m.unitPath("xray"): m.unit("xray", dir)} {
		mode := os.FileMode(0600)
		if filepath.Base(path) == "xray" {
			mode = 0700
		}
		if err = os.WriteFile(path, data, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err = m.save(t.Context(), "xray", managedState{EngineID: "engine", Command: command, Installed: true}); err != nil {
		t.Fatal(err)
	}
	active := true
	restarts := 0
	m.readSupervisor = func(_ context.Context, w io.Writer, _ string, _ ...string) error {
		status := "inactive"
		if active {
			status = "active"
		}
		_, err := fmt.Fprintf(w, "ActiveState=%s\nFragmentPath=%s\nDropInPaths=\nNeedDaemonReload=no\n", status, m.unitPath("xray"))
		return err
	}
	m.run = func(_ context.Context, path string, args ...string) error {
		if path != systemctl() {
			return nil
		}
		switch args[0] {
		case "restart":
			restarts++
			raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
			if err != nil {
				return err
			}
			if bytes.Contains(raw, []byte("/v1/")) {
				served.Store(&pair1)
			} else {
				served.Store(&pair2)
			} // v3 intentionally serves stale v2
		case "is-active":
		default:
			t.Fatalf("unexpected supervisor change: %v", args)
		}
		return nil
	}
	target := &v1.CertificateEngineTarget{EngineID: "engine", Name: "xray", ExpectedRevision: 7, RunIntent: "running", ServiceIds: []string{"one", "two"}}
	next.Engines = []*v1.CertificateEngineTarget{target}
	if r := m.SyncCertificate(t.Context(), next); r.ErrorCode != "" || r.ActiveVersion != 2 || r.ObservedLeafSHA256 != next.LeafSHA256 || restarts != 1 {
		t.Fatalf("rotation: %+v restarts=%d", r, restarts)
	}
	inspection, code := m.InspectCertificate(t.Context(), old.CertificateID, true)
	if code != "" || len(inspection.Certificates[0].Engines) != 1 {
		t.Fatal("inspection", code)
	}
	for _, s := range inspection.Certificates[0].Engines[0].Services {
		if !s.HandshakeVerified || s.ObservedLeafSHA256 != next.LeafSHA256 || s.ConfiguredVersion != 2 || s.ConfiguredLeafSHA256 != next.LeafSHA256 {
			t.Fatalf("bad inspection: %+v", s)
		}
	}
	if r := m.SyncCertificate(t.Context(), next); r.ErrorCode != "" || restarts != 1 {
		t.Fatal("duplicate restarted engine")
	}
	old.Engines = []*v1.CertificateEngineTarget{target, {EngineID: "absent", Name: "sing-box", ExpectedRevision: 1, RunIntent: "running", ServiceIds: []string{"missing"}}}
	if r := m.SyncCertificate(t.Context(), old); r.ErrorCode == "" || !r.RolledBack || !r.Engines[0].RolledBack || r.Engines[0].Applied || r.Engines[0].Services[0].ObservedLeafSHA256 != next.LeafSHA256 || r.ActiveVersion != 0 || restarts != 3 {
		t.Fatalf("previous engine left on partial rotation: %+v restarts=%d", r, restarts)
	}
	third.Engines = next.Engines
	if r := m.SyncCertificate(t.Context(), third); r.ErrorCode != "cert_handshake_mismatch" || !r.RolledBack || r.ActiveVersion != 2 || r.ObservedLeafSHA256 != next.LeafSHA256 || restarts != 5 {
		t.Fatalf("rollback: %+v restarts=%d", r, restarts)
	}
	state, err := m.state("xray")
	if err != nil || *state.Command.Services[0].CertificateVersion != 2 {
		t.Fatal("rollback replaced published command", err)
	}
	active = false
	if r := m.SyncCertificate(t.Context(), third); r.ErrorCode != "" || r.Engines[0].Status != "stopped" || r.Engines[0].Services[0].HandshakeVerified || restarts != 5 {
		t.Fatalf("stopped rotation: %+v", r)
	}
	inspection, code = m.InspectCertificate(t.Context(), old.CertificateID, true)
	if code != "" || !slices.Equal(inspection.Certificates[0].StagedVersions, []uint64{1, 2, 3}) || inspection.Certificates[0].StagedMaterials[2].LeafSHA256 != third.LeafSHA256 {
		t.Fatal("staged versions", code)
	}
	if inspection.Certificates[0].Engines[0].Services[0].ConfiguredLeafSHA256 != third.LeafSHA256 || inspection.Certificates[0].Engines[0].Services[0].HandshakeVerified {
		t.Fatal("stopped proof mixed with live TLS")
	}
	fourth, pair4 := makeCertificate(4)
	if r := m.SyncCertificate(t.Context(), fourth); r.ErrorCode != "" {
		t.Fatal(r.ErrorCode)
	}
	versions, err := certificateVersions(old.CertificateID, false)
	if err != nil || !slices.Equal(versions, []uint64{2, 3, 4}) {
		t.Fatal("retention", versions, err)
	}
	// Same configured version with different files must be visible on inspect.
	path := versionDirectory(old.CertificateID, 3)
	if err = os.WriteFile(filepath.Join(path, "fullchain.pem"), []byte(next.FullchainPem), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(path, "privkey.pem"), []byte(next.PrivkeyPem), 0600); err != nil {
		t.Fatal(err)
	}
	inspection, code = m.InspectCertificate(t.Context(), old.CertificateID, true)
	if code != "" || inspection.Certificates[0].Engines[0].Services[0].ConfiguredLeafSHA256 != next.LeafSHA256 {
		t.Fatal("same-number/different-material observation", code)
	}

	// A broken old file cannot prevent replacing it with a verified renewal.
	fourth.Engines = next.Engines
	if r := m.SyncCertificate(t.Context(), fourth); r.ErrorCode != "" || r.ActiveVersion != 4 {
		t.Fatal("could not replace invalid previous material", r.ErrorCode)
	}
	active = true
	served.Store(&pair4)
	fifth, _ := makeCertificate(5)
	fifth.RevokedVersions = []uint64{4}
	fifth.Engines = next.Engines
	before := restarts
	if r := m.SyncCertificate(t.Context(), fifth); r.ErrorCode != "cert_rollback_failed" || r.RolledBack || r.Engines[0].Status != "degraded" || restarts != before+1 {
		t.Fatalf("reload of revoked previous version: %+v", r)
	}

}

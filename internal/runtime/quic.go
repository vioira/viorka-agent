package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"golang.org/x/net/quic"
)

// The administrator provisions this directory locally. Only a validated alias
// crosses the wire. The engine reads the same files as the preflight check.
func certificateDirectory() string {
	if dir := os.Getenv("VIORKA_ENGINE_TLS_DIR"); filepath.IsAbs(dir) {
		return dir
	}
	return "/etc/viorka-agent/certificates"
}

func SupportsQUIC() bool {
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0"} {
		conn, err := net.ListenPacket("udp", addr)
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

func certificatePaths(id string) (string, string) {
	dir := filepath.Join(certificateDirectory(), id)
	return filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
}

func readCertificateFile(path string, private bool) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 || private && info.Mode().Perm()&0077 != 0 {
		return nil, os.ErrPermission
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, os.ErrPermission
	}
	const limit = 128 << 10
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(b) > limit {
		return nil, os.ErrInvalid
	}
	return b, err
}

func serviceCertificatePaths(s *v1.EngineService) (string, string) {
	if s.CertificateSource == "panel" {
		dir := versionDirectory(s.CertificateID, *s.CertificateVersion)
		return filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
	}
	return certificatePaths(s.CertificateID)
}

func validateCertificate(s *v1.EngineService) error {
	cert, key := serviceCertificatePaths(s)
	dirs := []string{certificateDirectory(), filepath.Dir(cert)}
	if s.CertificateSource == "panel" {
		dirs = append(dirs, filepath.Dir(filepath.Dir(cert)), panelCertificateDirectory())
	}
	for _, dir := range dirs {
		if err := checkCertificateDirectory(dir); err != nil {
			return err
		}
	}
	chain, err := readCertificateFile(cert, false)
	if err != nil {
		return err
	}
	secret, err := readCertificateFile(key, true)
	if err != nil {
		return err
	}
	return verifyCertificate(chain, secret, s.ServerName, s.CertificateSHA256)
}

func verifyCertificate(chain, secret []byte, sni, digest string) error {
	pair, err := tls.X509KeyPair(chain, secret)
	if err != nil {
		return err
	}
	leaf := pair.Leaf
	if leaf == nil {
		leaf, err = x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return err
		}
	}
	now := time.Now()
	if digest != "" {
		if leaf.IsCA || len(leaf.DNSNames) == 0 || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
			return errors.New("invalid managed server certificate")
		}
		if fingerprint(leaf) != digest || len(pair.Certificate) > 8 {
			return errors.New("invalid managed certificate chain")
		}
		// Panel publishes canonical PEM. Reject surrounding text, extra keys and
		// unordered chains instead of allowing the TLS parser to ignore them.
		var canonical []byte
		child := leaf
		for i, raw := range pair.Certificate {
			if i > 0 {
				parent, err := x509.ParseCertificate(raw)
				if err != nil || child.CheckSignatureFrom(parent) != nil {
					return errors.New("invalid managed certificate chain")
				}
				child = parent
			}
			canonical = append(canonical, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw})...)
		}
		block, rest := pem.Decode(secret)
		if !bytes.Equal(chain, canonical) || block == nil || len(rest) != 0 || len(block.Headers) != 0 || !bytes.Equal(secret, pem.EncodeToMemory(block)) {
			return errors.New("invalid managed certificate PEM")
		}
		// Validate the declared key format as the generic TLS parser also accepts
		// private keys wrapped in an unrelated PEM label.
		switch block.Type {
		case "PRIVATE KEY":
			_, err = x509.ParsePKCS8PrivateKey(block.Bytes)
		case "RSA PRIVATE KEY":
			_, err = x509.ParsePKCS1PrivateKey(block.Bytes)
		case "EC PRIVATE KEY":
			_, err = x509.ParseECPrivateKey(block.Bytes)
		default:
			return errors.New("invalid managed private key label")
		}
		if err != nil {
			return errors.New("invalid managed private key encoding")
		}
	}
	pool := x509.NewCertPool()
	for _, raw := range pair.Certificate[1:] {
		cert, err := x509.ParseCertificate(raw)
		if err != nil {
			return err
		}
		pool.AddCert(cert)
	}
	_, err = leaf.Verify(x509.VerifyOptions{DNSName: sni, Intermediates: pool, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err
}

func fingerprint(leaf *x509.Certificate) string {
	sum := sha256.Sum256(leaf.Raw)
	return hex.EncodeToString(sum[:])
}

func quicInbound(engine string, s *v1.EngineService) map[string]any {
	cert, key := serviceCertificatePaths(s)
	if engine == "xray" {
		return map[string]any{"tag": s.ID, "listen": s.ListenHost, "port": s.ListenPort, "protocol": "hysteria",
			"settings":       map[string]any{"version": 2, "users": []any{map[string]any{"auth": s.Password}}},
			"streamSettings": map[string]any{"network": "hysteria", "hysteriaSettings": map[string]any{"version": 2}, "security": "tls", "tlsSettings": map[string]any{"alpn": []string{"h3"}, "certificates": []any{map[string]any{"certificateFile": cert, "keyFile": key}}}}}
	}
	user := map[string]any{"password": s.Password}
	if s.Protocol == "tuic" {
		user["uuid"] = s.Uuid
	}
	return map[string]any{"tag": s.ID, "type": s.Protocol, "listen": s.ListenHost, "listen_port": s.ListenPort, "users": []any{user}, "tls": map[string]any{"enabled": true, "server_name": s.ServerName, "alpn": []string{"h3"}, "certificate_path": cert, "key_path": key}}
}

func checkQUIC(ctx context.Context, host string, s *v1.EngineService) error {
	_, err := probeCertificate(ctx, host, s)
	return err
}
func probeCertificate(ctx context.Context, host string, s *v1.EngineService) (string, error) {
	conf := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: s.ServerName, NextProtos: []string{"h3"}}
	var observed atomic.Pointer[string]
	conf.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return errors.New("missing QUIC certificate")
		}
		digest := fingerprint(state.PeerCertificates[0])
		observed.Store(&digest)
		if s.CertificateSource == "panel" && digest != s.CertificateSHA256 {
			return errors.New("QUIC certificate fingerprint mismatch")
		}
		return nil
	}
	err := dialQUIC(ctx, host, s.ListenPort, conf)
	if value := observed.Load(); value != nil {
		return *value, err
	}
	return "", err
}

func dialQUIC(ctx context.Context, host string, port uint64, config *tls.Config) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ip := net.ParseIP(host)
	if ip == nil {
		return errors.New("invalid listen address")
	}
	network, local := "udp4", "127.0.0.1:0"
	if ip.To4() == nil {
		network, local = "udp6", "[::]:0"
	} else if !ip.IsLoopback() {
		local = "0.0.0.0:0"
	}
	endpoint, err := quic.Listen(network, local, nil)
	if err != nil {
		return err
	}
	defer func() { cancel(); endpoint.Close(ctx) }()
	conn, err := endpoint.Dial(ctx, network, net.JoinHostPort(host, strconv.FormatUint(port, 10)), &quic.Config{TLSConfig: config})
	if err == nil {
		conn.Abort(nil)
	}
	return err
}

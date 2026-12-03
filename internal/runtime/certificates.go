package runtime

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// The reserved directory cannot collide with a legacy local certificate alias.
func panelCertificateDirectory() string { return filepath.Join(certificateDirectory(), ".panel") }
func versionDirectory(id string, version uint64) string {
	return filepath.Join(panelCertificateDirectory(), id, "v"+strconv.FormatUint(version, 10))
}
func checkCertificateDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 {
		return os.ErrPermission
	}
	return nil
}

func certificateVersions(id string, cleanInterrupted bool) ([]uint64, error) {
	versions := []uint64{}
	path := filepath.Join(panelCertificateDirectory(), id)
	for _, ancestor := range []string{certificateDirectory(), panelCertificateDirectory(), path} {
		err := checkCertificateDirectory(ancestor)
		if errors.Is(err, os.ErrNotExist) {
			return versions, nil
		}
		if err != nil {
			return nil, err
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(129)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > 128 {
		return nil, os.ErrInvalid
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".pending-") {
			if cleanInterrupted && os.RemoveAll(filepath.Join(path, entry.Name())) != nil {
				return nil, os.ErrPermission
			}
			continue
		}
		n, err := strconv.ParseUint(strings.TrimPrefix(entry.Name(), "v"), 10, 64)
		if err != nil || n == 0 || n > 1<<53-1 || entry.Name() != "v"+strconv.FormatUint(n, 10) || !entry.IsDir() {
			return nil, os.ErrInvalid
		}
		if err = checkCertificateDirectory(filepath.Join(path, entry.Name())); err != nil {
			return nil, err
		}
		versions = append(versions, n)
	}
	slices.Sort(versions)
	return versions, nil
}

// Publish a complete pair in one rename. Reusing a version requires the same bytes,
// including the chain, since renewals can retain the same leaf and rotate intermediates.
func (m *Managed) stageCertificate(ctx context.Context, c *v1.CertificateSyncCommand) string {
	if verifyCertificate([]byte(c.FullchainPem), []byte(c.PrivkeyPem), "", c.LeafSHA256) != nil {
		return "cert_invalid_payload"
	}
	// The standard parent can be missing on agents installed without legacy QUIC certificates.
	if err := os.MkdirAll(filepath.Dir(certificateDirectory()), 0755); err != nil {
		return "cert_io_failed"
	}
	for _, dir := range []string{certificateDirectory(), panelCertificateDirectory(), filepath.Join(panelCertificateDirectory(), c.CertificateID)} {
		if err := os.Mkdir(dir, 0700); err == nil {
			if syncEngineDir(filepath.Dir(dir)) != nil {
				return "cert_io_failed"
			}
		} else if !os.IsExist(err) {
			return "cert_io_failed"
		}
		if err := checkCertificateDirectory(dir); err != nil {
			return "cert_io_failed"
		}
	}
	versions, err := certificateVersions(c.CertificateID, true)
	if err != nil {
		return "cert_io_failed"
	}
	target := versionDirectory(c.CertificateID, c.Version)
	if slices.Contains(versions, c.Version) {
		chain, x := readCertificateFile(filepath.Join(target, "fullchain.pem"), false)
		key, y := readCertificateFile(filepath.Join(target, "privkey.pem"), true)
		if x != nil || y != nil {
			return "cert_io_failed"
		}
		if string(chain) != c.FullchainPem || string(key) != c.PrivkeyPem {
			return "cert_revision_mismatch"
		}
		return ""
	}
	// Keep the newest three versions and every version referenced by a verified
	// engine configuration. If its state is indeterminate, leave all files intact.
	if len(versions) >= 3 {
		keep := map[uint64]bool{versions[len(versions)-1]: true, versions[len(versions)-2]: true}
		for _, engine := range []string{"sing-box", "xray"} {
			state, err := m.state(engine)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return "cert_io_failed"
			}
			if !state.Installed {
				continue
			}
			snapshot, code := m.observeManaged(ctx, engine, false)
			if code != "" || snapshot == nil {
				return "cert_result_unknown"
			}
			for _, svc := range snapshot.Command.Services {
				if svc.CertificateSource == "panel" && svc.CertificateID == c.CertificateID {
					keep[*svc.CertificateVersion] = true
				}
			}
		}
		for _, v := range versions {
			if !keep[v] && os.RemoveAll(versionDirectory(c.CertificateID, v)) != nil {
				return "cert_io_failed"
			}
		}
		if len(keep) >= 64 {
			return "cert_io_failed"
		}
	}
	parent := filepath.Dir(target)
	staging, err := os.MkdirTemp(parent, ".pending-")
	if err != nil {
		return "cert_io_failed"
	}
	defer os.RemoveAll(staging)
	if atomicEngineFile(filepath.Join(staging, "fullchain.pem"), []byte(c.FullchainPem), 0600) != nil ||
		atomicEngineFile(filepath.Join(staging, "privkey.pem"), []byte(c.PrivkeyPem), 0600) != nil ||
		os.Rename(staging, target) != nil || syncEngineDir(parent) != nil {
		return "cert_io_failed"
	}
	return ""
}

// InspectCertificate returns configuration metadata only after checking the managed
// unit, binary and active configuration. Disabled listeners have no handshake.
func (m *Managed) InspectCertificate(ctx context.Context, id string, probe bool) (*v1.CertificateInspectResult, string) {
	if !v1.ValidCertificateID(id) {
		return nil, "cert_invalid_payload"
	}
	if ctx.Err() != nil {
		return nil, "cert_result_unknown"
	}
	versions, err := certificateVersions(id, false)
	if err != nil {
		return nil, "cert_io_failed"
	}
	item := &v1.CertificateInspection{CertificateID: id, StagedVersions: versions, StagedMaterials: []*v1.CertificateStagedMaterial{}, Engines: []*v1.CertificateInspectEngine{}}
	digests := map[uint64]string{}
	for _, v := range versions {
		if ctx.Err() != nil {
			return nil, "cert_result_unknown"
		}
		dir := versionDirectory(id, v)
		if err := checkCertificateDirectory(dir); err != nil {
			return nil, "cert_io_failed"
		}
		chain, err := readCertificateFile(filepath.Join(dir, "fullchain.pem"), false)
		if err != nil {
			return nil, "cert_io_failed"
		}
		key, err := readCertificateFile(filepath.Join(dir, "privkey.pem"), true)
		if err != nil {
			return nil, "cert_io_failed"
		}
		pair, err := tls.X509KeyPair(chain, key)
		if err != nil {
			return nil, "cert_io_failed"
		}
		// This observation identifies the file even if it is expired or untrusted.
		// Its suitability for deployment is checked separately during apply and handshake.
		digest := sha256.Sum256(pair.Certificate[0])
		digests[v] = hex.EncodeToString(digest[:])
		item.StagedMaterials = append(item.StagedMaterials, &v1.CertificateStagedMaterial{Version: v, LeafSHA256: digests[v]})
	}
	for _, name := range []string{"sing-box", "xray"} {
		state, err := m.state(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, "cert_io_failed"
		}
		if !state.Installed || !hasCertificate(state.Command, id) {
			continue
		}
		snapshot, code := m.observeManaged(ctx, name, false)
		if code != "" || snapshot == nil {
			return nil, "cert_result_unknown"
		}
		engine := &v1.CertificateInspectEngine{EngineID: snapshot.EngineID, Name: name, Revision: snapshot.Command.Revision, Status: snapshot.Status, Services: []*v1.CertificateInspectService{}}
		for _, s := range snapshot.Command.Services {
			if s.CertificateSource != "panel" || s.CertificateID != id {
				continue
			}
			service := &v1.CertificateInspectService{ServiceID: s.ID, ConfiguredVersion: *s.CertificateVersion, ConfiguredLeafSHA256: digests[*s.CertificateVersion], Sni: s.ServerName}
			if snapshot.Status == "running" && s.Enabled && probe {
				host := localProbeHost(s.ListenHost)
				service.ObservedLeafSHA256, err = probeCertificate(ctx, host, s)
				service.HandshakeVerified = err == nil
			}
			engine.Services = append(engine.Services, service)
		}
		item.Engines = append(item.Engines, engine)
	}
	return &v1.CertificateInspectResult{Certificates: []*v1.CertificateInspection{item}}, ""
}

func hasCertificate(c v1.EngineCommand, id string) bool {
	return slices.ContainsFunc(c.Services, func(s *v1.EngineService) bool {
		return s != nil && s.CertificateSource == "panel" && s.CertificateID == id
	})
}

func localProbeHost(host string) string {
	switch host {
	case "0.0.0.0":
		return "127.0.0.1"
	case "::":
		return "::1"
	}
	return host
}

func (m *Managed) SyncCertificate(ctx context.Context, c *v1.CertificateSyncCommand) *v1.CertificateSyncResult {
	if !c.Valid() {
		return &v1.CertificateSyncResult{ErrorCode: "cert_invalid_payload", Engines: []*v1.CertificateSyncEngineResult{}}
	}
	result := &v1.CertificateSyncResult{CertificateID: c.CertificateID, Engines: []*v1.CertificateSyncEngineResult{}}
	if ctx.Err() != nil {
		result.ErrorCode = "cert_result_unknown"
		return result
	}
	unlock, err := lockSingboxLifecycle(ctx)
	if err != nil {
		result.ErrorCode = "cert_result_unknown"
		return result
	}
	defer unlock()
	if code := m.stageCertificate(ctx, c); code != "" {
		result.ErrorCode = code
		return result
	}
	result.StagedVersion = c.Version
	rotations := make([]*certificateRotation, 0, len(c.Engines))
	for _, target := range c.Engines {
		change := m.rotateCertificate(ctx, c, target)
		rotations = append(rotations, change)
		result.Engines = append(result.Engines, change.result)
		if change.result.ErrorCode != "" {
			result.ErrorCode = change.result.ErrorCode
			break
		}
	}
	if result.ErrorCode != "" {
		complete := true
		changed := false
		// Revert all configurations switched by this node task, including earlier
		// engines whose local health checks already succeeded.
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		for _, change := range slices.Backward(rotations) {
			if change.rollback == nil {
				continue
			}
			changed = true
			if !m.revertCertificate(recovery, c, change, result.ErrorCode) {
				complete = false
				result.ErrorCode = "cert_rollback_failed"
			}
		}
		result.RolledBack = changed && complete && result.ErrorCode != "cert_rollback_failed"
		// Only aggregate a previous version when every requested engine verified it.
		if result.RolledBack && len(rotations) == len(c.Engines) {
			var version uint64
			var leaf string
			same := true
			for _, change := range rotations {
				if !change.result.RolledBack {
					same = false
					break
				}
				for _, s := range change.previous.Command.Services {
					if s.CertificateSource == "panel" && s.CertificateID == c.CertificateID {
						if version != 0 && version != *s.CertificateVersion {
							same = false
							break
						}
						version = *s.CertificateVersion
					}
				}
				for _, s := range change.result.Services {
					if s.HandshakeVerified {
						leaf = s.ObservedLeafSHA256
					}
				}
			}
			if same {
				result.ActiveVersion = version
				result.ObservedLeafSHA256 = leaf
			}
		}
	} else {
		for _, change := range rotations {
			if change.cleanup != nil {
				change.cleanup()
			}
		}
	}
	if result.ErrorCode == "" && len(c.Engines) > 0 {
		result.ActiveVersion = c.Version
		for _, e := range result.Engines {
			for _, s := range e.Services {
				if s.HandshakeVerified {
					result.ObservedLeafSHA256 = s.ObservedLeafSHA256
				}
			}
		}
	}
	return result
}

type certificateRotation struct {
	result   *v1.CertificateSyncEngineResult
	previous *v1.EngineRecovery
	rollback func(context.Context) error
	cleanup  func()
}

func recordCertificateProofs(result *v1.CertificateSyncEngineResult, c v1.EngineCommand) {
	for _, s := range c.Services {
		for _, observed := range result.Services {
			if s.ID == observed.ServiceID {
				observed.HandshakeVerified = result.Status == "running" && s.Enabled
				observed.ObservedLeafSHA256 = ""
				if observed.HandshakeVerified {
					observed.ObservedLeafSHA256 = s.CertificateSHA256
				}
			}
		}
	}
}

func (m *Managed) revertCertificate(ctx context.Context, c *v1.CertificateSyncCommand, change *certificateRotation, cause string) bool {
	r, old := change.result, change.previous
	r.Applied = false
	for _, s := range r.Services {
		s.HandshakeVerified = false
		s.ObservedLeafSHA256 = ""
	}
	fail := func() bool { r.Status = "degraded"; r.ErrorCode = "cert_rollback_failed"; return false }
	for _, s := range old.Command.Services {
		if s.CertificateSource == "panel" && s.CertificateID == c.CertificateID &&
			(slices.Contains(c.RevokedVersions, *s.CertificateVersion) || validateCertificate(s) != nil) {
			return fail()
		}
	}
	if change.rollback(ctx) != nil {
		return fail()
	}
	if old.Status == "running" && (m.ctl(ctx, r.Name, "restart") != nil || m.healthyCertificateRuntime(ctx, old.EngineID, *old.Command) != nil) {
		return fail()
	}
	if old.Status == "stopped" {
		status, code := m.recoveryStatus(ctx, r.Name)
		if code != "" || status != "stopped" {
			return fail()
		}
	}
	if m.save(ctx, r.Name, managedState{EngineID: old.EngineID, Command: *old.Command, Installed: true}) != nil {
		return fail()
	}
	if change.cleanup != nil {
		change.cleanup()
	}
	r.Status, r.RolledBack, r.ErrorCode = old.Status, true, cause
	recordCertificateProofs(r, *old.Command)
	return true
}

func (m *Managed) rotateCertificate(ctx context.Context, c *v1.CertificateSyncCommand, target *v1.CertificateEngineTarget) *certificateRotation {
	result := &v1.CertificateSyncEngineResult{EngineID: target.EngineID, Name: target.Name, Revision: target.ExpectedRevision, Status: "unknown", Services: []*v1.CertificateSyncServiceResult{}}
	change := &certificateRotation{result: result}
	fail := func(code string) *certificateRotation { result.ErrorCode = code; return change }
	old, code := m.observeManaged(ctx, target.Name, false)
	if code != "" || old == nil {
		return fail("cert_result_unknown")
	}
	result.Status = old.Status
	if old.EngineID != target.EngineID || old.Command.Revision != target.ExpectedRevision || old.Command.RunIntent != target.RunIntent || old.Status == "running" && target.RunIntent == "stopped" {
		return fail("cert_revision_mismatch")
	}
	next := *old.Command
	next.Services = append([]*v1.EngineService(nil), old.Command.Services...)
	changed := false
	for i, s := range next.Services {
		if s.CertificateSource != "panel" || s.CertificateID != c.CertificateID {
			continue
		}
		if !slices.Contains(target.ServiceIds, s.ID) {
			return fail("cert_revision_mismatch")
		}
		svc := *s
		svc.CertificateVersion = &c.Version
		svc.CertificateSHA256 = c.LeafSHA256
		if validateCertificate(&svc) != nil {
			return fail("cert_invalid_payload")
		}
		changed = changed || *s.CertificateVersion != c.Version || s.CertificateSHA256 != c.LeafSHA256
		next.Services[i] = &svc
		result.Services = append(result.Services, &v1.CertificateSyncServiceResult{ServiceID: s.ID, Sni: s.ServerName})
	}
	if len(result.Services) != len(target.ServiceIds) {
		return fail("cert_revision_mismatch")
	}
	change.previous = old
	if changed {
		dir := filepath.Join(m.root, next.Name)
		if next.Name == "sing-box" && singboxUserJournalExists(dir) {
			change.rollback, change.cleanup, code = m.stageSingboxCertificate(ctx, dir, old.EngineID, next)
		} else {
			change.rollback, change.cleanup, code = m.prepareConfig(ctx, dir, next)
		}
		if code != "" {
			if code == "engine_rollback_failed" {
				result.Status = "degraded"
				return fail("cert_rollback_failed")
			}
			if change.cleanup != nil {
				change.cleanup()
			}
			return fail("cert_apply_failed")
		}
	}
	failure := ""
	if old.Status == "running" {
		if changed && m.ctl(ctx, next.Name, "restart") != nil {
			failure = "cert_apply_failed"
		}
		if failure == "" && m.healthyCertificateRuntime(ctx, old.EngineID, next) != nil {
			failure = "cert_handshake_mismatch"
		}
	}
	if failure != "" {
		return fail(failure)
	}
	if changed && m.save(ctx, next.Name, managedState{EngineID: old.EngineID, Command: next, Installed: true}) != nil {
		result.Status = "unknown"
		return fail("cert_result_unknown")
	}
	result.Applied = true
	recordCertificateProofs(result, next)
	return change
}

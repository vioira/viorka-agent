package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

var errAdmissionDrift = errors.New("sing-box quota protection differs from journal")

// Only resolved, local addresses and socket marks go to the kernel. Neither
// the command nor the meter receipt exposes either of these to the Panel.
type singboxQuotaPlan struct {
	Token  string           `json:"token,omitempty"`
	TCP    []netip.AddrPort `json:"tcp,omitempty"`
	UDP    []netip.AddrPort `json:"udp,omitempty"`
	Marks  []uint32         `json:"marks,omitempty"`
	Stamps []uint32         `json:"stamps,omitempty"`
}

func (p singboxQuotaPlan) empty() bool {
	return p.Token == "" && len(p.TCP)+len(p.UDP)+len(p.Marks)+len(p.Stamps) == 0
}

func (p singboxQuotaPlan) valid() bool {
	if p.Token != "" && !v1.ValidEngineReleaseDigest(p.Token) {
		return false
	}
	if len(p.TCP)+len(p.UDP) > 64 || len(p.Marks) > 2*v1.MaxSingboxBlocks || len(p.Stamps) > 64 {
		return false
	}
	for _, list := range [][]netip.AddrPort{p.TCP, p.UDP} {
		seen := map[netip.AddrPort]bool{}
		for _, addr := range list {
			if !addr.IsValid() || addr.Port() == 0 || addr.Addr().Zone() != "" || seen[addr] {
				return false
			}
			seen[addr] = true
		}
	}
	for _, list := range [][]uint32{p.Marks, p.Stamps} {
		seen := map[uint32]bool{}
		for _, mark := range list {
			if mark == 0 || mark&^singboxMarkMask != 0 || seen[mark] {
				return false
			}
			seen[mark] = true
		}
	}
	return true
}

func unionQuotaKeys[T comparable](a, b []T) []T {
	out := slices.Clone(a)
	for _, v := range b {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func (p singboxQuotaPlan) union(q singboxQuotaPlan) singboxQuotaPlan {
	return singboxQuotaPlan{Token: q.Token, TCP: unionQuotaKeys(p.TCP, q.TCP), UDP: unionQuotaKeys(p.UDP, q.UDP), Marks: unionQuotaKeys(p.Marks, q.Marks), Stamps: unionQuotaKeys(p.Stamps, q.Stamps)}
}

// Restrict release checks to identities leaving the deny list. A cleanup
// problem on a still-blocked listener must not keep another user suspended.
func (p singboxQuotaPlan) released(next singboxQuotaPlan) singboxQuotaPlan {
	var out singboxQuotaPlan
	for _, a := range p.TCP {
		if !slices.Contains(next.TCP, a) {
			out.TCP = append(out.TCP, a)
		}
	}
	for _, a := range p.UDP {
		if !slices.Contains(next.UDP, a) {
			out.UDP = append(out.UDP, a)
		}
	}
	for _, m := range p.Marks {
		if !slices.Contains(next.Marks, m) {
			out.Marks = append(out.Marks, m)
		}
	}
	return out
}

const singboxQuotaFile = "singbox-quota.json"

// A nil receipt means the transition was interrupted. Plan then holds the
// union of the old and new deny lists, including releases not yet committed.
// A cold start may restore the union. Only a newer Panel decision can shrink it.
type singboxQuotaJournal struct {
	Checksum string                           `json:"checksum,omitempty"`
	EngineID string                           `json:"engine_id"`
	Revision uint64                           `json:"revision"`
	Policy   *v1.EngineSingboxAdmission       `json:"policy"`
	Plan     singboxQuotaPlan                 `json:"plan"`
	Prior    *v1.EngineSingboxAdmission       `json:"prior,omitempty"`
	Receipt  *v1.EngineSingboxAdmissionResult `json:"receipt,omitempty"`
}

func singboxQuotaFilesExist(dir string) bool {
	for _, name := range []string{singboxQuotaFile, quotaControlFile} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			return true
		}
	}
	return false
}

func loadQuotaJournal(dir, engine string) (singboxQuotaJournal, error) {
	var j singboxQuotaJournal
	path := filepath.Join(dir, singboxQuotaFile)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return j, nil
	}
	if err != nil {
		return j, err
	}
	if !recoveryOwned(info) || info.Mode().Perm() != 0600 {
		return j, os.ErrPermission
	}
	if err := readPrivate(path, &j); err != nil {
		return j, err
	}
	if j.Checksum == "" || j.Checksum != j.checksum() || j.EngineID == "" || engine != "" && j.EngineID != engine || j.Revision == 0 || !j.Policy.Valid() || j.Policy.Inspect || !j.Plan.valid() || j.Plan.Token != j.Policy.Digest() ||
		j.Prior != nil && (!j.Prior.Valid() || j.Prior.Sequence >= j.Policy.Sequence) ||
		j.Receipt != nil && (!j.Receipt.Valid() || j.Receipt.Sequence != j.Policy.Sequence || j.Receipt.PolicySHA256 != j.Plan.Token || j.Prior != nil || j.Receipt.State != "applied" && j.Receipt.State != "cleanup_pending" && j.Receipt.State != "meter_pending") {
		return j, errAdmissionDrift
	}
	return j, nil
}

// The policy digest covers the request, not the local resolution or counters.
// Detect accidental corruption before using either on an unattended start.
func (j singboxQuotaJournal) checksum() string {
	j.Checksum = ""
	return singboxDigest(j)
}

func (j *singboxQuotaJournal) save(dir string) error {
	j.Checksum = j.checksum()
	if j.Checksum == "" || !j.Plan.valid() {
		return errAdmissionDrift
	}
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return atomicEngineFile(filepath.Join(dir, singboxQuotaFile), b, 0600)
}

// Bootstrap and quota tasks share the startup lock. This never changes the
// engine's run intent, generation, credentials or accounting tables.
func restoreSingboxAdmission(ctx context.Context, dir, engine string) error {
	if !singboxQuotaFilesExist(dir) {
		return nil
	}
	j, err := loadQuotaJournal(dir, engine)
	if err != nil {
		return err
	}
	ctrl, err := activeQuotaControl(dir)
	if err != nil {
		return err
	}
	j.Plan.Stamps = ctrl.stamps()
	if j.Plan.empty() && ctrl == nil {
		return nil
	}
	if err = setSingboxQuota(ctx, j.Plan, true); err == nil {
		return nil
	}
	return setSingboxQuota(ctx, j.Plan, false)
}

func removeSingboxAdmission(ctx context.Context, dir, engine string) error {
	if !singboxQuotaFilesExist(dir) {
		return nil
	}
	if _, err := loadQuotaJournal(dir, engine); err != nil {
		return err
	}
	if err := setSingboxQuota(ctx, singboxQuotaPlan{}, false); err != nil {
		return err
	}
	for _, name := range []string{singboxQuotaFile, quotaControlFile} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return syncEngineDir(dir)
}

func (m *Managed) ensureQuotaStartup(ctx context.Context, dir string) error {
	unit, err := readManagedUnit(m.unitPath("sing-box"))
	if err != nil {
		return err
	}
	if m.singboxUnitOwned(dir, unit) {
		info, err := os.Lstat(filepath.Join(dir, singboxBootstrap))
		if err != nil || !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm() != 0700 {
			return os.ErrPermission
		}
		return nil
	}
	if !bytes.Equal(unit, m.unit("sing-box", dir)) {
		return os.ErrPermission
	}
	if err := m.checkLocalServiceOverrides(ctx, "sing-box"); err != nil {
		return err
	}
	if err := m.installSingboxBootstrap(ctx, dir); err != nil {
		return err
	}
	// Only replace the next-start command. daemon-reload does not signal or
	// restart the service, even when it currently has active clients.
	return m.optInSingboxUnit(ctx, dir, unit)
}

func singboxHealthCommand(dir string, c v1.EngineCommand) (v1.EngineCommand, error) {
	j, err := loadQuotaJournal(dir, "")
	if err != nil || j.Policy == nil {
		return c, err
	}
	c.Services = slices.Clone(c.Services)
	for i, s := range c.Services {
		if !s.Enabled || s.SharedUsers {
			continue
		}
		ip, err := netip.ParseAddr(s.ListenHost)
		if err != nil {
			return c, err
		}
		addrs := j.Plan.TCP
		if v1.IsQUICInbound(s.Protocol) {
			addrs = j.Plan.UDP
		}
		if slices.Contains(addrs, netip.AddrPortFrom(ip, uint16(s.ListenPort))) {
			copy := *s
			copy.AdmissionBlocked = true
			c.Services[i] = &copy
		}
	}
	return c, nil
}

func quotaService(c v1.EngineCommand, id string) *v1.EngineService {
	for _, s := range c.Services {
		if s.ID == id && s.Enabled {
			return s
		}
	}
	return nil
}

func resolveSingboxAdmission(c singboxUserConfig, ctrl *quotaControl, p *v1.EngineSingboxAdmission) (singboxQuotaPlan, error) {
	plan := singboxQuotaPlan{Token: p.Digest(), Stamps: ctrl.stamps()}
	for _, b := range p.Blocks {
		if b.GrantID != "" {
			g, ok := c.Users[b.GrantID]
			s := quotaService(c.Command, g.ServiceID)
			if !ok || s == nil || !s.SharedUsers || g.User == nil || g.User.GrantID != b.GrantID || g.User.ServiceID != s.ID ||
				g.Version != *b.Version || g.CredentialVersion != *b.CredentialVersion || slices.Contains(plan.Stamps, g.User.Mark) {
				return plan, errAdmissionDrift
			}
			plan.Marks = append(plan.Marks, g.User.Mark)
			continue
		}
		s := quotaService(c.Command, b.ServiceID)
		if s == nil || s.SharedUsers {
			return plan, errAdmissionDrift
		}
		ip, err := netip.ParseAddr(s.ListenHost)
		if err != nil {
			return plan, err
		}
		addr := netip.AddrPortFrom(ip, uint16(s.ListenPort))
		if v1.IsQUICInbound(s.Protocol) {
			if ctrl == nil {
				// A pre-upgrade dedicated QUIC listener lacks a route mark. Block
				// both directions and report that subflow cleanup is unavailable.
				plan.UDP = append(plan.UDP, addr)
			} else {
				plan.Marks = append(plan.Marks, ctrl.Marks[s.ID])
			}
		} else {
			plan.TCP = append(plan.TCP, addr)
		}
	}
	if !plan.valid() {
		return plan, errAdmissionDrift
	}
	return plan, nil
}

func (m *Managed) admissionConfig(dir string, state managedState) (singboxUserConfig, error) {
	cfg := singboxUserConfig{Command: state.Command, Generation: "conf.d"}
	journal, err := m.installedSingboxJournal(dir, state.EngineID, state.Command)
	if err != nil {
		return cfg, err
	}
	if journal == nil {
		if state.Command.SingboxMetering {
			return cfg, errAdmissionDrift
		}
		return cfg, inspectSingbox(dir, state.Command)
	}
	if journal.Pending != nil {
		return cfg, errAdmissionDrift
	}
	cfg = journal.Current
	cfg.Command = state.Command
	active, err := singboxGeneration(dir)
	if err != nil || cfg.Generation != active {
		return cfg, errAdmissionDrift
	}
	return cfg, inspectSingboxSelection(dir, cfg)
}

// An interruption can leave both the old and the newly requested gates in
// place. Include the two sets in the next boundary sample, even if Panel
// changed its mind about a user while the Agent was disconnected.
func (j singboxQuotaJournal) previousPolicy(c singboxUserConfig) *v1.EngineSingboxAdmission {
	if j.Prior == nil {
		return j.Policy
	}
	p := &v1.EngineSingboxAdmission{Sequence: j.Policy.Sequence, Blocks: []*v1.EngineSingboxBlock{}}
	seen := map[[2]string]bool{}
	for _, policy := range []*v1.EngineSingboxAdmission{j.Policy, j.Prior} {
		for _, b := range policy.Blocks {
			k := [2]string{b.ServiceID, b.GrantID}
			if seen[k] {
				continue
			}
			if b.ServiceID != "" {
				if s := quotaService(c.Command, b.ServiceID); s == nil || s.SharedUsers {
					continue
				}
			} else if g := c.Users[b.GrantID]; g.User == nil || g.CredentialVersion != *b.CredentialVersion {
				continue
			}
			seen[k] = true
			p.Blocks = append(p.Blocks, b)
		}
	}
	return p
}

func (m *Managed) executeSingboxAdmission(ctx context.Context, dir string, state managedState, p *v1.EngineSingboxAdmission, r *v1.EngineResult) error {
	unlock, err := lockSingboxStartup(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()
	cfg, err := m.admissionConfig(dir, state)
	if err != nil {
		return err
	}
	id, err := m.singboxOwnedProcess(ctx, dir, cfg.Generation)
	if err != nil || r.Status != "running" && r.Status != "stopped" || (id != "") != (r.Status == "running") {
		return errAdmissionDrift
	}
	saved, err := loadQuotaJournal(dir, state.EngineID)
	if err != nil {
		return err
	}
	ctrl, err := activeQuotaControl(dir)
	if err != nil {
		return err
	}
	receipt := &v1.EngineSingboxAdmissionResult{Sequence: p.Sequence, PolicySHA256: p.Digest(), SampledAt: time.Now().UTC(), State: "absent"}
	if saved.Policy != nil && (saved.Policy.Sequence > p.Sequence || saved.Policy.Sequence == p.Sequence && (saved.Plan.Token != receipt.PolicySHA256 || saved.Revision != state.Command.Revision)) {
		if !p.Inspect {
			return errAdmissionDrift
		}
		// A Panel restored from an older snapshot must inspect and issue
		// a newer sequence. It can never roll this local journal backwards.
		receipt.State, receipt.ObservedSequence = "drift", &saved.Policy.Sequence
		r.SingboxAdmission = receipt
		return nil
	}
	if p.Inspect || saved.Policy != nil && saved.Policy.Sequence == p.Sequence {
		if saved.Policy != nil && saved.Policy.Sequence == p.Sequence {
			receipt.State = "drift"
			resolved, resolveErr := resolveSingboxAdmission(cfg, ctrl, p)
			if resolveErr == nil && (id == "" || m.verifyQuotaListeners(ctx, cfg, p, id) == nil) {
				if saved.Receipt != nil && resolved.equal(saved.Plan) && setSingboxQuota(ctx, saved.Plan, true) == nil {
					receipt = saved.Receipt
				} else if p.Inspect && saved.Receipt == nil && id != "" && len(p.Blocks) > 0 && quotaProtectionMissing(ctx, resolved) {
					receipt.State = "unprotected"
				}
			}
		}
		if !p.Inspect && receipt.State == "drift" {
			return errAdmissionDrift
		}
		r.SingboxAdmission = receipt
		return nil
	}
	next, err := resolveSingboxAdmission(cfg, ctrl, p)
	if err != nil {
		return err
	}
	if id != "" {
		if err := m.verifyQuotaListeners(ctx, cfg, p, id); err != nil {
			return err
		}
	}
	prior := saved.previousPolicy(cfg)
	if prior != nil && !prior.Valid() {
		return errAdmissionDrift
	}
	releasing := prior != nil && releasingQuota(cfg, prior, p)
	j := singboxQuotaJournal{EngineID: state.EngineID, Revision: state.Command.Revision, Policy: p, Plan: saved.Plan.union(next), Prior: prior}
	if err := checkpoint(ctx, "apply_config"); err != nil {
		return err
	}
	if err := j.save(dir); err != nil {
		return err
	}
	if err := setSingboxQuota(ctx, j.Plan, false); err != nil {
		return err
	}
	if err := m.ensureQuotaStartup(ctx, dir); err != nil {
		return err
	}
	// Deny new packets first, then terminate only this process's matching
	// connections. Capture the last billable counters before any release.
	receipt.State = "applied"
	if id != "" {
		cleanup := j.Plan
		if releasing {
			// Keep the union installed until the users about to be released
			// have no old connections. Remaining holds are checked separately.
			if err := m.cleanupQuotaFlows(ctx, dir, cfg, ctrl, id, j.Plan.released(next)); err != nil {
				return fmt.Errorf("quota connection cleanup before release: %w", err)
			}
			cleanup = next
		}
		if err := m.cleanupQuotaFlows(ctx, dir, cfg, ctrl, id, cleanup); err != nil {
			m.logger.Warn("sing-box quota active, connection cleanup pending", "error", err)
			receipt.State = "cleanup_pending"
		}
	}
	receipt.Meters, err = collectAdmissionMeters(ctx, state.EngineID, cfg, prior, p)
	receipt.SampledAt = time.Now().UTC()
	if err != nil {
		// A missing counter must not prevent installing a deny. Never remove
		// an existing hold without a new baseline for the same assignment.
		if releasing {
			return fmt.Errorf("quota baseline unavailable: %w", err)
		}
		m.logger.Warn("sing-box quota boundary meter unavailable", "error", err)
		receipt.Meters = nil
		receipt.State = "meter_pending"
	}
	if !receipt.Valid() {
		return errAdmissionDrift
	}
	verifyProcess := func() error {
		current, err := m.singboxOwnedProcess(ctx, dir, cfg.Generation)
		if err != nil || current != id {
			return errAdmissionDrift
		}
		return nil
	}
	if err := verifyProcess(); err != nil {
		return err
	}
	rollbackChange := func(cause error) error {
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return errors.Join(cause, setSingboxQuota(rollback, saved.Plan.union(next), false))
	}
	if !j.Plan.equal(next) {
		if err := setSingboxQuota(ctx, next, false); err != nil {
			return rollbackChange(err)
		}
	}
	if err := verifyProcess(); err != nil {
		return rollbackChange(err)
	}
	j.Plan, j.Prior, j.Receipt = next, nil, receipt
	if err := j.save(dir); err != nil {
		// If the release receipt cannot be committed, restore the safe union.
		return rollbackChange(err)
	}
	r.SingboxAdmission = receipt
	return nil
}

func (p singboxQuotaPlan) equal(q singboxQuotaPlan) bool {
	return p.Token == q.Token && slices.Equal(p.TCP, q.TCP) && slices.Equal(p.UDP, q.UDP) && slices.Equal(p.Marks, q.Marks) && slices.Equal(p.Stamps, q.Stamps)
}

func releasingQuota(c singboxUserConfig, before, after *v1.EngineSingboxAdmission) bool {
	for _, b := range before.Blocks {
		if b.ServiceID != "" && quotaService(c.Command, b.ServiceID) == nil || b.GrantID != "" && c.Users[b.GrantID].User == nil {
			continue
		}
		if !slices.ContainsFunc(after.Blocks, func(other *v1.EngineSingboxBlock) bool {
			return other.GrantID == b.GrantID && other.ServiceID == b.ServiceID
		}) {
			return true
		}
	}
	return false
}

// WatchSingboxAdmission survives a Panel disconnect. One bounded check is
// performed at a time. No task, new policy, or engine restart is synthesized.
func (m *Managed) WatchSingboxAdmission(parent context.Context) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				check, stop := context.WithTimeout(ctx, 8*time.Second)
				err := m.reconcileSingboxAdmission(check)
				stop()
				if err != nil && ctx.Err() == nil {
					m.logger.Warn("Could not restore sing-box quota protection", "error", err)
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}

func (m *Managed) reconcileSingboxAdmission(ctx context.Context) error {
	dir := filepath.Join(m.root, "sing-box")
	if !singboxQuotaFilesExist(dir) {
		return nil
	}
	select {
	case singboxLifecycleGate <- struct{}{}:
		defer func() { <-singboxLifecycleGate }()
	default:
		return nil // another lifecycle operation owns the engine
	}
	if err := checkPrivateDirectory(dir); err != nil {
		return err
	}
	state, err := m.state("sing-box")
	if err != nil || !state.Installed {
		return err
	}
	unit, err := readManagedUnit(m.unitPath("sing-box"))
	if err != nil || !m.singboxUnitOwned(dir, unit) {
		return os.ErrPermission
	}
	unlock, err := lockSingboxStartup(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()
	j, err := loadQuotaJournal(dir, state.EngineID)
	if err != nil {
		return err
	}
	ctrl, err := activeQuotaControl(dir)
	if err != nil {
		return err
	}
	j.Plan.Stamps = ctrl.stamps()
	if j.Plan.empty() || setSingboxQuota(ctx, j.Plan, true) == nil {
		return nil
	}
	if err := setSingboxQuota(ctx, j.Plan, false); err != nil {
		return err
	}
	m.logger.Warn("Restored missing sing-box quota rules")
	if j.Policy == nil || len(j.Policy.Blocks) == 0 {
		return nil
	}
	cfg, err := m.admissionConfig(dir, state)
	if err != nil {
		return err
	}
	id, err := m.singboxOwnedProcess(ctx, dir, cfg.Generation)
	if err != nil || id == "" {
		return err
	}
	if err = m.cleanupQuotaFlows(ctx, dir, cfg, ctrl, id, j.Plan); err != nil && j.Receipt != nil && j.Receipt.State != "meter_pending" {
		j.Receipt.State = "cleanup_pending"
		return errors.Join(err, j.save(dir))
	}
	return err
}

func (m *Managed) verifyQuotaListeners(ctx context.Context, cfg singboxUserConfig, p *v1.EngineSingboxAdmission, id string) error {
	proc := filepath.Join(m.hostRoot, "proc")
	pid, _, _ := strings.Cut(id, ":")
	here, err := os.Stat(filepath.Join(proc, "self/ns/net"))
	if err != nil {
		return err
	}
	there, err := os.Stat(filepath.Join(proc, pid, "ns/net"))
	if err != nil || !os.SameFile(here, there) {
		return errAdmissionDrift
	}
	listeners := map[string]map[netip.AddrPort]bool{}
	for _, b := range p.Blocks {
		service := b.ServiceID
		if b.GrantID != "" {
			service = cfg.Users[b.GrantID].ServiceID
		}
		s := quotaService(cfg.Command, service)
		if s == nil {
			return errAdmissionDrift
		}
		network := v1.InboundNetwork(s.Protocol)
		if listeners[network] == nil {
			state := "0A"
			if network == "udp" {
				state = "07"
			}
			listeners[network], err = managedListenerSockets(ctx, proc, m.root, "sing-box", network, state)
			if err != nil {
				return err
			}
		}
		ip, err := netip.ParseAddr(s.ListenHost)
		if err != nil || !listeners[network][netip.AddrPortFrom(ip, uint16(s.ListenPort))] {
			return errAdmissionDrift
		}
	}
	return nil
}

package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const (
	quotaControlFile          = "quota-control.json"
	quotaControlConfig        = "00-control.json"
	quotaFirstMark     uint32 = 0x00ff0000
)

// Only QUIC needs the local connection API. The endpoint and bearer secret
// are never part of a Panel command, result, exported configuration or log.
type quotaControl struct {
	Port   uint16            `json:"port"`
	Secret string            `json:"secret"`
	Marks  map[string]uint32 `json:"marks"`
}

func (q *quotaControl) stamps() []uint32 {
	if q == nil {
		return nil
	}
	marks := make([]uint32, 0, len(q.Marks))
	for _, m := range q.Marks {
		marks = append(marks, m)
	}
	slices.Sort(marks)
	return marks
}

func (q *quotaControl) config() map[string]any {
	return map[string]any{"services": []any{map[string]any{"type": "api", "tag": "viorka-local-quota", "listen": "127.0.0.1", "listen_port": q.Port, "secret": q.Secret,
		"access_control_allow_origin": []string{"https://invalid.invalid"}}}}
}

func loadQuotaControl(dir string) (*quotaControl, error) {
	path := filepath.Join(dir, quotaControlFile)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !recoveryOwned(info) {
		return nil, os.ErrPermission
	}
	var q quotaControl
	if err = readPrivate(path, &q); err != nil {
		return nil, err
	}
	if q.Port < 1024 || !v1.ValidEngineReleaseDigest(q.Secret) || q.Marks == nil || len(q.Marks) > 64 {
		return nil, errAdmissionDrift
	}
	used := map[uint32]bool{}
	for id, m := range q.Marks {
		if !singboxGrantID.MatchString(id) || m < quotaFirstMark || m&^singboxMarkMask != 0 || used[m] {
			return nil, errAdmissionDrift
		}
		used[m] = true
	}
	return &q, nil
}

func activeQuotaControl(dir string) (*quotaControl, error) {
	generation, err := singboxGeneration(dir)
	if err != nil || generation == "" {
		return nil, err
	}
	return generationQuotaControl(dir, generation)
}

func generationQuotaControl(dir, generation string) (*quotaControl, error) {
	path := filepath.Join(dir, generation, quotaControlConfig)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !recoveryOwned(info) || info.Size() > 4096 {
		return nil, os.ErrPermission
	}
	q, err := loadQuotaControl(dir)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	want, err := json.MarshalIndent(q.config(), "", "  ")
	if err != nil || !bytes.Equal(b, append(want, '\n')) {
		return nil, errAdmissionDrift
	}
	return q, nil
}

func reserveQuotaControl(ctx context.Context, c v1.EngineCommand) (*quotaControl, error) {
	// Resolve the port locally. Never reuse a published listener. A racing
	// bind is caught by startup and ownership checks, before any API request.
	for range 8 {
		var lc net.ListenConfig
		ln, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		port := ln.Addr().(*net.TCPAddr).Port
		if err := ln.Close(); err != nil {
			return nil, err
		}
		if port < 1024 || slices.ContainsFunc(c.Services, func(s *v1.EngineService) bool { return s.ListenPort == uint64(port) }) {
			continue
		}
		var secret [32]byte
		rand.Read(secret[:])
		return &quotaControl{Port: uint16(port), Secret: hex.EncodeToString(secret[:]), Marks: map[string]uint32{}}, nil
	}
	return nil, errAdmissionDrift
}

func (m *Managed) stageQuotaControl(ctx context.Context, dir string, c v1.EngineCommand, grants []singboxGrant) (*quotaControl, error) {
	if !slices.ContainsFunc(c.Services, func(s *v1.EngineService) bool { return s != nil && s.Enabled && v1.IsQUICInbound(s.Protocol) }) {
		return nil, nil
	}
	q, err := loadQuotaControl(dir)
	if os.IsNotExist(err) {
		if !SupportsSingboxAdmission() {
			return nil, nil
		}
		q, err = reserveQuotaControl(ctx, c)
	}
	if err != nil {
		return nil, err
	}
	state, err := m.state("sing-box")
	if err != nil {
		return nil, err
	}
	j, err := loadQuotaJournal(dir, state.EngineID)
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{}
	for _, cmd := range []v1.EngineCommand{state.Command, c} {
		for _, s := range cmd.Services {
			if s.Enabled && !s.SharedUsers && v1.IsQUICInbound(s.Protocol) {
				keep[s.ID] = true
			}
		}
	}
	used := map[uint32]bool{}
	for _, mark := range j.Plan.Marks {
		used[mark] = true
	}
	for _, g := range grants {
		if g.Mark >= quotaFirstMark {
			return nil, errAdmissionDrift
		}
		used[g.Mark] = true
	}
	for id, mark := range q.Marks {
		if !keep[id] {
			delete(q.Marks, id)
		}
		used[mark] = true
	}
	for _, s := range c.Services {
		if s.ListenPort == uint64(q.Port) {
			return nil, errAdmissionDrift
		}
		if !s.Enabled || s.SharedUsers || !v1.IsQUICInbound(s.Protocol) || q.Marks[s.ID] != 0 {
			continue
		}
		for mark := quotaFirstMark; mark <= singboxMarkMask; mark += 256 {
			if !used[mark] {
				q.Marks[s.ID] = mark
				used[mark] = true
				break
			}
		}
		if q.Marks[s.ID] == 0 {
			return nil, errAdmissionDrift
		}
	}
	if err := checkQuotaMarks(ctx, q.stamps()); err != nil {
		return nil, err
	}
	b, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	if err := atomicEngineFile(filepath.Join(dir, quotaControlFile), b, 0600); err != nil {
		return nil, err
	}
	return q, nil
}

// A different user must never inherit a blocked address during a concurrent
// publication. Changes to unrelated listeners remain possible.
func guardSingboxAdmission(dir string, previous, next v1.EngineCommand) error {
	j, err := loadQuotaJournal(dir, "")
	if err != nil || j.Policy == nil {
		return err
	}
	for _, p := range []*v1.EngineSingboxAdmission{j.Policy, j.Prior} {
		if p == nil {
			continue
		}
		for _, b := range p.Blocks {
			if b.ServiceID == "" {
				continue
			}
			a, z := quotaService(previous, b.ServiceID), quotaService(next, b.ServiceID)
			if z != nil && (a == nil || z.SharedUsers || a.ListenHost != z.ListenHost || a.ListenPort != z.ListenPort || a.Protocol != z.Protocol) {
				return errAdmissionDrift
			}
			for _, s := range next.Services {
				if a != nil && s.Enabled && s.ID != b.ServiceID && s.ListenPort == a.ListenPort && v1.InboundNetwork(s.Protocol) == v1.InboundNetwork(a.Protocol) {
					ip, _ := netip.ParseAddr(s.ListenHost)
					old, _ := netip.ParseAddr(a.ListenHost)
					if ip == old || ip.IsUnspecified() || old.IsUnspecified() {
						return errAdmissionDrift
					}
				}
			}
		}
	}
	return nil
}

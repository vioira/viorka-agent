package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const (
	singboxUserFile  = "shared-users.json"
	singboxMaxFences = 2048
	singboxMaxTails  = 1024
)

var (
	singboxLifecycleGate = make(chan struct{}, 1)
	errSingboxUserState  = errors.New("invalid sing-box shared user journal")
)

func lockSingboxLifecycle(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case singboxLifecycleGate <- struct{}{}:
		return func() { <-singboxLifecycleGate }, nil
	}
}

// A revoked identity retains its intent and credential version. A failed
// rotation may retry exactly the same new credential, identified by its hash.
type singboxUserRecord struct {
	Version           uint64                   `json:"version"`
	CredentialVersion uint64                   `json:"credential_version"`
	ServiceID         string                   `json:"service_id"`
	User              *singboxGrant            `json:"user,omitempty"`
	Meter             *v1.EngineSingboxCounter `json:"meter,omitempty"`
	Retry             string                   `json:"retry,omitempty"`
	CredentialHash    string                   `json:"credential_hash,omitempty"`
}

type singboxUserConfig struct {
	Generation string                       `json:"generation"`
	Command    v1.EngineCommand             `json:"command"`
	Users      map[string]singboxUserRecord `json:"users"`
}

func (s singboxUserConfig) grants() []singboxGrant {
	var grants []singboxGrant
	for _, record := range s.Users {
		if record.User != nil {
			grants = append(grants, *record.User)
		}
	}
	return grants
}

func (s singboxUserConfig) marks() []uint32 {
	return singboxGrantMarks(s.grants())
}

func singboxGrantMarks(grants []singboxGrant) []uint32 {
	marks := make([]uint32, 0, len(grants))
	for _, grant := range grants {
		marks = append(marks, grant.Mark)
	}
	return marks
}

// Both possible startup selections are immutable. The rollback selection never
// contains credentials withdrawn by the intent in the pending transaction.
type singboxUserSwitch struct {
	Candidate       singboxUserConfig `json:"candidate"`
	Rollback        singboxUserConfig `json:"rollback"`
	BatchID         string            `json:"batch_id,omitempty"`
	Digest          string            `json:"digest,omitempty"`
	Changes         []singboxIntent   `json:"changes,omitempty"`
	Launching       bool              `json:"launching"`
	RepairAttempted bool              `json:"repair_attempted,omitempty"`
}

type singboxIntent struct {
	GrantID           string `json:"grant_id"`
	ServiceID         string `json:"service_id"`
	Version           uint64 `json:"version"`
	CredentialVersion uint64 `json:"credential_version"`
	Action            string `json:"action"`
}

type singboxBatchReceipt struct {
	Digest string                       `json:"digest"`
	Result *v1.EngineSingboxBatchResult `json:"result"`
}

type singboxUserJournal struct {
	EngineID string                              `json:"engine_id"`
	Serial   uint32                              `json:"serial"`
	Current  singboxUserConfig                   `json:"current"`
	Pending  *singboxUserSwitch                  `json:"pending,omitempty"`
	Tails    map[uint32]*v1.EngineSingboxCounter `json:"tails,omitempty"`
	Settled  []string                            `json:"settled,omitempty"`
	Last     *singboxBatchReceipt                `json:"last,omitempty"`
}

func (s singboxUserJournal) selection() singboxUserConfig {
	if s.Pending == nil {
		return s.Current
	}
	if s.Pending.Launching {
		return s.Pending.Candidate
	}
	return s.Pending.Rollback
}

func validSingboxUserConfig(s singboxUserConfig, serial uint32, pending bool) bool {
	if len(s.Users) > singboxMaxFences {
		return false
	}
	if s.Generation == "" {
		// Uninstall removes the configuration but preserves revocation fences.
		if s.Command.Name != "" || len(s.grants()) != 0 {
			return false
		}
	} else if !strings.HasPrefix(s.Generation, ".conf-") || filepath.Base(s.Generation) != s.Generation || s.Command.Name != "sing-box" || s.Command.Validate("engine.apply") != nil {
		return false
	} else if _, err := singboxGrantsByService(s.Command, s.grants()); err != nil {
		return false
	}
	for id, g := range s.Users {
		if !singboxGrantID.MatchString(id) || !singboxGrantID.MatchString(g.ServiceID) || g.CredentialVersion == 0 || g.CredentialVersion > g.Version || g.Version >= 1<<53 {
			return false
		}
		if g.User == nil {
			if g.Meter != nil {
				return false
			}
			continue
		}
		if id != g.User.GrantID || g.ServiceID != g.User.ServiceID || g.User.Mark>>8 > serial || g.Retry != "" {
			return false
		}
		if g.Meter == nil {
			if !pending {
				return false
			}
			continue
		}
		if !v1.ValidSingboxCounter(g.Meter) || g.Meter.Missing || g.Meter.GrantID != id || g.Meter.ServiceID != g.ServiceID || g.Meter.CredentialVersion != g.CredentialVersion {
			return false
		}
	}
	return true
}

// Uninstall retains the counter serial and revocation fences. Only a plain
// installation with no active or pending user configuration can ignore them.
func (m *Managed) installedSingboxJournal(dir, id string, c v1.EngineCommand) (*singboxUserJournal, error) {
	if c.Name != "sing-box" {
		return nil, nil
	}
	var journal *singboxUserJournal
	if singboxUserJournalExists(dir) {
		loaded, err := loadSingboxUserJournal(dir, id)
		if err != nil {
			return nil, err
		}
		journal = &loaded
	}
	// A metered install can precede the first publication and its journal.
	if c.SingboxMetering || journal != nil && (journal.Current.Generation != "" || journal.Pending != nil || len(journal.Tails) != 0) {
		return journal, nil
	}
	unit, err := readManagedUnit(m.unitPath("sing-box"))
	if err != nil {
		return nil, err
	}
	if bytes.Equal(unit, m.unit("sing-box", dir)) || m.singboxUnitOwned(dir, unit) && singboxQuotaFilesExist(dir) {
		return nil, nil
	}
	if journal == nil || !m.singboxUnitOwned(dir, unit) {
		return nil, errSingboxUserState
	}
	return journal, nil
}

func loadSingboxUserJournal(dir, engine string) (singboxUserJournal, error) {
	var s singboxUserJournal
	path := filepath.Join(dir, singboxUserFile)
	info, err := os.Lstat(path)
	if err != nil {
		return s, err
	}
	if !recoveryOwned(info) {
		return s, errSingboxUserState
	}
	if err := readPrivate(path, &s); err != nil {
		return s, err
	}
	if s.EngineID != engine || engine == "" || s.Serial > singboxMarkMask>>8 || len(s.Tails) > singboxMaxTails || len(s.Settled) > 2*v1.MaxSingboxUserChanges {
		return s, errSingboxUserState
	}
	if !validSingboxUserConfig(s.Current, s.Serial, false) {
		return s, errSingboxUserState
	}
	if p := s.Pending; p != nil && (!validSingboxUserConfig(p.Candidate, s.Serial, !p.Launching) || !validSingboxUserConfig(p.Rollback, s.Serial, false)) {
		return s, errSingboxUserState
	}
	marks := make(map[uint32]bool)
	for _, grant := range s.Current.grants() {
		marks[grant.Mark] = true
	}
	for mark, tail := range s.Tails {
		if mark == 0 || mark&^singboxMarkMask != 0 || mark>>8 > s.Serial || marks[mark] || !v1.ValidSingboxCounter(tail) {
			return s, errSingboxUserState
		}
	}
	if s.Last != nil && (s.Last.Digest == "" || !v1.ValidSingboxBatchResult(s.Last.Result)) {
		return s, errSingboxUserState
	}
	if s.Tails == nil {
		s.Tails = make(map[uint32]*v1.EngineSingboxCounter)
	}
	return s, nil
}

func (s singboxUserJournal) save(ctx context.Context, dir string) error {
	data, err := json.Marshal(s)
	if err != nil || len(data) > 1<<20 {
		return errSingboxUserState
	}
	unlock, err := lockSingboxStartup(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()
	return atomicEngineFile(filepath.Join(dir, singboxUserFile), data, 0600)
}

func singboxDigest(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func counterForUser(g singboxUserRecord, count singboxMeterCounter) *v1.EngineSingboxCounter {
	return &v1.EngineSingboxCounter{
		ServiceID: g.ServiceID, GrantID: g.User.GrantID, CredentialVersion: g.CredentialVersion,
		Generation: count.Generation, Uplink: count.Uplink, Downlink: count.Downlink,
	}
}

func matchSingboxUser(change *v1.EngineSingboxGrantChange, g *singboxGrant) bool {
	return g != nil && g.Username == change.Username && g.Password == change.Password && g.UUID == change.Uuid
}

func (s *singboxUserJournal) plan(c v1.EngineCommand, batch *v1.EngineSingboxUserBatch) (*singboxUserSwitch, error) {
	p := &singboxUserSwitch{Candidate: s.Current, Rollback: s.Current, BatchID: batch.BatchID, Digest: singboxDigest(batch)}
	p.Candidate.Command, p.Rollback.Command = c, c
	p.Candidate.Users = maps.Clone(s.Current.Users)
	p.Rollback.Users = maps.Clone(s.Current.Users)
	if p.Candidate.Users == nil {
		p.Candidate.Users = make(map[string]singboxUserRecord)
		p.Rollback.Users = make(map[string]singboxUserRecord)
	}
	services := make(map[string]*v1.EngineService)
	for _, svc := range c.Services {
		services[svc.ID] = svc
	}
	for _, change := range batch.Changes {
		id := change.GrantID
		previous, exists := s.Current.Users[id]
		if exists && (previous.ServiceID != change.ServiceID || previous.Version > change.Version || previous.CredentialVersion > change.CredentialVersion) {
			return nil, errInvalidSingboxUser
		}
		wanted := singboxUserRecord{ServiceID: change.ServiceID, Version: change.Version, CredentialVersion: change.CredentialVersion}
		digest := singboxDigest(change)
		if exists && previous.CredentialVersion == change.CredentialVersion {
			wanted.CredentialHash = previous.CredentialHash
		}
		if change.Action == "ensure" {
			fingerprint := singboxDigest([3]string{change.Username, change.Password, change.Uuid})
			if wanted.CredentialHash != "" && wanted.CredentialHash != fingerprint {
				return nil, errInvalidSingboxUser
			}
			wanted.CredentialHash = fingerprint
			svc := services[change.ServiceID]
			if svc == nil || !svc.Enabled || !v1.ValidSingboxSharedCredentials(svc, change) {
				return nil, errInvalidSingboxUser
			}
			if exists && previous.Version == change.Version && previous.Retry != digest && (!matchSingboxUser(change, previous.User) || previous.CredentialVersion != change.CredentialVersion) {
				return nil, errInvalidSingboxUser
			}
			if previous.User != nil && previous.CredentialVersion == change.CredentialVersion {
				if !matchSingboxUser(change, previous.User) {
					return nil, errInvalidSingboxUser
				}
				wanted.User, wanted.Meter = previous.User, previous.Meter
			} else {
				if s.Serial >= (quotaFirstMark>>8)-1 {
					return nil, errSingboxUserState
				}
				s.Serial++
				wanted.User = &singboxGrant{ServiceID: change.ServiceID, GrantID: id, Username: change.Username, Password: change.Password, UUID: change.Uuid, Mark: s.Serial << 8}
				if previous.User != nil {
					p.Rollback.Users[id] = singboxUserRecord{ServiceID: wanted.ServiceID, Version: wanted.Version, CredentialVersion: wanted.CredentialVersion, Retry: digest, CredentialHash: wanted.CredentialHash}
				}
			}
		} else {
			if exists && previous.Version == change.Version && (previous.User != nil || previous.CredentialVersion != change.CredentialVersion) {
				return nil, errInvalidSingboxUser
			}
			p.Rollback.Users[id] = wanted
		}
		p.Candidate.Users[id] = wanted
		p.Changes = append(p.Changes, singboxIntent{GrantID: id, ServiceID: change.ServiceID, Version: change.Version, CredentialVersion: change.CredentialVersion, Action: change.Action})
	}
	reserved := len(s.Tails) + len(s.Current.grants())
	for id, state := range p.Candidate.Users {
		if state.User != nil && (s.Current.Users[id].User == nil || state.User.Mark != s.Current.Users[id].User.Mark) {
			reserved++
		}
	}
	if len(p.Candidate.Users) > singboxMaxFences || reserved > singboxMaxTails {
		return nil, errSingboxUserState
	}
	if _, err := singboxGrantsByService(c, p.Candidate.grants()); err != nil {
		return nil, err
	}
	return p, nil
}

func sameSingboxGrants(a, b singboxUserConfig) bool {
	x, y := a.grants(), b.grants()
	compare := func(x, y singboxGrant) int { return strings.Compare(x.GrantID, y.GrantID) }
	slices.SortFunc(x, compare)
	slices.SortFunc(y, compare)
	return slices.Equal(x, y)
}

func (s *singboxUserJournal) retire(ctx context.Context, selected singboxUserConfig) error {
	active := make(map[uint32]bool)
	for _, mark := range selected.marks() {
		active[mark] = true
	}
	var retired []singboxUserRecord
	var abandoned []uint32
	for _, grant := range s.Current.Users {
		if grant.User != nil && !active[grant.User.Mark] {
			retired = append(retired, grant)
		}
		if grant.User != nil {
			active[grant.User.Mark] = true
		}
	}
	for _, mark := range s.Pending.Candidate.marks() {
		if !active[mark] {
			abandoned = append(abandoned, mark)
		}
	}
	if len(retired)+len(abandoned) == 0 {
		return nil
	}
	old, err := readSingboxMeter(ctx)
	if err != nil && !errors.Is(err, errSingboxMeterMissing) {
		return err
	}
	var marks []uint32
	for _, grant := range retired {
		marks = append(marks, grant.User.Mark)
	}
	marks = append(marks, abandoned...)
	marks = slices.DeleteFunc(marks, func(mark uint32) bool { _, exists := old.Counters[mark]; return !exists })
	var final singboxMeterReading
	if len(marks) > 0 {
		if final, err = retireSingboxMarks(ctx, marks); err != nil {
			return err
		}
	}
	for _, grant := range retired {
		count := final.Counters[grant.User.Mark]
		if count.Generation == "" || count.Generation == grant.Meter.Generation && (count.Uplink < grant.Meter.Uplink || count.Downlink < grant.Meter.Downlink) {
			lost := *grant.Meter
			lost.Missing, lost.Uplink, lost.Downlink = true, 0, 0
			s.Tails[grant.User.Mark] = &lost
			continue
		}
		s.Tails[grant.User.Mark] = counterForUser(grant, count)
	}
	if len(abandoned) > 0 {
		return removeSingboxMarks(ctx, abandoned)
	}
	return nil
}

func (s *singboxUserJournal) settle(ctx context.Context, dir string, counters []*v1.EngineSingboxCounter) error {
	var marks []uint32
	var digests []string
	for _, receipt := range counters {
		digest := singboxDigest(receipt)
		if slices.Contains(s.Settled, digest) {
			continue
		}
		var mark uint32
		for candidate, tail := range s.Tails {
			if *receipt == *tail {
				mark = candidate
				break
			}
		}
		if mark == 0 {
			return errSingboxUserState
		}
		marks, digests = append(marks, mark), append(digests, digest)
	}
	if len(marks) == 0 {
		return nil
	}
	// The Panel has durably committed these exact values. Kernel removal
	// is replayable while the journal still owns the immutable receipt.
	if err := removeSingboxMarks(ctx, marks); err != nil {
		return err
	}
	for _, mark := range marks {
		delete(s.Tails, mark)
	}
	s.Settled = append(s.Settled, digests...)
	if len(s.Settled) > 2*v1.MaxSingboxUserChanges {
		s.Settled = s.Settled[len(s.Settled)-2*v1.MaxSingboxUserChanges:]
	}
	return s.save(ctx, dir)
}

func (s *singboxUserJournal) collect() []*v1.EngineSingboxCounter {
	marks := slices.Sorted(maps.Keys(s.Tails))
	out := make([]*v1.EngineSingboxCounter, 0, min(len(marks), v1.MaxSingboxUserChanges))
	for _, mark := range marks[:cap(out)] {
		out = append(out, s.Tails[mark])
	}
	return out
}

func singboxUserJournalExists(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, singboxUserFile))
	return !errors.Is(err, os.ErrNotExist)
}

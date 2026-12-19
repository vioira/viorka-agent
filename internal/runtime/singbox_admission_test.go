package runtime

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func quotaConfigFixture() (singboxUserConfig, *quotaControl, *v1.EngineSingboxAdmission) {
	version, credential := uint64(4), uint64(2)
	cfg := singboxUserConfig{Command: v1.EngineCommand{Name: "sing-box", Revision: 9, RunIntent: "running", Services: []*v1.EngineService{
		{ID: "dedicated", ListenHost: "127.0.0.1", ListenPort: 1080, Enabled: true, Protocol: "socks5"},
		{ID: "shared", ListenHost: "127.0.0.1", ListenPort: 1081, Enabled: true, Protocol: "socks5", SharedUsers: true},
		{ID: "quic", ListenHost: "::1", ListenPort: 443, Enabled: true, Protocol: "tuic"},
	}}, Users: map[string]singboxUserRecord{"a": {Version: version, CredentialVersion: credential, ServiceID: "shared", User: &singboxGrant{ServiceID: "shared", GrantID: "a", Username: "alice", Mark: 0x4500}}}}
	ctrl := &quotaControl{Port: 50901, Secret: strings.Repeat("f", 64), Marks: map[string]uint32{"quic": quotaFirstMark}}
	p := &v1.EngineSingboxAdmission{Sequence: 7, Blocks: []*v1.EngineSingboxBlock{
		{ServiceID: "dedicated", Assignment: strings.Repeat("a", 32), Reason: "expired"},
		{GrantID: "a", Version: &version, CredentialVersion: &credential, Reason: "exhausted"},
		{ServiceID: "quic", Assignment: strings.Repeat("b", 32), Reason: "member_disabled"},
	}}
	return cfg, ctrl, p
}

func TestSingboxAdmissionLocalScope(t *testing.T) {
	c, ctrl, p := quotaConfigFixture()
	plan, err := resolveSingboxAdmission(c, ctrl, p)
	if err != nil || len(plan.TCP) != 1 || plan.TCP[0].String() != "127.0.0.1:1080" || len(plan.Marks) != 2 || plan.Marks[0] != 0x4500 || plan.Marks[1] != quotaFirstMark || len(plan.UDP) != 0 {
		t.Fatal("incorrectly resolved listener or grant", err)
	}
	legacy, err := resolveSingboxAdmission(c, nil, p)
	if err != nil || len(legacy.UDP) != 1 || legacy.UDP[0].String() != "[::1]:443" || len(legacy.Marks) != 1 {
		t.Fatal("legacy QUIC scope", err)
	}
	if !plan.union(legacy).valid() || len(plan.union(legacy).Marks) != 2 || len(plan.union(legacy).TCP) != 1 {
		t.Fatal("unsafe transition union")
	}
	for _, id := range []string{"shared", "other"} {
		p.Blocks[0].ServiceID = id
		if _, err := resolveSingboxAdmission(c, ctrl, p); !errors.Is(err, errAdmissionDrift) {
			t.Fatal("accepted a shared or unknown port")
		}
	}
	p.Blocks[0].ServiceID = "dedicated"
	c.Command.Services[0].Enabled = false
	if _, err := resolveSingboxAdmission(c, ctrl, p); !errors.Is(err, errAdmissionDrift) {
		t.Fatal("accepted disabled listener")
	}
	c.Command.Services[0].Enabled = true
	*p.Blocks[1].CredentialVersion++
	if _, err := resolveSingboxAdmission(c, ctrl, p); !errors.Is(err, errAdmissionDrift) {
		t.Fatal("accepted different credential version")
	}
	*p.Blocks[1].CredentialVersion--
	*p.Blocks[1].Version++
	if _, err := resolveSingboxAdmission(c, ctrl, p); !errors.Is(err, errAdmissionDrift) {
		t.Fatal("accepted different grant intent")
	}
	*p.Blocks[1].Version--
	ctrl.Marks["quic"] = 0x4500
	if _, err := resolveSingboxAdmission(c, ctrl, p); !errors.Is(err, errAdmissionDrift) {
		t.Fatal("accepted conflicting mark")
	}
	for _, invalid := range []singboxQuotaPlan{{Marks: []uint32{0}}, {Stamps: []uint32{0xff}}, {Marks: []uint32{0x100, 0x100}}, {TCP: []netip.AddrPort{{}}}} {
		if invalid.valid() {
			t.Fatal("unsafe persisted plan")
		}
	}
}

func TestSingboxAdmissionJournalAndOwnership(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no managed Linux services")
	}
	c, ctrl, p := quotaConfigFixture()
	d := t.TempDir()
	plan, err := resolveSingboxAdmission(c, ctrl, p)
	if err != nil {
		t.Fatal(err)
	}
	receipt := &v1.EngineSingboxAdmissionResult{Sequence: p.Sequence, PolicySHA256: p.Digest(), State: "applied", SampledAt: time.Now().UTC()}
	j := singboxQuotaJournal{EngineID: "engine-a", Revision: c.Command.Revision, Policy: p, Plan: plan, Receipt: receipt}
	if err := j.save(d); err != nil {
		t.Fatal(err)
	}
	read, err := loadQuotaJournal(d, "engine-a")
	if err != nil || !read.Plan.equal(plan) || read.Receipt.PolicySHA256 != p.Digest() {
		t.Fatal("journal did not round trip", err)
	}
	if _, err := loadQuotaJournal(d, "engine-b"); !errors.Is(err, errAdmissionDrift) {
		t.Fatal("journal crossed engine identities")
	}
	// A service cannot change ports under a gate, or pass the port to B.
	other := c.Command
	other.Services = []*v1.EngineService{{ID: "another", ListenHost: "0.0.0.0", ListenPort: 1080, Protocol: "socks5", Enabled: true}}
	if err := guardSingboxAdmission(d, c.Command, other); !errors.Is(err, errAdmissionDrift) {
		t.Fatal("held port was reassigned")
	}
	other.Services[0].ListenPort = 2050
	if err := guardSingboxAdmission(d, c.Command, other); err != nil {
		t.Fatal(err)
	}
	health, err := singboxHealthCommand(d, c.Command)
	if err != nil || !health.Services[0].AdmissionBlocked || health.Services[1].AdmissionBlocked || c.Command.Services[0].AdmissionBlocked {
		t.Fatal("health probe changed published state", err)
	}
	// A valid but unrelated port in a damaged journal must never become a
	// cold-start rule. The Panel policy digest alone does not cover it.
	read.Plan.TCP[0] = netip.MustParseAddrPort("127.0.0.1:1082")
	corrupted, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(d, singboxQuotaFile), corrupted, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadQuotaJournal(d, "engine-a"); !errors.Is(err, errAdmissionDrift) {
		t.Fatal("accepted a different socket in the saved plan")
	}
	j.Receipt.PolicySHA256 = strings.Repeat("0", 64)
	if err := j.save(d); err != nil {
		t.Fatal(err)
	}
	if _, err := loadQuotaJournal(d, "engine-a"); !errors.Is(err, errAdmissionDrift) {
		t.Fatal("accepted stale receipt")
	}
	if err := os.Chmod(filepath.Join(d, singboxQuotaFile), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadQuotaJournal(d, "engine-a"); !errors.Is(err, os.ErrPermission) {
		t.Fatal("accepted public journal")
	}
}

func TestSingboxAdmissionInterruptedBoundary(t *testing.T) {
	c, ctrl, p := quotaConfigFixture()
	stillHeld := &v1.EngineSingboxAdmission{Sequence: 8, Blocks: p.Blocks[1:]}
	earlier := &v1.EngineSingboxAdmission{Sequence: 7, Blocks: p.Blocks[:2]}
	j := singboxQuotaJournal{Policy: stillHeld, Prior: earlier}
	prior := j.previousPolicy(c)
	if !prior.Valid() || prior.Sequence != 8 || len(prior.Blocks) != 3 || len(j.Policy.Blocks) != 2 {
		t.Fatal("lost a gate during interrupted transition")
	}
	full, err := resolveSingboxAdmission(c, ctrl, prior)
	if err != nil {
		t.Fatal(err)
	}
	next, err := resolveSingboxAdmission(c, ctrl, stillHeld)
	if err != nil {
		t.Fatal(err)
	}
	one := full.released(next)
	if !one.valid() || len(one.TCP) != 1 || len(one.Marks) != 0 || len(one.UDP) != 0 || !releasingQuota(c, prior, stillHeld) {
		t.Fatal("release included an unrelated user")
	}
	// A held QUIC listener from a previous installation has no management
	// endpoint. That limitation must remain local to the QUIC identity.
	legacy, err := resolveSingboxAdmission(c, nil, prior)
	if err != nil {
		t.Fatal(err)
	}
	guard, err := resolveSingboxAdmission(c, nil, stillHeld)
	if err != nil {
		t.Fatal(err)
	}
	if !one.equal(legacy.released(guard)) {
		t.Fatal("unrelated legacy QUIC cleanup blocked a TCP release")
	}
}

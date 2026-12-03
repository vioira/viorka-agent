package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

var sharedUserMutex sync.Mutex

const meterTag = "viorka:meter"
const maxGrantRecords = 4096

type grantLedger struct {
	EngineID string                         `json:"engine_id"`
	Grants   map[string]v1.EngineUserChange `json:"grants"`
}

// Hashes and versions in the executor journal are not enough to reconstruct
// the active file after an ordinary service publication. Keep the authoritative
// per-grant intents (including revocation fences) in the owned 0700 directory.
func loadGrants(dir string) (grantLedger, error) {
	var ledger grantLedger
	err := readPrivate(filepath.Join(dir, "user-grants.json"), &ledger)
	if err != nil {
		return ledger, err
	}
	if ledger.EngineID == "" || ledger.Grants == nil || len(ledger.Grants) > maxGrantRecords {
		return ledger, os.ErrInvalid
	}
	for id, g := range ledger.Grants {
		c := v1.EngineCommand{Name: "xray", Version: v1.EngineVersion("xray"), Revision: 1, RunIntent: "running", UserChange: &g}
		if g.GrantID != id || g.Action == "inspect" || c.Validate(v1.EngineUserOperation) != nil {
			return ledger, os.ErrInvalid
		}
	}
	return ledger, nil
}
func (l grantLedger) save(dir string) error {
	data, err := json.Marshal(l)
	if err != nil || len(data) > 1<<20 {
		return os.ErrInvalid
	}
	return atomicEngineFile(filepath.Join(dir, "user-grants.json"), data, 0600)
}

func (m *Managed) renderManaged(dir string, c v1.EngineCommand) ([]byte, error) {
	if !c.UsesSharedUsers() {
		return Render(c)
	}
	ledger, err := loadGrants(dir)
	if err != nil {
		return nil, err
	}
	return renderWithGrants(c, dir, ledger.Grants)
}

// Service, grant and version remain unambiguous even when several generations
// of authenticated long connections are draining in the same engine process.
func grantLabel(g v1.EngineUserChange) string {
	return fmt.Sprintf("vu.%s.%s.%d", g.ServiceID, g.GrantID, g.Version)
}

type xrayClient struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Level int    `json:"level"`
	Flow  string `json:"flow,omitempty"`
}

func sharedClients(grants map[string]v1.EngineUserChange, svc string) []xrayClient {
	clients := []xrayClient{}
	for _, g := range grants {
		if g.ServiceID == svc && g.Action == "ensure" {
			clients = append(clients, xrayClient{g.Uuid, grantLabel(g), 1, "xtls-rprx-vision"})
		}
	}
	sort.Slice(clients, func(i, j int) bool { return clients[i].Email < clients[j].Email })
	return clients
}

// The binary and socket paths are Agent-owned. No user input can select a
// server address, executable, filename or command. Never expose stdout/stderr
// in diagnostics: successful queries can contain live UUIDs.
type limitedOutput struct {
	buf bytes.Buffer
	max int
}

func (b *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > b.max-b.buf.Len() {
		return 0, errors.New("engine response too large")
	}
	return b.buf.Write(p)
}
func xrayAPI(ctx context.Context, dir, operation string, input []byte, args ...string) ([]byte, error) {
	path := filepath.Join(dir, "users-api.sock")
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Type() != os.ModeSocket || info.Mode().Perm()&0077 != 0 || !recoveryOwned(info) {
		return nil, os.ErrPermission
	}
	bounded, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	argv := []string{"api", operation, "--server=unix://" + path, "--timeout=3"}
	cmd := exec.CommandContext(bounded, filepath.Join(dir, "xray"), append(argv, args...)...)
	cmd.Env = []string{"LANG=C", "HOME=/", "PATH=/usr/bin:/bin"}
	cmd.Stdin = bytes.NewReader(input)
	var output limitedOutput
	output.max = 2 << 20
	cmd.Stderr = io.Discard
	cmd.Stdout = &output
	if err = cmd.Run(); err != nil {
		return nil, errors.New("private engine API unavailable")
	}
	return output.buf.Bytes(), nil
}

type liveXrayUser struct {
	Email   string `json:"email"`
	Level   int    `json:"level"`
	Account struct {
		ID   string `json:"id"`
		Flow string `json:"flow"`
	} `json:"account"`
}

func inboundUsers(ctx context.Context, dir, tag string) ([]liveXrayUser, error) {
	// Enumerating the inbound also verifies that it exists. An absent user
	// must be distinguished from a failed query or a missing inbound.
	b, err := xrayAPI(ctx, dir, "inbounduser", nil, "-tag="+tag)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Users []liveXrayUser `json:"users"`
	}
	if len(bytes.TrimSpace(b)) == 0 || json.Unmarshal(b, &resp) != nil {
		return nil, os.ErrInvalid
	}
	return resp.Users, nil
}
func addLiveUser(ctx context.Context, dir, tag string, client xrayClient) error {
	payload, err := json.Marshal(map[string]any{"inbounds": []any{map[string]any{"protocol": "vless", "tag": tag, "port": 1, "settings": map[string]any{"decryption": "none", "clients": []xrayClient{client}}}}})
	if err != nil {
		return err
	}
	_, err = xrayAPI(ctx, dir, "adu", payload, "stdin:")
	return err
}
func removeLiveUser(ctx context.Context, dir, tag, email string) error {
	_, err := xrayAPI(ctx, dir, "rmu", nil, "-tag="+tag, email)
	return err
}
func uuidKey(id string) string {
	id = strings.ToLower(strings.ReplaceAll(id, "-", ""))
	if len(id) != 32 {
		return ""
	}
	// Xray's VLESS validator ignores UUID bytes 6 and 7.
	return id[:12] + id[16:]
}

func (m *Managed) changeUser(ctx context.Context, dir string, state managedState, u *v1.EngineUserChange, running bool) (*v1.EngineUserState, string) {
	sharedUserMutex.Lock()
	defer sharedUserMutex.Unlock()
	const unknown = "engine_result_unknown"
	ledger, err := loadGrants(dir)
	if err != nil || ledger.EngineID != state.EngineID {
		return nil, unknown
	}
	svcEnabled := false
	for _, svc := range state.Command.Services {
		if svc.ID == u.ServiceID && svc.SharedUsers {
			svcEnabled = svc.Enabled
			break
		}
	}
	old, known := ledger.Grants[u.GrantID]
	if known && (old.ServiceID != u.ServiceID || (u.Action != "inspect" && old.Version > u.Version)) {
		return nil, unknown
	}
	if u.Action == "ensure" && (!running || !svcEnabled || state.Command.RunIntent != "running") {
		return nil, "engine_config_unavailable"
	}
	result := &v1.EngineUserState{GrantID: u.GrantID, ServiceID: u.ServiceID, Version: u.Version}
	current := running && svcEnabled
	var live []liveXrayUser
	if current {
		live, err = inboundUsers(ctx, dir, u.ServiceID)
		if err != nil {
			return nil, unknown
		}
	}
	prefix := "vu." + u.ServiceID + "." + u.GrantID + "."
	match := func(g v1.EngineUserChange) bool {
		present := false
		for _, client := range live {
			if !strings.HasPrefix(client.Email, prefix) {
				continue
			}
			if g.Action != "ensure" || client.Email != grantLabel(g) || !strings.EqualFold(client.Account.ID, g.Uuid) || client.Level != 1 || client.Account.Flow != "xtls-rprx-vision" || present {
				return false
			}
			present = true
		}
		return present == (g.Action == "ensure")
	}
	if u.Action == "inspect" {
		if !known {
			returnAbsent := !slices.ContainsFunc(live, func(c liveXrayUser) bool { return strings.HasPrefix(c.Email, prefix) })
			if returnAbsent {
				result.Version = 0
				return result, ""
			}
			return nil, unknown
		}
		// A successful inspection reports the actual version at the node.
		result.Version = old.Version
		result.PersistencePending = !diskMatchesGrants(dir, state.Command, ledger.Grants)
		if !match(old) {
			// Report the durable high-water mark even if the runtime still
			// has an older version. Recovery must supersede that fence.
			result.PersistencePending = true
			result.Present = slices.ContainsFunc(live, func(client liveXrayUser) bool { return strings.HasPrefix(client.Email, prefix) })
			return result, ""
		}
		result.Present = old.Action == "ensure"
		return result, ""
	}
	if known && old.Version == u.Version && old != *u {
		return nil, unknown
	}
	if !known && len(ledger.Grants) >= maxGrantRecords {
		return nil, "engine_invalid_config"
	}
	if u.Action == "ensure" {
		// Reject collisions using Xray's actual lookup key. A credential for
		// another identity must never be overwritten by a successful AddUser.
		for id, g := range ledger.Grants {
			if id != u.GrantID && g.Action == "ensure" && g.ServiceID == u.ServiceID && uuidKey(g.Uuid) == uuidKey(u.Uuid) {
				return nil, "engine_invalid_config"
			}
		}
		for _, c := range live {
			if !strings.HasPrefix(c.Email, prefix) && uuidKey(c.Account.ID) == uuidKey(u.Uuid) {
				return nil, "engine_invalid_config"
			}
		}
		if err := primeUserCounter(ctx, dir, *u); err != nil {
			return nil, unknown
		}
	}
	ledger.Grants[u.GrantID] = *u
	if err := ledger.save(dir); err != nil {
		return nil, "engine_io_failed"
	}
	// Publish only the applied base and current grants. An unrelated draft is
	// never read here. The single active-task worker serializes base publishes.
	if state.Command.UsesSharedUsers() {
		data, err := renderWithGrants(state.Command, dir, ledger.Grants)
		if err != nil || atomicEngineFile(filepath.Join(dir, "config.json"), data, 0600) != nil {
			return nil, "engine_io_failed"
		}
	}
	if current && !match(*u) {
		for _, c := range live {
			if strings.HasPrefix(c.Email, prefix) {
				if err := removeLiveUser(ctx, dir, u.ServiceID, c.Email); err != nil {
					return nil, unknown
				}
			}
		}
		if u.Action == "ensure" {
			if err := addLiveUser(ctx, dir, u.ServiceID, xrayClient{u.Uuid, grantLabel(*u), 1, "xtls-rprx-vision"}); err != nil {
				return nil, unknown
			}
		}
		live, err = inboundUsers(ctx, dir, u.ServiceID)
		if err != nil || !match(*u) {
			return nil, unknown
		}
	}
	if u.Action == "revoke" && current {
		// Revocation takes precedence over warming a new counter. Telemetry
		// can retry the private measurement independently if stats are down.
		_ = primeUserCounter(ctx, dir, *u)
	}
	result.Present = u.Action == "ensure"
	return result, ""
}

func diskMatchesGrants(dir string, c v1.EngineCommand, grants map[string]v1.EngineUserChange) bool {
	expected, err := renderWithGrants(c, dir, grants)
	if err != nil {
		return false
	}
	got, err := os.ReadFile(filepath.Join(dir, "config.json"))
	return err == nil && bytes.Equal(expected, got)
}

type counterPair struct{ up, down *uint64 }

func xrayCounters(ctx context.Context, dir, pattern string) (map[string]*counterPair, error) {
	b, err := xrayAPI(ctx, dir, "statsquery", nil, "-pattern="+pattern)
	if err != nil {
		return nil, err
	}
	var response struct {
		Stat []struct {
			Name  string      `json:"name"`
			Value json.Number `json:"value"`
		} `json:"stat"`
	}
	if err = json.Unmarshal(b, &response); err != nil {
		return nil, err
	}
	result := map[string]*counterPair{}
	for _, stat := range response.Stat {
		fields := strings.Split(stat.Name, ">>>")
		if len(fields) != 4 || fields[0] != "user" || fields[2] != "traffic" {
			continue
		}
		pair := result[fields[1]]
		if pair == nil {
			pair = &counterPair{}
			result[fields[1]] = pair
		}
		var n uint64
		// The CLI can omit a named zero value and renders 64-bit values as
		// numbers or quoted decimals depending on the protobuf JSON codec.
		if stat.Value != "" {
			val, err := stat.Value.Int64()
			if err != nil || val < 0 {
				return nil, os.ErrInvalid
			}
			n = uint64(val)
		}
		switch fields[3] {
		case "uplink":
			pair.up = &n
		case "downlink":
			pair.down = &n
		}
	}
	return result, nil
}
func primeUserCounter(ctx context.Context, dir string, g v1.EngineUserChange) error {
	label := grantLabel(g)
	read := func() bool {
		counters, err := xrayCounters(ctx, dir, "user>>>"+label+">>>traffic>>>")
		p := counters[label]
		return err == nil && p != nil && p.up != nil && p.down != nil
	}
	if read() {
		return nil
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
	if err := removeLiveUser(ctx, dir, meterTag, label); err != nil {
		return err
	}
	if err := addLiveUser(ctx, dir, meterTag, xrayClient{id, label, 1, ""}); err != nil {
		return err
	}
	defer removeLiveUser(ctx, dir, meterTag, label)
	path := filepath.Join(dir, "users-meter.sock")
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Type() != os.ModeSocket || info.Mode().Perm()&0077 != 0 || !recoveryOwned(info) {
		return os.ErrPermission
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline := time.Now().Add(3 * time.Second)
	if t, ok := ctx.Deadline(); ok && t.Before(deadline) {
		deadline = t
	}
	if err = conn.SetDeadline(deadline); err != nil {
		return err
	}
	frame := append([]byte{0}, raw[:]...)
	// No payload bytes. The private inbound routes only into Xray blackhole.
	frame = append(frame, 0, 1, 0, 80, 1, 127, 0, 0, 1)
	if _, err = conn.Write(frame); err != nil {
		return err
	}
	if tcp, ok := conn.(*net.UnixConn); ok {
		_ = tcp.CloseWrite()
	}
	for time.Now().Before(deadline) {
		if read() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	return errors.New("identity counters unavailable")
}

func (m *Managed) UserTraffic(ctx context.Context) ([]*v1.EngineUserTraffic, bool, bool) {
	xray, warmed := m.xrayUserTraffic(ctx)
	singbox := m.singboxUserTraffic(ctx)
	// Interleave the two producers before pagination so a large set from one
	// engine cannot starve the other or the Xray warm-up continuation.
	samples := make([]*v1.EngineUserTraffic, 0, len(xray)+len(singbox))
	for i := 0; i < max(len(xray), len(singbox)); i++ {
		if i < len(xray) {
			samples = append(samples, xray[i])
		}
		if i < len(singbox) {
			samples = append(samples, singbox[i])
		}
	}
	m.trafficMu.Lock()
	defer m.trafficMu.Unlock()
	const pageSize = 96
	if len(samples) <= pageSize {
		m.trafficOffset = 0
		return samples, warmed, warmed
	}
	offset := m.trafficOffset
	if offset >= len(samples) {
		offset = 0
	}
	end := min(offset+pageSize, len(samples))
	more := end < len(samples)
	m.trafficOffset = 0
	if more {
		m.trafficOffset = end
	}
	return samples[offset:end], true, more || warmed
}

func (m *Managed) xrayUserTraffic(ctx context.Context) ([]*v1.EngineUserTraffic, bool) {
	sharedUserMutex.Lock()
	defer sharedUserMutex.Unlock()
	dir := filepath.Join(m.root, "xray")
	state, err := m.state("xray")
	if err != nil || !state.Installed || !state.Command.UsesSharedUsers() {
		return nil, false
	}
	ledger, err := loadGrants(dir)
	if err != nil || ledger.EngineID != state.EngineID {
		return nil, false
	}
	before, err := xrayGeneration(dir)
	if err != nil {
		return nil, false
	}
	counters, err := xrayCounters(ctx, dir, "user>>>vu.")
	if err != nil {
		return nil, false
	}
	// A restarted process has no counters for idle identities. Warm a bounded
	// group and request another real measurement whenever we made progress.
	// Limit time under the mutation lock and keep the previous stats readable.
	warm, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
	warmed := 0
	for _, g := range ledger.Grants {
		if pair := counters[grantLabel(g)]; pair != nil && pair.up != nil && pair.down != nil {
			continue
		}
		if warm.Err() != nil || warmed == 32 || primeUserCounter(warm, dir, g) != nil {
			break
		}
		warmed++
	}
	stop()
	after, err := xrayGeneration(dir)
	if err != nil || before != after {
		return nil, false
	}
	samples := make([]*v1.EngineUserTraffic, 0, len(counters))
	for label, p := range counters {
		fields := strings.Split(label, ".")
		if len(fields) != 4 || fields[0] != "vu" || p.up == nil || p.down == nil {
			continue
		}
		g, ok := ledger.Grants[fields[2]]
		if !ok || g.ServiceID != fields[1] {
			continue
		}
		version, err := strconv.ParseUint(fields[3], 10, 64)
		if err != nil || version == 0 || version > g.Version {
			continue
		}
		samples = append(samples, &v1.EngineUserTraffic{EngineID: state.EngineID, ServiceID: g.ServiceID, GrantID: g.GrantID, Version: version, Generation: hex.EncodeToString(before[:]), Uplink: *p.up, Downlink: *p.down})
	}
	sort.Slice(samples, func(i, j int) bool {
		a, b := samples[i], samples[j]
		return a.GrantID < b.GrantID || a.GrantID == b.GrantID && a.Version < b.Version
	})
	return samples, warmed > 0
}

// Alias-free sorted pagination lets a restored Panel discover identities which
// did not yet exist at the snapshot time. Generation covers the entire durable
// catalog, including revocations; concurrent writes invalidate continuation.
func (m *Managed) listUsers(ctx context.Context, dir string, state managedState, req v1.EngineUserList, running bool) (*v1.EngineUserPage, string) {
	sharedUserMutex.Lock()
	defer sharedUserMutex.Unlock()
	const unknown = "engine_result_unknown"
	ledger, err := loadGrants(dir)
	if os.IsNotExist(err) && !state.Command.UsesSharedUsers() {
		ledger = grantLedger{state.EngineID, map[string]v1.EngineUserChange{}}
	} else if err != nil || ledger.EngineID != state.EngineID {
		return nil, unknown
	}
	ids := make([]string, 0, len(ledger.Grants))
	for id := range ledger.Grants {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	hash := sha256.New()
	fmt.Fprintf(hash, "%s/%d\n", state.EngineID, state.Command.Revision)
	for _, id := range ids {
		g := ledger.Grants[id]
		fmt.Fprintf(hash, "%s/%s/%d/%s\n", id, g.ServiceID, g.Version, g.Action)
	}
	generation := hex.EncodeToString(hash.Sum(nil)[:16])
	if req.After != "" && req.Generation != generation {
		return nil, unknown
	}
	start := sort.Search(len(ids), func(i int) bool { return ids[i] > req.After })
	end := min(start+64, len(ids))
	page := &v1.EngineUserPage{Grants: []*v1.EngineUserState{}, Generation: generation}
	if end < len(ids) {
		page.NextAfter = ids[end-1]
	}
	enabled := map[string]bool{}
	for _, service := range state.Command.Services {
		enabled[service.ID] = service.Enabled && service.SharedUsers
	}
	live := map[string][]liveXrayUser{}
	diskOK := diskMatchesGrants(dir, state.Command, ledger.Grants)
	for _, id := range ids[start:end] {
		g := ledger.Grants[id]
		result := &v1.EngineUserState{ServiceID: g.ServiceID, GrantID: id, Version: g.Version, PersistencePending: !diskOK}
		if running && enabled[g.ServiceID] {
			users, ok := live[g.ServiceID]
			if !ok {
				users, err = inboundUsers(ctx, dir, g.ServiceID)
				if err != nil {
					return nil, unknown
				}
				live[g.ServiceID] = users
			}
			for _, u := range users {
				if strings.HasPrefix(u.Email, "vu."+g.ServiceID+"."+g.GrantID+".") {
					result.Present = true
					if g.Action != "ensure" || u.Email != grantLabel(g) || !strings.EqualFold(u.Account.ID, g.Uuid) {
						result.PersistencePending = true
					}
				}
			}
		}
		if (g.Action == "ensure") != result.Present {
			result.PersistencePending = true
		}
		page.Grants = append(page.Grants, result)
	}
	return page, ""
}

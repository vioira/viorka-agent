package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

var errQuotaCleanup = errors.New("sing-box quota subflow cleanup unconfirmed")
var quotaFlowID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

// The native, version-matched API client is the only local caller. Its two
// typed operations have no caller-selected URLs, filters or arguments. Do
// not include stderr, the response, connection IDs or secrets in diagnostics.
func (q *quotaControl) connectionAPI(ctx context.Context, dir, closeID string) (string, error) {
	args := []string{"api", "connection", "list", "--columns", "id,inbound,outbound,user,network"}
	if closeID != "" {
		if !quotaFlowID.MatchString(closeID) {
			return "", errQuotaCleanup
		}
		args = []string{"api", "connection", "close", closeID}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "sing-box"), args...)
	cmd.Dir = dir
	cmd.Env = []string{"LANG=C", "HOME=/", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", fmt.Sprintf("BOX_API_URL=http://127.0.0.1:%d", q.Port), "BOX_API_SECRET=" + q.Secret}
	output := &singboxMeterOutput{limit: 2 << 20}
	cmd.Stdout = output
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return "", errQuotaCleanup
	}
	return output.buffer.String(), nil
}

type quotaFlowKey struct{ inbound, user string }

func quotaFlowTargets(c singboxUserConfig, ctrl *quotaControl, p singboxQuotaPlan) (map[quotaFlowKey]uint32, error) {
	targets := map[quotaFlowKey]uint32{}
	if len(p.UDP) != 0 && ctrl == nil {
		return nil, errQuotaCleanup
	}
	for _, s := range c.Command.Services {
		if !s.Enabled || !v1.IsQUICInbound(s.Protocol) {
			continue
		}
		if !s.SharedUsers {
			if ctrl != nil && slices.Contains(p.Marks, ctrl.Marks[s.ID]) {
				targets[quotaFlowKey{s.ID, s.ID}] = ctrl.Marks[s.ID]
			}
			continue
		}
		for _, g := range c.Users {
			if g.ServiceID == s.ID && g.User != nil && slices.Contains(p.Marks, g.User.Mark) {
				if ctrl == nil {
					return nil, errQuotaCleanup
				}
				targets[quotaFlowKey{s.ID, g.User.authUser(s)}] = g.User.Mark
			}
		}
	}
	return targets, nil
}

func quotaFlowIDs(text string, targets map[quotaFlowKey]uint32) ([]string, error) {
	owned := make(map[string]quotaFlowKey, len(targets))
	for key, mark := range targets {
		prefix := fmt.Sprintf("sb-shared-%08x-", mark)
		if _, duplicate := owned[prefix]; duplicate || mark == 0 || mark & ^singboxMarkMask != 0 {
			return nil, errQuotaCleanup
		}
		owned[prefix] = key
	}
	var ids []string
	seen := map[string]bool{}
	for row := range strings.Lines(text) {
		fields := strings.Split(strings.TrimSuffix(row, "\n"), "\t")
		if len(fields) == 1 && fields[0] == "" {
			continue
		}
		if len(fields) != 5 {
			return nil, errQuotaCleanup
		}
		if fields[0] == "ID" || fields[0] == "id" {
			continue
		}
		_, inbound, ok := strings.Cut(fields[1], "/")
		if !ok {
			inbound = fields[1]
		}
		if !quotaFlowID.MatchString(fields[0]) || seen[fields[0]] {
			return nil, errQuotaCleanup
		}
		seen[fields[0]] = true
		_, outbound, ok := strings.Cut(fields[2], "/")
		if !ok {
			outbound = fields[2]
		}
		key := quotaFlowKey{inbound, fields[3]}
		_, hit := targets[key]
		const prefixSize = len("sb-shared-00000000-")
		var owner quotaFlowKey
		var marked bool
		if len(outbound) > prefixSize {
			owner, marked = owned[outbound[:prefixSize]]
		}
		if !hit && !marked {
			continue
		}
		// A matching mark with the wrong inbound or authenticated user
		// signals drift. Never close a connection on only one match.
		if !marked || owner != key {
			return nil, fmt.Errorf("inbound, user and marked outbound disagree: %w", errQuotaCleanup)
		}
		if fields[4] != "tcp" && fields[4] != "udp" {
			return nil, fmt.Errorf("unsupported network: %w", errQuotaCleanup)
		}
		// Validate the entire listing, but drain a bounded batch per pass.
		// Subsequent passes re-list. Never report success until it is empty.
		if len(ids) < 256 {
			ids = append(ids, fields[0])
		}
	}
	return ids, nil
}

func (m *Managed) cleanupQuotaFlows(ctx context.Context, dir string, c singboxUserConfig, ctrl *quotaControl, process string, p singboxQuotaPlan) error {
	proc := filepath.Join(m.hostRoot, "proc")
	targets, err := quotaFlowTargets(c, ctrl, p)
	if err == nil && len(targets) != 0 {
		err = m.closeQuotaFlows(ctx, dir, proc, process, ctrl, targets)
	}
	return errors.Join(err, closeQuotaSockets(ctx, proc, process, p))
}

func (m *Managed) closeQuotaFlows(ctx context.Context, dir, proc, process string, ctrl *quotaControl, targets map[quotaFlowKey]uint32) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	addr := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), ctrl.Port)
	for pass := 0; pass < 3; pass++ {
		listeners, err := managedListenerSockets(ctx, proc, m.root, "sing-box", "tcp", "0A")
		if err != nil || !listeners[addr] {
			return errQuotaCleanup
		}
		if id, err := m.singboxOwnedProcess(ctx, dir, ""); err != nil || id != process {
			return errQuotaCleanup
		}
		text, err := ctrl.connectionAPI(ctx, dir, "")
		if err != nil {
			return err
		}
		ids, err := quotaFlowIDs(text, targets)
		if err != nil || len(ids) == 0 {
			return err
		}
		if pass == 2 {
			break
		}
		for _, id := range ids {
			if _, err = ctrl.connectionAPI(ctx, dir, id); err != nil {
				return err
			}
		}
	}
	return errQuotaCleanup
}

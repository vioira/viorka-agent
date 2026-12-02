package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/google/nftables/userdata"
	"github.com/mdlayher/netlink"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"golang.org/x/sys/unix"
)

const admissionTable = "viorka_realm_admission"
const admissionMarker = "viorka_agent_admission_v1"
const admissionInput = "relay_input"

func admissionConn(ctx context.Context) (*nftables.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	until := time.Now().Add(2 * time.Second)
	if t, ok := ctx.Deadline(); ok && t.Before(until) {
		until = t
	}
	return nftables.New(nftables.AsLasting(), nftables.WithSockOptions(func(c *netlink.Conn) error { return c.SetDeadline(until) }))
}
func SupportsRelayAdmission() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := os.Stat("/proc/sys/net/netfilter/nf_conntrack_count"); err != nil {
		return false
	}
	conn, err := admissionConn(ctx)
	if err != nil {
		return false
	}
	defer conn.CloseLasting()
	// An unprivileged process cannot enumerate this family.
	_, err = conn.ListTablesOfFamily(nftables.TableFamilyINet)
	return err == nil
}

type admissionRule struct {
	key   string
	exprs []expr.Any
}

func relayAdmissionRules(c v1.EngineCommand) []admissionRule {
	// Keep conntrack active before suspending a path. This rule only loads
	// state and never emits a verdict, including when every path is open.
	rules := []admissionRule{{"track", []expr.Any{&expr.Ct{Key: expr.CtKeySTATE, Register: 1}}}}
	seen := map[string]bool{}
	for _, svc := range c.Services {
		if !svc.Enabled || !svc.AdmissionBlocked || c.RunIntent != "running" {
			continue
		}
		ip := netip.MustParseAddr(svc.ListenHost)
		listener := serviceListener{addr: netip.AddrPortFrom(ip, uint16(svc.ListenPort)), network: v1.InboundNetwork(svc.Protocol)}
		matches := serviceMatch(listener, false)
		matches = matches[:len(matches)-1] // remove accounting counter
		matches = append(matches, &expr.Ct{Key: expr.CtKeySTATE, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binary.NativeEndian.AppendUint32(nil, expr.CtStateBitNEW)})
		if listener.network == "tcp" {
			matches = append(matches, &expr.Payload{Base: expr.PayloadBaseTransportHeader, DestRegister: 1, Offset: 13, Len: 1}, &expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 1, Mask: []byte{0x12}, Xor: []byte{0}}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{0x02}})
		}
		matches = append(matches, &expr.Verdict{Kind: expr.VerdictDrop})
		key := listener.network + "/" + listener.addr.String()
		if !seen[key] {
			rules = append(rules, admissionRule{key, matches})
			seen[key] = true
		}
	}
	return rules
}

func admissionComment(key string) []byte {
	return userdata.AppendString(nil, userdata.TypeComment, "viorka-admission-v1:"+key)
}
func admissionKey(b []byte) (string, bool) {
	if len(b) < 3 || b[0] != byte(userdata.TypeComment) || int(b[1]) != len(b)-2 || b[len(b)-1] != 0 {
		return "", false
	}
	return strings.CutPrefix(string(b[2:len(b)-1]), "viorka-admission-v1:")
}
func admissionMatches(got, want []expr.Any) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		a, e := expr.Marshal(byte(nftables.TableFamilyINet), got[i])
		b, f := expr.Marshal(byte(nftables.TableFamilyINet), want[i])
		if e != nil || f != nil || !bytes.Equal(a, b) {
			return false
		}
	}
	return true
}
func admissionChain(conn *nftables.Conn, t *nftables.Table) (*nftables.Chain, error) {
	marker, err := conn.ListChain(t, admissionMarker)
	if err != nil || marker.Hooknum != nil {
		return nil, os.ErrPermission
	}
	c, err := conn.ListChain(t, admissionInput)
	if err != nil || c.Hooknum == nil || *c.Hooknum != *nftables.ChainHookInput || c.Priority == nil || *c.Priority != *nftables.ChainPriorityFilter || c.Type != nftables.ChainTypeFilter || c.Policy == nil || *c.Policy != nftables.ChainPolicyAccept {
		return nil, os.ErrPermission
	}
	return c, nil
}
func inspectAdmission(ctx context.Context, conn *nftables.Conn, t *nftables.Table, chain *nftables.Chain, desired []admissionRule, mutate bool) error {
	current, err := conn.GetRules(t, chain)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, rule := range current {
		if err := ctx.Err(); err != nil {
			return err
		}
		key, ok := admissionKey(rule.UserData)
		if !ok || seen[key] {
			return os.ErrPermission
		}
		i := slices.IndexFunc(desired, func(s admissionRule) bool { return s.key == key })
		if i >= 0 && admissionMatches(rule.Exprs, desired[i].exprs) {
			seen[key] = true
			continue
		}
		if !mutate {
			return errors.New("relay admission filter differs")
		}
		if err := conn.DelRule(rule); err != nil {
			return err
		}
	}
	for _, rule := range desired {
		if seen[rule.key] {
			continue
		}
		if !mutate {
			return errors.New("relay admission filter missing")
		}
		conn.AddRule(&nftables.Rule{Table: t, Chain: chain, UserData: admissionComment(rule.key), Exprs: rule.exprs})
	}
	return nil
}
func setRelayAdmission(ctx context.Context, c v1.EngineCommand, verifyOnly bool) error {
	conn, err := admissionConn(ctx)
	if err != nil {
		return err
	}
	defer conn.CloseLasting()
	t, err := conn.ListTableOfFamily(admissionTable, nftables.TableFamilyINet)
	var ch *nftables.Chain
	rules := relayAdmissionRules(c)
	if errors.Is(err, unix.ENOENT) && !verifyOnly {
		t = conn.CreateTable(&nftables.Table{Name: admissionTable, Family: nftables.TableFamilyINet})
		conn.AddChain(&nftables.Chain{Name: admissionMarker, Table: t})
		accept := nftables.ChainPolicyAccept
		ch = conn.AddChain(&nftables.Chain{Name: admissionInput, Table: t, Type: nftables.ChainTypeFilter, Hooknum: nftables.ChainHookInput, Priority: nftables.ChainPriorityFilter, Policy: &accept})
		for _, r := range rules {
			conn.AddRule(&nftables.Rule{Table: t, Chain: ch, UserData: admissionComment(r.key), Exprs: r.exprs})
		}
	} else {
		if err != nil {
			return err
		}
		ch, err = admissionChain(conn, t)
		if err != nil {
			return err
		}
		if err = inspectAdmission(ctx, conn, t, ch, rules, !verifyOnly); err != nil {
			return err
		}
	}
	if verifyOnly {
		return nil
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = conn.Flush(); err != nil {
		return err
	}
	ch, err = admissionChain(conn, t)
	if err != nil {
		return err
	}
	if err = inspectAdmission(ctx, conn, t, ch, rules, false); err != nil {
		return fmt.Errorf("verify relay admission: %w", err)
	}
	return nil
}

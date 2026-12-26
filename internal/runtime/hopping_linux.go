package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/google/nftables/userdata"
	"golang.org/x/sys/unix"
)

const hoppingOwner = "viorka_hy2_v1"
const hoppingChain = "hy2_prerouting"

func SupportsHopping() bool { return SupportsRelayAdmission() }

func hoppingTable(name string) string {
	if name == "sing-box" {
		return "viorka_hy2_singbox"
	}
	return "viorka_hy2_xray"
}

// Check the kernel's UDP listeners once, not one bind per port. Connected
// outgoing sockets are tracked by conntrack and are not listening services.
func checkHoppingSockets(ctx context.Context, root string, listeners []hopListener) error {
	if len(listeners) == 0 {
		return nil
	}
	for _, name := range []string{"udp", "udp6"} {
		f, err := os.Open(filepath.Join(root, "proc", "net", name))
		if name == "udp6" && os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		err = scanHoppingSockets(ctx, f, listeners)
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func scanHoppingSockets(ctx context.Context, f *os.File, listeners []hopListener) error {
	scanner := bufio.NewScanner(f)
	for n := 0; scanner.Scan(); n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 || n > 1048576 {
			return os.ErrInvalid
		}
		if fields[3] != "07" {
			continue
		}
		socket, err := procEndpoint(fields[1])
		if err != nil {
			return err
		}
		for _, l := range listeners {
			a, b := socket.Addr(), l.Target.Addr()
			if !l.Ports.Contains(int(socket.Port())) || socket.Port() == l.Target.Port() {
				continue
			}
			if a == b || a == netip.IPv6Unspecified() || b == netip.IPv6Unspecified() || a.Is4() == b.Is4() && (a.IsUnspecified() || b.IsUnspecified()) {
				return errHoppingOccupied
			}
		}
	}
	return scanner.Err()
}

// Match only UDP addressed to this host, never transit packets. Port-only
// DNAT retains the original local IP on hosts with multiple IPv4/IPv6 addresses.
func hoppingExpressions(l hopListener) []expr.Any {
	port := func(n int) []byte { return binary.BigEndian.AppendUint16(nil, uint16(n)) }
	match := servicePortLoad(serviceListener{network: "udp", addr: l.Target}, false)
	match = append(match,
		&expr.Cmp{Register: 1, Op: expr.CmpOpGte, Data: port(l.Ports.Start)},
		&expr.Cmp{Register: 1, Op: expr.CmpOpLte, Data: port(l.Ports.End)})
	if l.Ports.Contains(int(l.Target.Port())) {
		match = append(match, &expr.Cmp{Register: 1, Op: expr.CmpOpNeq, Data: port(int(l.Target.Port()))})
	}
	return append(match,
		&expr.Fib{Register: 1, FlagDADDR: true, ResultADDRTYPE: true},
		&expr.Cmp{Register: 1, Op: expr.CmpOpEq, Data: binary.NativeEndian.AppendUint32(nil, unix.RTN_LOCAL)},
		&expr.Immediate{Register: 1, Data: port(int(l.Target.Port()))},
		&expr.NAT{Type: expr.NATTypeDestNAT, Family: unix.NFPROTO_INET, RegProtoMin: 1, RegProtoMax: 1, Specified: true})
}

func hoppingTag(l hopListener) []byte {
	return userdata.AppendString(nil, userdata.TypeComment, fmt.Sprintf("%s:%s/%d-%d", hoppingOwner, l.Target, l.Ports.Start, l.Ports.End))
}

func readHoppingChain(conn *nftables.Conn, t *nftables.Table) (*nftables.Chain, error) {
	owner, err := conn.ListChain(t, hoppingOwner)
	if err != nil || owner.Hooknum != nil {
		return nil, os.ErrPermission
	}
	c, err := conn.ListChain(t, hoppingChain)
	if err != nil || c.Hooknum == nil || *c.Hooknum != *nftables.ChainHookPrerouting || c.Priority == nil || *c.Priority != *nftables.ChainPriorityNATDest || c.Type != nftables.ChainTypeNAT || c.Policy == nil || *c.Policy != nftables.ChainPolicyAccept {
		return nil, os.ErrPermission
	}
	return c, nil
}

func checkHoppingRules(ctx context.Context, conn *nftables.Conn, t *nftables.Table, ch *nftables.Chain, want []hopListener, mutate bool) error {
	rules, err := conn.GetRules(t, ch)
	if err != nil {
		return err
	}
	pending := make(map[string]hopListener, len(want))
	for _, l := range want {
		pending[string(hoppingTag(l))] = l
	}
	for _, rule := range rules {
		if err := ctx.Err(); err != nil {
			return err
		}
		tag := string(rule.UserData)
		if l, ok := pending[tag]; ok && admissionMatches(rule.Exprs, hoppingExpressions(l)) {
			delete(pending, tag)
			continue
		}
		// Do not flush a table, chain or rule belonging to another owner.
		if !mutate || !ownedHoppingRule(rule) {
			return os.ErrPermission
		}
		if err := conn.DelRule(rule); err != nil {
			return err
		}
	}
	if !mutate && len(pending) > 0 {
		return errors.New("missing Hysteria2 port forwarding rule")
	}
	for tag, l := range pending {
		conn.AddRule(&nftables.Rule{Table: t, Chain: ch, UserData: []byte(tag), Exprs: hoppingExpressions(l)})
	}
	return nil
}

func ownedHoppingRule(rule *nftables.Rule) bool {
	raw := rule.UserData
	if len(raw) < 4 {
		return false
	}
	text, ok := strings.CutPrefix(string(raw[2:len(raw)-1]), hoppingOwner+":")
	if !ok {
		return false
	}
	target, ports, ok := strings.Cut(text, "/")
	if !ok {
		return false
	}
	addr, err := netip.ParseAddrPort(target)
	if err != nil {
		return false
	}
	l := hopListener{Target: addr}
	if _, err = fmt.Sscanf(ports, "%d-%d", &l.Ports.Start, &l.Ports.End); err != nil || !l.valid() {
		return false
	}
	return bytes.Equal(raw, hoppingTag(l)) && admissionMatches(rule.Exprs, hoppingExpressions(l))
}

func syncHopping(ctx context.Context, name string, listeners []hopListener, verify bool) error {
	if name != "sing-box" && name != "xray" {
		return os.ErrInvalid
	}
	conn, err := admissionConn(ctx)
	if err != nil {
		return err
	}
	defer conn.CloseLasting()
	t, err := conn.ListTableOfFamily(hoppingTable(name), nftables.TableFamilyINet)
	var ch *nftables.Chain
	if errors.Is(err, unix.ENOENT) {
		if len(listeners) == 0 {
			return nil
		}
		if verify {
			return err
		}
		t = conn.CreateTable(&nftables.Table{Name: hoppingTable(name), Family: nftables.TableFamilyINet})
		conn.AddChain(&nftables.Chain{Name: hoppingOwner, Table: t})
		accept := nftables.ChainPolicyAccept
		ch = conn.AddChain(&nftables.Chain{Table: t, Name: hoppingChain, Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityNATDest, Type: nftables.ChainTypeNAT, Policy: &accept})
		for _, l := range listeners {
			conn.AddRule(&nftables.Rule{Table: t, Chain: ch, UserData: hoppingTag(l), Exprs: hoppingExpressions(l)})
		}
	} else {
		if err != nil {
			return err
		}
		ch, err = readHoppingChain(conn, t)
		if err != nil {
			return err
		}
		if err = checkHoppingRules(ctx, conn, t, ch, listeners, !verify); err != nil || verify {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = conn.Flush(); err != nil {
		return fmt.Errorf("commit Hysteria2 port forwarding: %w", err)
	}
	ch, err = readHoppingChain(conn, t)
	if err != nil {
		return err
	}
	return checkHoppingRules(ctx, conn, t, ch, listeners, false)
}

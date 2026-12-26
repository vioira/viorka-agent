package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/google/nftables/userdata"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// This separate inet table contains only accounting rules. It never changes a
// packet verdict, address, mark, firewall policy or another application's table.
const serviceTable = "viorka_service_accounting"
const markerChain = "viorka_agent_counters_v1"

const counterPrefix = "viorka-meter-v1:"

var serviceCounterRules = make(chan struct{}, 1)

type directionCount struct {
	epoch [16]byte
	bytes uint64
	rule  *nftables.Rule
}

func serviceKey(l serviceListener) [32]byte {
	return sha256.Sum256([]byte(l.sample.EngineID + "\x00" + l.sample.ServiceID + "\x00" + l.network + "\x00" + l.addr.String()))
}

func serviceMatch(l serviceListener, output bool) []expr.Any {
	return append(servicePortLoad(l, output),
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binary.BigEndian.AppendUint16(nil, l.addr.Port())},
		&expr.Counter{})
}

// servicePortLoad matches the listener's address and transport and loads the
// transport port into register 1 for a single-port or range comparison.
func servicePortLoad(l serviceListener, output bool) []expr.Any {
	ip := l.addr.Addr()
	var rules []expr.Any
	// The IPv6 wildcard can receive IPv4-mapped connections on dual-stack
	// listeners. IPv4 wildcard sockets only receive IPv4.
	if !ip.Is6() || !ip.IsUnspecified() {
		family := byte(unix.NFPROTO_IPV4)
		offset := uint32(16)
		if output {
			offset = 12
		}
		if ip.Is6() {
			family = unix.NFPROTO_IPV6
			offset = 24
			if output {
				offset = 8
			}
		}
		rules = append(rules, &expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{family}})
		if !ip.IsUnspecified() {
			rules = append(rules, &expr.Payload{Base: expr.PayloadBaseNetworkHeader, DestRegister: 1, Offset: offset, Len: uint32(ip.BitLen() / 8)}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip.AsSlice()})
		}
	}
	protocol := byte(unix.IPPROTO_TCP)
	if l.network == "udp" {
		protocol = unix.IPPROTO_UDP
	}
	portOffset := uint32(2)
	if output {
		portOffset = 0
	}
	return append(rules,
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{protocol}},
		&expr.Payload{Base: expr.PayloadBaseTransportHeader, DestRegister: 1, Offset: portOffset, Len: 2},
	)
}

func readDirection(conn *nftables.Conn, desired map[[32]byte]serviceListener, existing []*nftables.Rule) (map[[32]byte]directionCount, error) {
	counts := make(map[[32]byte]directionCount, len(desired))
	for _, rule := range existing {
		// Only parse the single libnftables-compatible comment we write. The
		// kernel permits arbitrary user data from other local administrators.
		tag := rule.UserData
		if len(tag) < 3 || tag[0] != byte(userdata.TypeComment) || int(tag[1]) != len(tag)-2 || tag[len(tag)-1] != 0 {
			return nil, errors.New("unrecognized counter rule metadata")
		}
		text, marked := strings.CutPrefix(string(tag[2:len(tag)-1]), counterPrefix)
		data, err := hex.DecodeString(text)
		if !marked || err != nil || len(data) != 48 || len(rule.Exprs) == 0 {
			return nil, errors.New("unexpected rule in service counter chain")
		}
		key := ([32]byte)(data[:32])
		counter, ok := rule.Exprs[len(rule.Exprs)-1].(*expr.Counter)
		if !ok {
			return nil, errors.New("service byte counter is missing")
		}
		if _, ok := desired[key]; !ok {
			if conn != nil {
				if err := conn.DelRule(rule); err != nil {
					return nil, err
				}
			}
			continue
		}
		if _, ok := counts[key]; ok {
			return nil, errors.New("duplicate service byte counter")
		}
		counts[key] = directionCount{([16]byte)(data[32:]), counter.Bytes, rule}
	}
	return counts, nil
}

func startCounterPair(conn *nftables.Conn, chains [2]*nftables.Chain, listener serviceListener, key [32]byte, previous [2]directionCount) ([16]byte, error) {
	var epoch [16]byte
	rand.Read(epoch[:])
	tag := userdata.AppendString(nil, userdata.TypeComment, counterPrefix+hex.EncodeToString(key[:])+hex.EncodeToString(epoch[:]))
	for i, chain := range chains {
		if previous[i].rule != nil {
			if err := conn.DelRule(previous[i].rule); err != nil {
				return epoch, err
			}
		}
		conn.AddRule(&nftables.Rule{Table: chain.Table, Chain: chain, UserData: tag, Exprs: serviceMatch(listener, i == 1)})
	}
	return epoch, nil
}

func updateServiceCounters(ctx context.Context, listeners []serviceListener) error {
	return reconcileCounterRules(ctx, func() error { return serviceCounters(ctx, listeners, true) })
}

func reconcileCounterRules(ctx context.Context, update func() error) error {
	select {
	case serviceCounterRules <- struct{}{}:
		defer func() { <-serviceCounterRules }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return update()
}

func readServiceCounters(ctx context.Context, listeners []serviceListener) error {
	if len(listeners) == 0 {
		return nil
	}
	return serviceCounters(ctx, listeners, false)
}

func serviceCounters(ctx context.Context, listeners []serviceListener, reconcile bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(2 * time.Second)
	if t, ok := ctx.Deadline(); ok && t.Before(deadline) {
		deadline = t
	}
	conn, err := nftables.New(nftables.AsLasting(), nftables.WithSockOptions(func(c *netlink.Conn) error { return c.SetDeadline(deadline) }))
	if err != nil {
		return err
	}
	defer conn.CloseLasting()
	table, err := conn.ListTableOfFamily(serviceTable, nftables.TableFamilyINet)
	create := errors.Is(err, unix.ENOENT)
	if err != nil && !create {
		return err
	}
	if create {
		if len(listeners) == 0 {
			return nil
		}
		if !reconcile {
			return err
		}
		table = conn.CreateTable(&nftables.Table{Name: serviceTable, Family: nftables.TableFamilyINet})
		conn.AddChain(&nftables.Chain{Name: markerChain, Table: table})
	} else if _, err = conn.ListChain(table, markerChain); err != nil {
		return fmt.Errorf("verify counter table ownership: %w", err)
	}
	desired := make(map[[32]byte]serviceListener, len(listeners))
	for _, l := range listeners {
		desired[serviceKey(l)] = l
	}
	var chains [2]*nftables.Chain
	var directions [2]map[[32]byte]directionCount
	for i, name := range []string{"service_input", "service_output"} {
		hook := nftables.ChainHookInput
		if i == 1 {
			hook = nftables.ChainHookOutput
		}
		chain := &nftables.Chain{Name: name, Table: table, Hooknum: hook, Priority: nftables.ChainPriorityFilter, Type: nftables.ChainTypeFilter}
		var rules []*nftables.Rule
		if create {
			conn.AddChain(chain)
		} else {
			current, err := conn.ListChain(table, name)
			if err != nil {
				return err
			}
			if current.Type != chain.Type || current.Hooknum == nil || *current.Hooknum != *hook {
				return errors.New("unexpected service counter chain")
			}
			rules, err = conn.GetRules(table, chain)
			if err != nil {
				return err
			}
		}
		chains[i] = chain
		var ruleWriter *nftables.Conn
		if reconcile {
			ruleWriter = conn
		}
		directions[i], err = readDirection(ruleWriter, desired, rules)
		if err != nil {
			return err
		}
	}
	// Both directions belong to the same epoch. If either rule disappears,
	// reset the pair atomically so that a new epoch always begins at zero.
	for key, l := range desired {
		in, out := directions[0][key], directions[1][key]
		if in.rule == nil || out.rule == nil || in.epoch != out.epoch {
			if !reconcile {
				continue
			}
			epoch, err := startCounterPair(conn, chains, l, key, [2]directionCount{in, out})
			if err != nil {
				return err
			}
			directions[0][key] = directionCount{epoch: epoch}
			directions[1][key] = directionCount{epoch: epoch}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if reconcile {
		if err := conn.Flush(); err != nil {
			return err
		}
	}
	for key, l := range desired {
		in, out := directions[0][key], directions[1][key]
		if !reconcile && (in.rule == nil || out.rule == nil || in.epoch != out.epoch) {
			continue
		}
		if in.bytes > math.MaxInt64 || out.bytes > math.MaxInt64-in.bytes {
			continue
		}
		total := in.bytes + out.bytes
		l.sample.Bytes = &total
		l.sample.CounterEpoch = hex.EncodeToString(in.epoch[:])
	}
	return nil
}

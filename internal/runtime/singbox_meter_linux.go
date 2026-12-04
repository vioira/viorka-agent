package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

const (
	singboxMeterTable     = "viorka_singbox_meter"
	singboxMeterOwner     = "viorka-singbox-meter-v1:"
	singboxMeterMaxMarks  = 4096
	singboxMeterMaxOutput = 8 << 20
	singboxMeterTimeout   = 5 * time.Second
)

var singboxMeterLock = make(chan struct{}, 1)

func lockSingboxMeter(ctx context.Context) (func(), error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case singboxMeterLock <- struct{}{}:
		return func() { <-singboxMeterLock }, nil
	}
}

func singboxMeterGeneration() (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(nonce[:]), nil
}

func validSingboxMeterGeneration(s string) bool {
	if len(s) != 32 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validSingboxMark(mark uint32) bool {
	return mark != 0 && mark&^singboxMarkMask == 0
}

func sortedSingboxMarks(marks []uint32) ([]uint32, error) {
	if len(marks) > singboxMeterMaxMarks {
		return nil, errors.New("too many sing-box meter marks")
	}
	ids := slices.Clone(marks)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	for _, mark := range ids {
		if !validSingboxMark(mark) {
			return nil, errors.New("invalid sing-box meter mark")
		}
	}
	return ids, nil
}

type singboxMeterOutput struct {
	buffer bytes.Buffer
	limit  int
}

func (b *singboxMeterOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buffer.Len() {
		return 0, errors.New("nftables response exceeded size limit")
	}
	return b.buffer.Write(p)
}

func singboxNft(ctx context.Context, script string, args ...string) ([]byte, error) {
	var path string
	for _, candidate := range []string{"/usr/sbin/nft", "/sbin/nft", "/usr/bin/nft", "/bin/nft"} {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			path = candidate
			break
		}
	}
	if path == "" {
		return nil, errSingboxMeterUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, singboxMeterTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "HOME=/"}
	cmd.WaitDelay = time.Second
	var stdout = singboxMeterOutput{limit: singboxMeterMaxOutput}
	var stderr = singboxMeterOutput{limit: 4096}
	cmd.Stdin = strings.NewReader(script)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if len(args) > 1 && args[0] == "-j" && args[1] == "list" &&
			strings.Contains(stderr.buffer.String(), "No such file or directory") &&
			strings.Contains(stderr.buffer.String(), "list table inet "+singboxMeterTable) {
			return nil, errSingboxMeterMissing
		}
		return nil, fmt.Errorf("sing-box nftables command: %w", err)
	}
	return stdout.buffer.Bytes(), nil
}

func singboxCheckSocketMark(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%w: open mark probe socket: %w", errSingboxMeterUnavailable, err)
	}
	defer unix.Close(fd)
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_MARK, int(singboxMarkMask)); err != nil {
		return fmt.Errorf("%w: set socket mark: %w", errSingboxMeterUnavailable, err)
	}
	return nil
}

func singboxCheckMarkPolicy(ctx context.Context, marks []uint32) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := netlink.Dial(unix.NETLINK_ROUTE, nil)
	if err != nil {
		return fmt.Errorf("inspect mark routing policy: %w", err)
	}
	defer conn.Close()
	deadline := time.Now().Add(singboxMeterTimeout)
	if t, ok := ctx.Deadline(); ok && t.Before(deadline) {
		deadline = t
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	// The Linux fib_rule_hdr has eight one-byte fields followed by a u32.
	const headerSize = 12
	for _, family := range []byte{unix.AF_INET, unix.AF_INET6} {
		data := make([]byte, headerSize)
		data[0] = family
		msgs, err := conn.Execute(netlink.Message{
			Header: netlink.Header{Type: unix.RTM_GETRULE, Flags: netlink.Request | netlink.Dump},
			Data:   data,
		})
		if err != nil {
			return fmt.Errorf("inspect mark routing policy: %w", err)
		}
		for _, msg := range msgs {
			if len(msg.Data) < headerSize {
				return errors.New("invalid policy routing rule")
			}
			if msg.Data[0] != family {
				continue
			}
			ad, err := netlink.NewAttributeDecoder(msg.Data[headerSize:])
			if err != nil {
				return err
			}
			var hasMark bool
			var mark uint32
			mask := ^uint32(0)
			for ad.Next() {
				switch ad.Type() {
				case unix.FRA_FWMARK:
					mark, hasMark = ad.Uint32(), true
				case unix.FRA_FWMASK:
					mask = ad.Uint32()
				}
			}
			if err := ad.Err(); err != nil {
				return err
			}
			if hasMark && singboxMarkPolicyConflict(mark, mask, marks) {
				return errSingboxMeterConflict
			}
		}
	}
	return nil
}

func singboxMarkPolicyConflict(mark, mask uint32, marks []uint32) bool {
	mark &= mask
	if mask&singboxMarkMask == 0 || mark&^singboxMarkMask != 0 {
		return false
	}
	// An empty set means an enable-time check across all usable marks.
	if len(marks) == 0 {
		return true
	}
	for _, candidate := range marks {
		if (candidate&mask == mark) != (mark == 0) {
			return true
		}
	}
	return false
}

func writeSingboxMeterBase(dst io.Writer, table, generation string) {
	fmt.Fprintf(dst, "create table inet %s\n", table)
	fmt.Fprintf(dst, "add counter inet %s generation { comment %q; }\n", table, singboxMeterOwner+generation)
	fmt.Fprintf(dst, "add map inet %s uplink { type mark : counter; }\n", table)
	fmt.Fprintf(dst, "add map inet %s downlink { type mark : counter; }\n", table)
	fmt.Fprintf(dst, "add map inet %s stamp { type mark : verdict; }\n", table)
	fmt.Fprintf(dst, "add chain inet %s outbound { type filter hook postrouting priority -120; policy accept; }\n", table)
	fmt.Fprintf(dst, "add chain inet %s inbound { type filter hook input priority 10; policy accept; }\n", table)
	fmt.Fprintf(dst, "add rule inet %s outbound ct direction original meta mark & %#x vmap @stamp\n", table, singboxMarkMask)
	fmt.Fprintf(dst, "add rule inet %s outbound ct direction original counter name meta mark & %#x map @uplink\n", table, singboxMarkMask)
	fmt.Fprintf(dst, "add rule inet %s inbound ct direction reply counter name ct mark & %#x map @downlink\n", table, singboxMarkMask)
}

func singboxMeterObject(prefix string, mark uint32) string {
	return fmt.Sprintf("%s_%06x", prefix, mark)
}

func writeSingboxMeterEnrollment(dst io.Writer, table string, mark uint32, generation string) {
	stamp := singboxMeterObject("stamp", mark)
	if generation != "" {
		fmt.Fprintf(dst, "create chain inet %s %s\n", table, stamp)
		for _, direction := range []string{"up", "down"} {
			fmt.Fprintf(dst, "add counter inet %s %s { comment %q; }\n",
				table, singboxMeterObject(direction, mark), singboxMeterOwner+generation)
		}
		fmt.Fprintf(dst, "add rule inet %s %s ct mark set (ct mark & %#x) | %#x\n", table, stamp, ^singboxMarkMask, mark)
	}
	fmt.Fprintf(dst, "add element inet %s stamp { %#x : jump %s }\n", table, mark, stamp)
	fmt.Fprintf(dst, "add element inet %s uplink { %#x : %s }\n", table, mark, singboxMeterObject("up", mark))
	fmt.Fprintf(dst, "add element inet %s downlink { %#x : %s }\n", table, mark, singboxMeterObject("down", mark))
}

func probeSingboxMeter(ctx context.Context) error {
	unlock, err := lockSingboxMeter(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := singboxCheckSocketMark(ctx); err != nil {
		return err
	}
	if err := singboxCheckMarkPolicy(ctx, nil); err != nil {
		return err
	}
	if _, err := readSingboxMeterTable(ctx); err != nil && !errors.Is(err, errSingboxMeterMissing) {
		return err
	}
	generation, err := singboxMeterGeneration()
	if err != nil {
		return err
	}
	var script strings.Builder
	table := "viorka_meter_probe_" + generation
	writeSingboxMeterBase(&script, table, generation)
	writeSingboxMeterEnrollment(&script, table, singboxMarkMask, generation)
	writeSingboxRetirementFence(&script, generation)
	if _, err := singboxNft(ctx, script.String(), "-c", "-f", "-"); err != nil {
		return fmt.Errorf("%w: validate meter rules: %w", errSingboxMeterUnavailable, err)
	}
	return nil
}

type singboxNftObject struct {
	Family  string            `json:"family"`
	Name    string            `json:"name"`
	Table   string            `json:"table"`
	Type    string            `json:"type"`
	Map     string            `json:"map"`
	Hook    string            `json:"hook"`
	Policy  string            `json:"policy"`
	Prio    int               `json:"prio"`
	Chain   string            `json:"chain"`
	Comment string            `json:"comment"`
	Flags   []string          `json:"flags"`
	Bytes   *uint64           `json:"bytes"`
	Elems   []json.RawMessage `json:"elem"`
	Expr    []any             `json:"expr"`
}

func checkSingboxMeterMap(o singboxNftObject, reference string, entries map[uint32]int) bool {
	kind := "counter"
	if reference == "stamp" {
		kind = "verdict"
	}
	if o.Type != "mark" || o.Map != kind || len(o.Elems) > singboxMeterMaxMarks || len(o.Flags) != 0 {
		return false
	}
	mapped := make(map[uint32]bool)
	for _, elem := range o.Elems {
		var pair []json.RawMessage
		var mark uint32
		if json.Unmarshal(elem, &pair) != nil || len(pair) != 2 || json.Unmarshal(pair[0], &mark) != nil ||
			!validSingboxMark(mark) || mapped[mark] {
			return false
		}
		mapped[mark] = true
		if reference == "stamp" {
			var verdict struct {
				Jump struct{ Target string }
			}
			if json.Unmarshal(pair[1], &verdict) != nil || verdict.Jump.Target != singboxMeterObject("stamp", mark) {
				return false
			}
		} else {
			var counter string
			if json.Unmarshal(pair[1], &counter) != nil || counter != singboxMeterObject(reference, mark) {
				return false
			}
		}
		entries[mark]++
	}
	return true
}

type nftObject = map[string]any

func singboxMeterBaseExpr(direction, source, name string, isVerdictMap bool) []any {
	match := nftObject{"match": nftObject{"op": "==", "left": nftObject{"ct": nftObject{"key": "direction"}}, "right": direction}}
	mapped := nftObject{"key": nftObject{"&": []any{nftObject{source: nftObject{"key": "mark"}}, float64(singboxMarkMask)}}, "data": "@" + name}
	if isVerdictMap {
		return []any{match, nftObject{"vmap": mapped}}
	}
	return []any{match, nftObject{"counter": nftObject{"map": mapped}}}
}

func checkSingboxMeterRules(rules map[string][][]any, ids map[uint32]singboxMeterCounter) bool {
	outbound := [][]any{singboxMeterBaseExpr("original", "meta", "stamp", true), singboxMeterBaseExpr("original", "meta", "uplink", false)}
	inbound := [][]any{singboxMeterBaseExpr("reply", "ct", "downlink", false)}
	if len(rules) != len(ids)+2 || !reflect.DeepEqual(rules["outbound"], outbound) || !reflect.DeepEqual(rules["inbound"], inbound) {
		return false
	}
	for mark := range ids {
		key := nftObject{"ct": nftObject{"key": "mark"}}
		stamp := rules[singboxMeterObject("stamp", mark)]
		matches := func(preserve uint32) bool {
			value := nftObject{"|": []any{nftObject{"&": []any{key, float64(preserve)}}, float64(mark)}}
			want := [][]any{{nftObject{"mangle": nftObject{"key": key, "value": value}}}}
			return reflect.DeepEqual(stamp, want)
		}
		// nft may include the bits that the OR overwrites in the canonical AND mask.
		if !matches(^singboxMarkMask) && !matches(^singboxMarkMask|mark) {
			return false
		}
	}
	return true
}

func decodeSingboxMeter(data []byte) (singboxMeterReading, error) {
	var body struct {
		Objects []map[string]singboxNftObject `json:"nftables"`
	}
	if err := json.Unmarshal(data, &body); err != nil || len(body.Objects) > 6*singboxMeterMaxMarks+16 {
		return singboxMeterReading{}, fmt.Errorf("%w: invalid table dump", errSingboxMeterInconsistent)
	}
	reading := singboxMeterReading{Counters: make(map[uint32]singboxMeterCounter)}
	counters, maps, chains := make(map[string]singboxNftObject), make(map[string]singboxNftObject), make(map[string]singboxNftObject)
	rules := make(map[string][][]any)
	foundTable := false
	for _, item := range body.Objects {
		if len(item) != 1 {
			return singboxMeterReading{}, errSingboxMeterInconsistent
		}
		for kind, o := range item {
			if kind == "metainfo" {
				continue
			}
			if o.Family != "inet" || kind != "table" && o.Table != singboxMeterTable {
				return singboxMeterReading{}, errSingboxMeterInconsistent
			}
			var group map[string]singboxNftObject
			switch kind {
			case "table":
				if foundTable || o.Name != singboxMeterTable || len(o.Flags) != 0 {
					return singboxMeterReading{}, errSingboxMeterInconsistent
				}
				foundTable = true
			case "counter":
				group = counters
			case "map":
				group = maps
			case "chain":
				group = chains
			case "rule":
				rules[o.Chain] = append(rules[o.Chain], o.Expr)
			default:
				return singboxMeterReading{}, errSingboxMeterInconsistent
			}
			if group != nil {
				if _, exists := group[o.Name]; o.Name == "" || exists {
					return singboxMeterReading{}, errSingboxMeterInconsistent
				}
				group[o.Name] = o
			}
		}
	}
	owner := counters["generation"]
	reading.Generation = strings.TrimPrefix(owner.Comment, singboxMeterOwner)
	out, in := chains["outbound"], chains["inbound"]
	if !foundTable || !strings.HasPrefix(owner.Comment, singboxMeterOwner) || !validSingboxMeterGeneration(reading.Generation) ||
		owner.Bytes == nil || *owner.Bytes != 0 || len(maps) != 3 || out.Type != "filter" || out.Hook != "postrouting" ||
		out.Prio != -120 || out.Policy != "accept" || in.Type != "filter" || in.Hook != "input" || in.Prio != 10 || in.Policy != "accept" {
		return singboxMeterReading{}, fmt.Errorf("%w: unowned or unexpected base table", errSingboxMeterInconsistent)
	}
	entries := make(map[uint32]int)
	if !checkSingboxMeterMap(maps["uplink"], "up", entries) || !checkSingboxMeterMap(maps["downlink"], "down", entries) ||
		!checkSingboxMeterMap(maps["stamp"], "stamp", entries) {
		return singboxMeterReading{}, fmt.Errorf("%w: invalid mark map", errSingboxMeterInconsistent)
	}
	for name, up := range counters {
		suffix, ok := strings.CutPrefix(name, "up_")
		if !ok {
			continue
		}
		number, err := strconv.ParseUint(suffix, 16, 32)
		mark := uint32(number)
		down := counters[singboxMeterObject("down", mark)]
		stamp := chains[singboxMeterObject("stamp", mark)]
		generation := strings.TrimPrefix(up.Comment, singboxMeterOwner)
		if err != nil || !validSingboxMark(mark) || name != singboxMeterObject("up", mark) ||
			!strings.HasPrefix(up.Comment, singboxMeterOwner) || !validSingboxMeterGeneration(generation) ||
			up.Comment != down.Comment || up.Bytes == nil || down.Bytes == nil ||
			stamp.Name == "" || stamp.Type != "" || stamp.Hook != "" || stamp.Policy != "" ||
			entries[mark] != 0 && entries[mark] != 3 {
			return singboxMeterReading{}, fmt.Errorf("%w: invalid counter pair", errSingboxMeterInconsistent)
		}
		reading.Counters[mark] = singboxMeterCounter{generation, *up.Bytes, *down.Bytes, entries[mark] == 3}
		delete(entries, mark)
	}
	count := len(reading.Counters)
	if len(entries) != 0 || count > singboxMeterMaxMarks || len(counters) != 2*count+1 ||
		len(chains) != count+2 || !checkSingboxMeterRules(rules, reading.Counters) {
		return singboxMeterReading{}, fmt.Errorf("%w: unexpected rule or unmatched counter", errSingboxMeterInconsistent)
	}
	return reading, nil
}

func readSingboxMeterTable(ctx context.Context) (singboxMeterReading, error) {
	payload, err := singboxNft(ctx, "", "-j", "list", "table", "inet", singboxMeterTable)
	if err != nil {
		return singboxMeterReading{}, err
	}
	return decodeSingboxMeter(payload)
}

func readSingboxMeter(ctx context.Context) (singboxMeterReading, error) {
	ctx, cancel := context.WithTimeout(ctx, singboxMeterTimeout)
	defer cancel()
	unlock, err := lockSingboxMeter(ctx)
	if err != nil {
		return singboxMeterReading{}, err
	}
	defer unlock()
	return readVerifiedSingboxMeter(ctx)
}

func ensureSingboxMeter(ctx context.Context, marks []uint32) (singboxMeterReading, error) {
	ids, err := sortedSingboxMarks(marks)
	if err != nil {
		return singboxMeterReading{}, err
	}
	unlock, err := lockSingboxMeter(ctx)
	if err != nil {
		return singboxMeterReading{}, err
	}
	defer unlock()
	old, err := readSingboxMeterTable(ctx)
	missing := errors.Is(err, errSingboxMeterMissing)
	if err != nil && !missing {
		return singboxMeterReading{}, err
	}
	if len(ids) == 0 {
		return old, nil
	}
	if err := singboxCheckSocketMark(ctx); err != nil {
		return singboxMeterReading{}, err
	}
	if err := singboxCheckMarkPolicy(ctx, ids); err != nil {
		return singboxMeterReading{}, err
	}
	var script strings.Builder
	generation := old.Generation
	if missing {
		generation, err = singboxMeterGeneration()
		if err != nil {
			return singboxMeterReading{}, err
		}
		writeSingboxMeterBase(&script, singboxMeterTable, generation)
	}
	newCount := len(old.Counters)
	for _, mark := range ids {
		counter, exists := old.Counters[mark]
		if counter.Active {
			continue
		}
		epoch := ""
		if !exists {
			newCount++
			if newCount > singboxMeterMaxMarks {
				return singboxMeterReading{}, errors.New("sing-box meter capacity reached")
			}
			epoch, err = singboxMeterGeneration()
			if err != nil {
				return singboxMeterReading{}, err
			}
		}
		writeSingboxMeterEnrollment(&script, singboxMeterTable, mark, epoch)
	}
	if script.Len() == 0 {
		return old, nil
	}
	if _, err := singboxNft(ctx, script.String(), "-f", "-"); err != nil {
		return singboxMeterReading{}, err
	}
	current, err := readSingboxMeterTable(ctx)
	if err != nil {
		return singboxMeterReading{}, err
	}
	if current.Generation != generation {
		return singboxMeterReading{}, errSingboxMeterInconsistent
	}
	for _, mark := range ids {
		now := current.Counters[mark]
		if previous, existed := old.Counters[mark]; !now.Active || existed && now.Generation != previous.Generation {
			return singboxMeterReading{}, errSingboxMeterInconsistent
		}
	}
	return current, nil
}

func writeSingboxRetirementFence(dst io.Writer, nonce string) {
	// The short-lived nft process owns this otherwise empty table. The
	// kernel's NETLINK_URELEASE notifier removes owner tables and waits for
	// synchronize_rcu() before that socket closes. Reading after the nft
	// process exits therefore includes packets traversing the old maps
	// during the retirement transaction. The table needs no later cleanup.
	fmt.Fprintf(dst, "add table inet viorka_meter_fence_%s { flags owner; }\n", nonce)
}

func retireSingboxMarks(ctx context.Context, marks []uint32) (singboxMeterReading, error) {
	ids, err := sortedSingboxMarks(marks)
	if err != nil {
		return singboxMeterReading{}, err
	}
	unlock, err := lockSingboxMeter(ctx)
	if err != nil {
		return singboxMeterReading{}, err
	}
	defer unlock()
	old, err := readSingboxMeterTable(ctx)
	if err != nil {
		return singboxMeterReading{}, err
	}
	var script strings.Builder
	for _, mark := range ids {
		counter, exists := old.Counters[mark]
		if !exists {
			return singboxMeterReading{}, errSingboxMeterMissing
		}
		if counter.Active {
			for _, name := range []string{"stamp", "uplink", "downlink"} {
				fmt.Fprintf(&script, "delete element inet %s %s { %#x }\n", singboxMeterTable, name, mark)
			}
		}
	}
	if len(ids) == 0 {
		return old, nil
	}
	nonce, err := singboxMeterGeneration()
	if err != nil {
		return singboxMeterReading{}, err
	}
	// Retried retirement also waits for earlier in-flight lookups even when
	// every supplied mark was already detached.
	writeSingboxRetirementFence(&script, nonce)
	if _, err := singboxNft(ctx, script.String(), "-f", "-"); err != nil {
		return singboxMeterReading{}, err
	}
	current, err := readSingboxMeterTable(ctx)
	if err != nil {
		return singboxMeterReading{}, err
	}
	if current.Generation != old.Generation {
		return singboxMeterReading{}, errSingboxMeterInconsistent
	}
	for _, mark := range ids {
		counter, exists := current.Counters[mark]
		if !exists || counter.Active || counter.Generation != old.Counters[mark].Generation {
			return singboxMeterReading{}, errSingboxMeterInconsistent
		}
	}
	return current, nil
}

func removeSingboxMarks(ctx context.Context, marks []uint32) error {
	ids, err := sortedSingboxMarks(marks)
	if err != nil {
		return err
	}
	unlock, err := lockSingboxMeter(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	old, err := readSingboxMeterTable(ctx)
	if errors.Is(err, errSingboxMeterMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	var script strings.Builder
	for _, mark := range ids {
		counter, exists := old.Counters[mark]
		if !exists {
			continue
		}
		if counter.Active {
			return errors.New("cannot remove an active sing-box counter")
		}
		ch := singboxMeterObject("stamp", mark)
		fmt.Fprintf(&script, "flush chain inet %s %s\ndelete chain inet %s %s\n", singboxMeterTable, ch, singboxMeterTable, ch)
		for _, direction := range []string{"up", "down"} {
			fmt.Fprintf(&script, "delete counter inet %s %s\n", singboxMeterTable, singboxMeterObject(direction, mark))
		}
	}
	if script.Len() == 0 {
		return nil
	}
	_, err = singboxNft(ctx, script.String(), "-f", "-")
	return err
}

func dropSingboxMeter(ctx context.Context) error {
	return removeSingboxMeter(ctx, false)
}

func removeSingboxMeter(ctx context.Context, discardCounters bool) error {
	unlock, err := lockSingboxMeter(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	reading, err := readSingboxMeterTable(ctx)
	if errors.Is(err, errSingboxMeterMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if !discardCounters && len(reading.Counters) != 0 {
		return errors.New("cannot remove a sing-box meter with unsettled counters")
	}
	_, err = singboxNft(ctx, "", "delete", "table", "inet", singboxMeterTable)
	return err
}

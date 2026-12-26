package v1

import (
	"slices"
	"strconv"
	"strings"
)

const Hysteria2HoppingCapability = "engine.inbound.hysteria2.port_hopping.v1"

type PortRange struct{ Start, End int }

func (r PortRange) Contains(port int) bool { return r.Start <= port && port <= r.End }
func (r PortRange) Overlaps(other PortRange) bool {
	return r.Start <= other.End && other.Start <= r.End
}

// ParseHoppingPorts accepts bounded decimal ports and inclusive ranges. Never
// expand a user-supplied range into individual sockets, tasks or firewall rules.
func ParseHoppingPorts(raw string) ([]PortRange, bool) {
	if raw == "" || len(raw) > 191 || strings.Count(raw, ",") >= 16 {
		return nil, false
	}
	var ranges []PortRange
	count := 0
	parse := func(s string) int {
		n, err := strconv.ParseUint(s, 10, 16)
		if err != nil || n == 0 || s[0] == '0' {
			return 0
		}
		return int(n)
	}
	for part := range strings.SplitSeq(raw, ",") {
		first, last, pair := strings.Cut(part, "-")
		r := PortRange{Start: parse(first)}
		r.End = r.Start
		if pair {
			r.End = parse(last)
		}
		if r.Start == 0 || r.End < r.Start {
			return nil, false
		}
		for _, prev := range ranges {
			if r.Overlaps(prev) {
				return nil, false
			}
		}
		ranges = append(ranges, r)
		count += r.End - r.Start + 1
	}
	return ranges, count >= 2
}

func FormatHoppingPorts(ranges []PortRange) string {
	var parts []string
	for _, r := range ranges {
		p := strconv.Itoa(r.Start)
		if r.End != r.Start {
			p += "-" + strconv.Itoa(r.End)
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ",")
}

func PortSetsOverlap(a int, aPorts string, b int, bPorts string) bool {
	if a == b {
		return true
	}
	if aPorts == "" && bPorts == "" {
		return false
	}
	left, _ := ParseHoppingPorts(aPorts)
	right, _ := ParseHoppingPorts(bPorts)
	for _, r := range left {
		if r.Contains(b) || slices.ContainsFunc(right, r.Overlaps) {
			return true
		}
	}
	for _, r := range right {
		if r.Contains(a) {
			return true
		}
	}
	return false
}

func (c EngineCommand) UsesHopping() bool {
	return slices.ContainsFunc(c.Services, func(s *EngineService) bool { return s != nil && s.HoppingPorts != "" })
}

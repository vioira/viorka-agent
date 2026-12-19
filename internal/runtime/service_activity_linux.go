package runtime

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type serviceListener struct {
	name, network   string
	addr            netip.AddrPort
	enabled, shared bool
	sample          *v1.TelemetryEngineServiceActivity
}

type serviceListenerCache struct {
	mu      sync.Mutex
	engines map[string]serviceListenerSnapshot
}

type serviceListenerSnapshot struct {
	file      os.FileInfo
	listeners []serviceListener
}

func sameServiceState(current, previous os.FileInfo) bool {
	return previous != nil && os.SameFile(current, previous) && current.Size() == previous.Size() &&
		current.Mode() == previous.Mode() && current.ModTime() == previous.ModTime()
}

// ServiceActivity reads the applied local state. All IDs sent to the Panel
// originate in that state; peer addresses never come from forwarded headers.
func (m *Managed) ServiceActivity(ctx context.Context) []*v1.TelemetryEngineServiceActivity {
	return m.sampleServiceActivity(ctx, true)
}

func (m *Managed) ServiceCounters(ctx context.Context) []*v1.TelemetryEngineServiceActivity {
	return m.sampleServiceActivity(ctx, false)
}

func (m *Managed) serviceListeners() ([]serviceListener, error) {
	m.listenerCache.mu.Lock()
	defer m.listenerCache.mu.Unlock()
	if m.listenerCache.engines == nil {
		m.listenerCache.engines = make(map[string]serviceListenerSnapshot, 3)
	}
	var listeners []serviceListener
	for _, name := range []string{"sing-box", "xray", "realm"} {
		path := filepath.Join(m.root, name, "state.json")
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			delete(m.listenerCache.engines, name)
			continue
		}
		if err != nil {
			return nil, err
		}
		snapshot := m.listenerCache.engines[name]
		if !sameServiceState(info, snapshot.file) {
			delete(m.listenerCache.engines, name)
			current, err := m.readServiceListeners(name)
			if err != nil {
				return nil, err
			}
			after, err := os.Lstat(path)
			if err != nil || !sameServiceState(after, info) {
				return nil, errors.New("applied service state changed during sampling")
			}
			snapshot = serviceListenerSnapshot{file: info, listeners: current}
			m.listenerCache.engines[name] = snapshot
		}
		for _, listener := range snapshot.listeners {
			sample := *listener.sample
			listener.sample = &sample
			listeners = append(listeners, listener)
		}
	}
	return listeners, nil
}

func (m *Managed) readServiceListeners(name string) ([]serviceListener, error) {
	state, err := m.state(name)
	if err != nil {
		return nil, err
	}
	if !state.Installed || len(state.Command.Services) == 0 {
		return nil, nil
	}
	if state.EngineID == "" || state.Command.Name != name || state.Command.Validate("engine.apply") != nil {
		return nil, errors.New("invalid applied service state")
	}
	listeners := make([]serviceListener, 0, len(state.Command.Services))
	for _, svc := range state.Command.Services {
		ip, err := netip.ParseAddr(svc.ListenHost)
		if err != nil {
			return nil, err
		}
		sample := &v1.TelemetryEngineServiceActivity{EngineID: state.EngineID, ServiceID: svc.ID, Revision: state.Command.Revision}
		listeners = append(listeners, serviceListener{
			name: name, network: v1.InboundNetwork(svc.Protocol), addr: netip.AddrPortFrom(ip, uint16(svc.ListenPort)),
			enabled: svc.Enabled && state.Command.RunIntent == "running", shared: svc.SharedUsers, sample: sample,
		})
	}
	return listeners, nil
}

func (m *Managed) reconcileServiceCounters(ctx context.Context) error {
	return reconcileCounterRules(ctx, func() error {
		listeners, err := m.serviceListeners()
		if err != nil {
			return err
		}
		return serviceCounters(ctx, listeners, true)
	})
}

func (m *Managed) sampleServiceActivity(ctx context.Context, includePeers bool) []*v1.TelemetryEngineServiceActivity {
	listeners, err := m.serviceListeners()
	if err != nil {
		m.rememberMeterStatus(v1.ServiceMeterTableError)
		m.logger.Debug("Applied service state unavailable", "error", err)
		return nil
	}
	m.counterBoot.Do(func() {
		// A host reboot loses the kernel counters. Restore the currently
		// applied rules once; subsequent samples only observe the counters.
		if err := m.reconcileServiceCounters(ctx); err != nil {
			m.logger.Debug("Service byte counter initialization unavailable", "error", err)
		}
	})
	err = readServiceCounters(ctx, listeners)
	m.rememberMeterStatus(serviceMeterStatus(err, listeners))
	if err != nil && len(listeners) != 0 {
		m.logger.Debug("Service byte counters unavailable", "error", err)
	}
	if len(listeners) == 0 {
		return nil
	}
	if includePeers {
		if err := collectTCPPeers(ctx, "/proc", m.root, listeners); err != nil {
			m.logger.Debug("Service socket snapshot unavailable", "error", err)
		}
	}
	samples := make([]*v1.TelemetryEngineServiceActivity, 0, len(listeners))
	// Preserve room for the remaining full telemetry groups in a 64 KiB frame.
	peerBudget := 240
	for _, l := range listeners {
		if len(l.sample.Peers) > peerBudget {
			l.sample.Peers = l.sample.Peers[:peerBudget]
		}
		peerBudget -= len(l.sample.Peers)
		samples = append(samples, l.sample)
	}
	return samples
}

func boundedEntries(path string, limit int) ([]os.DirEntry, error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(limit + 1)
	if len(entries) > limit {
		return nil, errors.New("process observation limit exceeded")
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return entries, err
}

// Build the inode allowlist from descriptors of the exact managed executable.
// A foreign process bound to the same port cannot supply a customer's peer IP.
func managedSocketOwners(ctx context.Context, proc string, binaries map[string]string) (map[string]string, error) {
	owners := make(map[string]string)
	if len(binaries) == 0 {
		return owners, nil
	}
	entries, err := boundedEntries(proc, 65536)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		dir := filepath.Join(proc, entry.Name())
		exe, _ := os.Readlink(filepath.Join(dir, "exe"))
		name, ok := binaries[exe]
		if !ok && strings.HasPrefix(exe, "/lib/ld-musl-") {
			for binary, engine := range binaries {
				if engine == "sing-box" && gcompatSingboxArgs(dir, exe, binary, false) != nil {
					name, ok = engine, true
					break
				}
			}
		}
		if !ok {
			continue
		}
		fds, err := boundedEntries(filepath.Join(dir, "fd"), 65536)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, fd := range fds {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			target, _ := os.Readlink(filepath.Join(dir, "fd", fd.Name()))
			if strings.HasPrefix(target, "socket:[") && strings.HasSuffix(target, "]") {
				if len(owners) >= 196608 {
					return nil, errors.New("socket observation limit exceeded")
				}
				owners[target[8:len(target)-1]] = name
			}
		}
	}
	return owners, nil
}

func procEndpoint(field string) (netip.AddrPort, error) {
	raw, port, ok := strings.Cut(field, ":")
	if !ok {
		return netip.AddrPort{}, errors.New("invalid proc address")
	}
	b, err := hex.DecodeString(raw)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return netip.AddrPort{}, errors.New("invalid proc address")
	}
	for i := 0; i < len(b); i += 4 {
		binary.BigEndian.PutUint32(b[i:], binary.NativeEndian.Uint32(b[i:]))
	}
	n, err := strconv.ParseUint(port, 16, 16)
	if err != nil {
		return netip.AddrPort{}, err
	}
	ip, _ := netip.AddrFromSlice(b)
	return netip.AddrPortFrom(ip.Unmap(), uint16(n)), nil
}

type peerSnapshot struct {
	listening bool
	count     uint64
	ips       []string
}

func observedSockets(ctx context.Context, path string, owners map[string]string, byPort map[uint16][]int, listeners []serviceListener, observations []peerSnapshot) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for n := 0; scanner.Scan(); n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if n > 1048576 {
			return errors.New("TCP observation limit exceeded")
		}
		fields := strings.Fields(scanner.Text())
		if n == 0 {
			continue
		}
		if len(fields) < 10 {
			return errors.New("invalid proc TCP row")
		}
		engine, ok := owners[fields[9]]
		if !ok || (fields[3] != "01" && fields[3] != "0A") {
			continue
		}
		local, err := procEndpoint(fields[1])
		if err != nil {
			return err
		}
		for _, i := range byPort[local.Port()] {
			l := listeners[i]
			ip := l.addr.Addr()
			if l.name != engine || !(ip == local.Addr() || ip.IsUnspecified() && (ip.Is6() || local.Addr().Is4())) {
				continue
			}
			p := &observations[i]
			if fields[3] == "0A" {
				p.listening = true
				continue
			}
			remote, err := procEndpoint(fields[2])
			if err != nil {
				return err
			}
			peer := remote.Addr().String()
			p.count++
			if len(p.ips) < 16 && !slices.Contains(p.ips, peer) {
				p.ips = append(p.ips, peer)
			}
		}
	}
	return scanner.Err()
}

func collectTCPPeers(ctx context.Context, proc, root string, listeners []serviceListener) error {
	observations := make([]peerSnapshot, len(listeners))
	byPort := make(map[uint16][]int)
	binaries := make(map[string]string)
	for i, l := range listeners {
		if l.enabled && l.network == "tcp" {
			binaries[filepath.Join(root, l.name, l.name)] = l.name
			byPort[l.addr.Port()] = append(byPort[l.addr.Port()], i)
		}
	}
	owners, err := managedSocketOwners(ctx, proc, binaries)
	if err != nil || len(owners) == 0 {
		return err
	}
	for _, name := range []string{"tcp", "tcp6"} {
		err := observedSockets(ctx, filepath.Join(proc, "net", name), owners, byPort, listeners, observations)
		if name == "tcp6" && os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read TCP sockets: %w", err)
		}
	}
	for i, obs := range observations {
		if obs.listening {
			listeners[i].sample.PeerCount = &obs.count
			slices.Sort(obs.ips)
			listeners[i].sample.Peers = obs.ips
		}
	}
	return nil
}

// An unconnected UDP socket owned by the managed Realm binary verifies the
// listener even if the destination application does not answer unsolicited data.
func realmUDPSockets(ctx context.Context, proc, root string) (map[netip.AddrPort]bool, error) {
	return realmListenerSockets(ctx, proc, root, "udp", "07")
}
func realmListenerSockets(ctx context.Context, proc, root, network, state string) (map[netip.AddrPort]bool, error) {
	return managedListenerSockets(ctx, proc, root, "realm", network, state)
}
func managedListenerSockets(ctx context.Context, proc, root, name, network, state string) (map[netip.AddrPort]bool, error) {
	owners, err := managedSocketOwners(ctx, proc, map[string]string{filepath.Join(root, name, name): name})
	if err != nil || len(owners) == 0 {
		return nil, err
	}
	listeners := make(map[netip.AddrPort]bool)
	for _, table := range []string{network, network + "6"} {
		f, err := os.Open(filepath.Join(proc, "net", table))
		if table == network+"6" && os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		for n := 0; scanner.Scan(); n++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if n > 1048576 {
				return nil, errors.New("UDP observation limit exceeded")
			}
			fields := strings.Fields(scanner.Text())
			if n == 0 || len(fields) < 10 || fields[3] != state || owners[fields[9]] != name {
				continue
			}
			addr, err := procEndpoint(fields[1])
			if err != nil {
				return nil, err
			}
			listeners[addr] = true
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
	}
	return listeners, nil
}

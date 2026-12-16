package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/network"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func probeForTest() *TCPProbes {
	p := NewTCPProbes(&config.TCPProbe{Targets: []string{"example.com:443"}, TimeoutMS: 1000}, nil)
	p.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
	}
	return p
}

func TestBudgetedTCPProbeKeepsPartialObservations(t *testing.T) {
	p := NewTCPProbes(&config.TCPProbe{Targets: []string{"one.example:443", "two.example:443"}, TimeoutMS: 1000}, nil).WithBudget(network.NewProbeBudget(1))
	p.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if host == "two.example" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
	}
	p.dial = func(context.Context, string, string) (net.Conn, error) {
		local, peer := net.Pipe()
		peer.Close()
		return local, nil
	}
	at := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	batch, err := p.Sample(ctx, at)
	if !errors.Is(err, context.DeadlineExceeded) || batch == nil || len(batch.Targets) != 1 || batch.Targets[0].Target != "one.example:443" || batch.Targets[0].Loss != 0 {
		t.Fatalf("incomplete round changed observations: %+v %v", batch, err)
	}
	var first string
	p.lookup = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if first == "" {
			first = host
		}
		return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
	}
	batch, err = p.Sample(t.Context(), at.Add(TCPProbeInterval))
	if err != nil || batch == nil || len(batch.Targets) != 2 || first != "two.example" {
		t.Fatalf("next round did not prioritize skipped targets: %+v %s %v", batch, first, err)
	}
}
func TestTCPProbeConnectionAndWindow(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		c, err := listener.Accept()
		if err == nil {
			c.Close()
		}
	}()
	p := probeForTest()
	at := time.Now()
	clock := at
	p.now = func() time.Time { return clock }
	p.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		clock = clock.Add(500 * time.Millisecond)
		return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
	}
	p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "1.1.1.1:443" {
			t.Errorf("not pinned: %s", address)
		}
		c, e := (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
		clock = clock.Add(12 * time.Millisecond)
		return c, e
	}
	batch, err := p.Sample(context.Background(), at)
	if err != nil || batch.Targets[0].Ping != 12 || batch.Targets[0].Loss != 0 || !batch.SampledAt.Equal(clock) {
		t.Fatalf("DNS timer/batch time: %+v %v", batch, err)
	}
	<-accepted
	p.dial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("refused") }
	clock = at.Add(20 * time.Second)
	batch, _ = p.Sample(context.Background(), clock)
	if batch.Targets[0].Loss != 50 || batch.Targets[0].Ping != 12 {
		t.Fatal(batch.Targets[0])
	}
	original := batch
	clock = at.Add(21 * time.Second)
	batch, _ = p.Sample(context.Background(), clock)
	if batch != original || len(p.histories["example.com:443"].observations) != 2 {
		t.Fatal("extra attempt before 20s")
	}
	p.lookup = func(context.Context, string) ([]net.IPAddr, error) { return nil, errors.New("dns") }
	clock = at.Add(141 * time.Second)
	batch, _ = p.Sample(context.Background(), clock)
	if batch.Targets[0].Loss != 100 || batch.Targets[0].Ping != -1 || len(p.histories["example.com:443"].observations) != 1 {
		t.Fatal("expiry/DNS failure", batch)
	}
	if p.Snapshot(clock.Add(120*time.Second)) != nil {
		t.Fatal("expired snapshot reported")
	}
}
func TestTCPProbeSnapshotAtFullSampleTime(t *testing.T) {
	p := probeForTest()
	at := time.Now()
	clock := at
	p.now = func() time.Time { return clock }
	p.dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("refused")
	}
	first, err := p.Sample(t.Context(), at)
	if err != nil || first == nil {
		t.Fatal(first, err)
	}
	// The full sample was scheduled before the next round completed, but
	// its worker only gets to read the snapshot just after publication.
	fullAt := at.Add(TCPProbeInterval)
	clock = fullAt.Add(time.Millisecond)
	next, err := p.Sample(t.Context(), fullAt)
	if err != nil || next == nil || !next.SampledAt.After(fullAt) {
		t.Fatal(next, err)
	}
	if p.Snapshot(fullAt) != first || p.Snapshot(clock) != next || p.Snapshot(at.Add(-time.Second)) != nil {
		t.Fatal("full sample must use the latest round completed at its sampling time")
	}
	p.Configure(&config.TCPProbe{Targets: []string{"second.example:443"}, TimeoutMS: 1000})
	if p.Snapshot(fullAt) != nil || p.Snapshot(clock) != nil {
		t.Fatal("retained a previous configuration's probe round")
	}
}

func TestTCPProbeMedianCapacityAndTargetChange(t *testing.T) {
	p := probeForTest()
	at := time.Now()
	clock := at
	p.now = func() time.Time { return clock }
	durations := []time.Duration{10, 20, 30, 40, 1000, 0}
	calls := 0
	p.dial = func(context.Context, string, string) (net.Conn, error) {
		ms := durations[calls%len(durations)]
		calls++
		if ms == 0 {
			return nil, errors.New("failed")
		}
		clock = clock.Add(ms * time.Millisecond)
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
	for i := 0; i < 6; i++ {
		clock = at.Add(time.Duration(i) * 20 * time.Second)
		batch, err := p.Sample(context.Background(), clock)
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && batch.Targets[0].Ping != 15 {
			t.Fatal("even median")
		}
	}
	batch := p.Snapshot(clock)
	if batch.Targets[0].Ping != 30 || batch.Targets[0].Loss != 16 || calls != 6 {
		t.Fatal("spike/integer loss", batch.Targets[0], calls)
	}
	// The fixed window never retains more than six samples.
	for i := 6; i < 200; i++ {
		clock = at.Add(time.Duration(i) * 20 * time.Second)
		p.Sample(context.Background(), clock)
	}
	if len(p.histories["example.com:443"].observations) != 6 {
		t.Fatal("unbounded window")
	}
	cfg := p.settings
	cfg.Targets = []string{"example.net:443", "example.com:443"}
	p.Configure(&cfg)
	if len(p.histories["example.com:443"].observations) != 6 || p.histories["example.net:443"] != nil || p.snapshot.Load() != nil {
		t.Fatal("target histories not isolated")
	}
	cfg.Targets = []string{"example.com:443", "example.net:443"}
	p.Configure(&cfg)
	if len(p.histories["example.com:443"].observations) != 6 {
		t.Fatal("reorder reset history")
	}
	p.Configure(nil)
	if b, e := p.Sample(context.Background(), clock); e != nil || b != nil {
		t.Fatal("disabled", b, e)
	}
}
func TestTCPProbeCancellationAndAddressBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		addr     net.IPAddr
		wantDial string
	}{
		{"loopback4", net.IPAddr{IP: net.ParseIP("127.0.0.1")}, "127.0.0.1:443"},
		{"private10", net.IPAddr{IP: net.ParseIP("10.0.0.1")}, "10.0.0.1:443"},
		{"linklocal4", net.IPAddr{IP: net.ParseIP("169.254.169.254")}, "169.254.169.254:443"},
		{"cgnat", net.IPAddr{IP: net.ParseIP("100.64.0.1")}, "100.64.0.1:443"},
		{"fakeip", net.IPAddr{IP: net.ParseIP("198.18.0.1")}, "198.18.0.1:443"},
		{"loopback6", net.IPAddr{IP: net.ParseIP("::1")}, "[::1]:443"},
		{"ula6", net.IPAddr{IP: net.ParseIP("fc00::1")}, "[fc00::1]:443"},
		{"nat64", net.IPAddr{IP: net.ParseIP("64:ff9b::a00:1")}, "[64:ff9b::a00:1]:443"},
		{"v4mapped", net.IPAddr{IP: net.ParseIP("::ffff:127.0.0.1")}, "127.0.0.1:443"},
		{"linklocal6zone", net.IPAddr{IP: net.ParseIP("fe80::1"), Zone: "eth0"}, "[fe80::1%eth0]:443"},
	} {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			p := probeForTest()
			clock := time.Now()
			p.now = func() time.Time { return clock }
			p.lookup = func(context.Context, string) ([]net.IPAddr, error) {
				return []net.IPAddr{tc.addr}, nil
			}
			var dialed string
			p.dial = func(_ context.Context, _, address string) (net.Conn, error) {
				dialed = address
				clock = clock.Add(12 * time.Millisecond)
				a, b := net.Pipe()
				b.Close()
				return a, nil
			}
			batch, err := p.Sample(context.Background(), clock)
			if err != nil || dialed != tc.wantDial || batch == nil || batch.Targets[0].Loss != 0 || batch.Targets[0].Ping != 12 {
				t.Fatalf("got dialed=%q batch=%+v err=%v", dialed, batch, err)
			}
		})
	}
	t.Run("skip_unspecified_then_dial_loopback", func(t *testing.T) {
		p := probeForTest()
		clock := time.Now()
		p.now = func() time.Time { return clock }
		p.lookup = func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("0.0.0.0")},
				{IP: net.ParseIP("224.0.0.1")},
				{IP: net.ParseIP("127.0.0.1")},
			}, nil
		}
		var dialed string
		p.dial = func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = address
			clock = clock.Add(5 * time.Millisecond)
			a, b := net.Pipe()
			b.Close()
			return a, nil
		}
		batch, err := p.Sample(context.Background(), clock)
		if err != nil || dialed != "127.0.0.1:443" || batch == nil || batch.Targets[0].Loss != 0 || batch.Targets[0].Ping != 5 {
			t.Fatalf("got dialed=%q batch=%+v err=%v", dialed, batch, err)
		}
	})
	for _, address := range []string{"0.0.0.0", "::", "::ffff:0.0.0.0", "224.0.0.1", "ff02::1", "::ffff:224.0.0.1"} {
		t.Run("reject/"+address, func(t *testing.T) {
			p := probeForTest()
			p.lookup = func(context.Context, string) ([]net.IPAddr, error) {
				return []net.IPAddr{{IP: net.ParseIP(address)}}, nil
			}
			p.dial = func(context.Context, string, string) (net.Conn, error) {
				t.Fatal("dialed unspecified or multicast address")
				return nil, nil
			}
			batch, err := p.Sample(context.Background(), time.Now())
			if err != nil || batch.Targets[0].Loss != 100 || batch.Targets[0].Ping != -1 {
				t.Fatal(batch, err)
			}
		})
	}
	p := probeForTest()
	p.settings.TimeoutMS = 100
	p.dial = func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
	b, err := p.Sample(context.Background(), time.Now())
	if err != nil || b.Targets[0].Loss != 100 || b.Targets[0].Ping != -1 {
		t.Fatal("timeout", b, err)
	}
}
func TestTCPProbeCanceledTickRetriesAllTargets(t *testing.T) {
	p := probeForTest()
	p.settings.Targets = []string{"example.com:443", "example.net:443"}
	at := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	p.dial = func(context.Context, string, string) (net.Conn, error) {
		if calls.Add(1) == 2 {
			cancel()
		}
		return nil, errors.New("refused")
	}
	if _, err := p.Sample(ctx, at); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(p.histories) != 0 || !p.next.IsZero() || p.snapshot.Load() != nil {
		t.Fatal("partial tick committed")
	}
	batch, err := p.Sample(context.Background(), at.Add(time.Second))
	if err != nil || calls.Load() != 4 || len(batch.Targets) != 2 {
		t.Fatal(batch, err, calls.Load())
	}
	for _, row := range batch.Targets {
		if row.Loss != 100 || row.Ping != -1 {
			t.Fatal(row)
		}
	}
}

func TestTCPProbeDiagnostics(t *testing.T) {
	for _, scenario := range []string{"success", "dns", "blocked", "connect", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			var output bytes.Buffer
			level := new(slog.LevelVar)
			p := probeForTest()
			p.logger = slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: level}))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p.dial = func(context.Context, string, string) (net.Conn, error) {
				if scenario == "connect" {
					return nil, errors.New("connection refused")
				}
				a, b := net.Pipe()
				b.Close()
				return a, nil
			}
			if scenario == "dns" || scenario == "cancel" {
				p.lookup = func(context.Context, string) ([]net.IPAddr, error) {
					if scenario == "cancel" {
						cancel()
						return nil, context.Canceled
					}
					return nil, errors.New("DNS timeout")
				}
			}
			if scenario == "blocked" {
				p.lookup = func(context.Context, string) ([]net.IPAddr, error) {
					return []net.IPAddr{{IP: net.ParseIP("0.0.0.0")}}, nil
				}
			}
			p.measure(ctx, "example.com:443", 1000, nil)
			if output.Len() != 0 {
				t.Fatal("probe logged at info level")
			}
			level.Set(slog.LevelDebug)
			p.measure(ctx, "example.com:443", 1000, nil)
			var record map[string]any
			if err := json.Unmarshal(output.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			stage, outcome := "connect", "failed"
			switch scenario {
			case "success":
				outcome = "succeeded"
			case "dns":
				stage = "dns"
			case "blocked":
				stage = "address_validation"
			case "cancel":
				stage = "dns"
				outcome = "canceled"
			}
			if record["stage"] != stage || record["outcome"] != outcome || record["target"] != "example.com:443" {
				t.Fatal(record)
			}
			if scenario != "success" && record["error"] == nil {
				t.Fatal("missing original error", record)
			}
			for _, key := range []string{"dns_ms", "connect_ms", "total_ms", "timeout_ms", "resolved_ips", "selected_ip"} {
				if _, ok := record[key]; !ok {
					t.Fatal("missing", key, record)
				}
			}
			if stage == "connect" && record["selected_ip"] != "1.1.1.1" {
				t.Fatal(record)
			}
		})
	}
}

func probeTargets(count int) []string {
	targets := make([]string, count)
	for i := range targets {
		targets[i] = fmt.Sprintf("probe%d.example.org:443", i)
	}
	return targets
}

func TestTCPProbeExpandedRoundPreservesOrder(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		cfg                      config.Local
		concurrency, lowResource uint64
		count, want              int
	}{
		{"ordinary defaults", config.Local{}, 0, 0, 30, 8},
		{"ordinary override", config.Local{}, 13, 4, 30, 13},
		{"probe only defaults", config.Local{ProbeOnly: true}, 13, 0, 30, 2},
		{"engine defaults", config.Local{Engine: "realm"}, 13, 0, 30, 2},
		{"engine override", config.Local{Engine: "realm"}, 13, 7, 30, 7},
		{"probe only serial", config.Local{ProbeOnly: true}, 13, 1, 30, 1},
		{"probe only maximum", config.Local{ProbeOnly: true}, 13, 30, 30, 30},
		{"fewer targets", config.Local{}, 30, 4, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				targets := probeTargets(tc.count)
				settings := tc.cfg.ProbeSettings(&v1.TelemetryTCPProbeSettings{Targets: targets, Concurrency: tc.concurrency, LowResourceConcurrency: tc.lowResource})
				p := probeForTest()
				p.Configure(&settings)
				if tc.cfg.LowResource() {
					p.WithBudget(network.NewProbeBudget(2))
				}
				var active, peak, calls atomic.Int32
				p.dial = func(context.Context, string, string) (net.Conn, error) {
					n := active.Add(1)
					defer active.Add(-1)
					for m := peak.Load(); n > m && !peak.CompareAndSwap(m, n); m = peak.Load() {
					}
					calls.Add(1)
					time.Sleep(time.Millisecond)
					return nil, errors.New("test connection refused")
				}
				batch, err := p.Sample(t.Context(), time.Now())
				if err != nil || batch == nil || len(batch.Targets) != tc.count || int(calls.Load()) != tc.count || int(peak.Load()) != tc.want {
					t.Fatalf("batch=%+v err=%v calls=%d peak=%d want=%d", batch, err, calls.Load(), peak.Load(), tc.want)
				}
				for i, result := range batch.Targets {
					if result.Target != targets[i] || result.Ping != -1 || result.Loss != 100 {
						t.Fatal(i, result)
					}
				}
			})
		})
	}
}

func TestTCPProbeWorkersTakeNextAvailableTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		targets := probeTargets(7)
		p := NewTCPProbes(&config.TCPProbe{Targets: targets, TimeoutMS: 1000, Concurrency: 2}, nil)
		release := make(chan struct{})
		var calls atomic.Int32
		p.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			calls.Add(1)
			if host == "probe0.example.org" {
				<-release
			}
			return nil, errors.New("test lookup failure")
		}
		go func() {
			batch, err := p.Sample(t.Context(), time.Now())
			if err != nil || batch == nil || len(batch.Targets) != len(targets) {
				t.Errorf("incomplete round: %+v %v", batch, err)
			}
		}()
		synctest.Wait()
		beforeRelease := calls.Load()
		close(release)
		synctest.Wait()
		if int(beforeRelease) != len(targets) {
			t.Fatalf("blocked first target held up other probes: %d of %d started", beforeRelease, len(targets))
		}
	})
}

func TestTCPProbeSerialDeadlinesRotateAllSlowTargets(t *testing.T) {
	for _, profile := range []string{"ordinary", "low resource"} {
		t.Run(profile, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				targets := probeTargets(30)
				p := NewTCPProbes(&config.TCPProbe{Targets: targets, TimeoutMS: 1000, Concurrency: 1}, nil)
				if profile == "low resource" {
					p.WithBudget(network.NewProbeBudget(2))
				}
				p.lookup = func(ctx context.Context, _ string) ([]net.IPAddr, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				seen := map[string]int{}
				for range 3 {
					at := time.Now()
					ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
					batch, err := p.Sample(ctx, at)
					cancel()
					if !errors.Is(err, context.DeadlineExceeded) || batch == nil || len(batch.Targets) < 11 || len(batch.Targets) > 12 {
						t.Fatalf("deadline discarded completed probes or counted unfinished ones: %+v %v", batch, err)
					}
					for _, entry := range batch.Targets {
						seen[entry.Target]++
						if entry.Loss != 100 || entry.Ping != -1 || len(p.histories[entry.Target].observations) != seen[entry.Target] {
							t.Fatalf("invalid timeout history: %+v", entry)
						}
					}
					time.Sleep(time.Until(at.Add(TCPProbeInterval)))
				}
				if len(seen) != len(targets) {
					t.Fatalf("slow targets starved over three rounds: %+v", seen)
				}
			})
		})
	}
}

func TestTCPProbeExtraSlotsAreNotSharedWithOtherDiagnostics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := network.NewProbeBudget(2)
		if !budget.TryAcquire() || !budget.TryAcquire() {
			t.Fatal("shared slots unavailable")
		}
		p := probeForTest().WithBudget(budget)
		p.Configure(&config.TCPProbe{Targets: probeTargets(10), TimeoutMS: 1000, Concurrency: 5})
		var started atomic.Int32
		p.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			started.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			batch, err := p.Sample(ctx, time.Now())
			if batch != nil || !errors.Is(err, context.Canceled) {
				t.Errorf("canceled round leaked observations: %+v %v", batch, err)
			}
		}()
		for want := int32(3); want <= 5; want++ {
			synctest.Wait()
			if started.Load() != want || budget.TryAcquire() {
				t.Fatalf("shared budget violated: got %d active, want %d", started.Load(), want)
			}
			if want < 5 {
				budget.Release()
			}
		}
		cancel()
		synctest.Wait()
		if !budget.TryAcquire() || !budget.TryAcquire() || budget.TryAcquire() || started.Load() != 5 {
			t.Fatal("cancellation leaked slots or started queued probes")
		}
		budget.Release()
		budget.Release()
	})
}

func TestTCPProbeHistoryUsesEquivalentTargets(t *testing.T) {
	p := probeForTest()
	at := time.Now()
	p.dial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("refused") }
	if _, err := p.Sample(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	original := p.histories["example.com:443"]
	next := config.TCPProbe{Targets: []string{"Example.COM.:0443", "example.com:80", "icmp:example.com"}, TimeoutMS: 1000}
	p.Configure(&next)
	if original == nil || len(p.histories) != 1 || p.histories[next.Targets[0]] != original || p.Snapshot(at) != nil {
		t.Fatal("history crossed a port or method boundary, or was lost on equivalent spelling")
	}
	next.Concurrency = 12
	p.Configure(&next)
	if p.histories[next.Targets[0]] != original {
		t.Fatal("concurrency update reset history")
	}
}

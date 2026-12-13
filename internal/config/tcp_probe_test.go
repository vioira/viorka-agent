package config

import (
	"fmt"
	"slices"
	"testing"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestProbeSettingsLocalFallbackAndGlobalProfile(t *testing.T) {
	local := &TCPProbe{Targets: []string{"local.example:443"}, TimeoutMS: 400}
	inherited := &v1.TelemetryTCPProbeSettings{
		Targets: []string{"global.example:443"}, UseGlobal: true, Concurrency: 11, LowResourceConcurrency: 5,
	}
	for _, tc := range []struct {
		cfg               Local
		fallback, managed uint64
		targets           []string
	}{
		{Local{TCPProbe: local}, 8, 11, inherited.Targets},
		{Local{ProbeOnly: true, TCPProbe: local}, 2, 5, inherited.Targets},
		{Local{Engine: "realm", TCPProbe: local}, 2, 5, local.Targets},
	} {
		old := tc.cfg.ProbeSettings(nil)
		if old.Concurrency != tc.fallback || old.TimeoutMS != local.TimeoutMS || !slices.Equal(old.Targets, local.Targets) {
			t.Fatalf("unexpected local settings: %+v", old)
		}
		global := tc.cfg.ProbeSettings(inherited)
		if global.Concurrency != tc.managed || global.TimeoutMS != local.TimeoutMS || !slices.Equal(global.Targets, tc.targets) {
			t.Fatalf("unexpected inherited settings: %+v", global)
		}
	}
}

func TestTCPProbeValidation(t *testing.T) {
	valid := TCPProbe{Targets: []string{"example.com:443", "1.1.1.1:443", "[2606:4700:4700::1111]:443", "localhost:80", "127.0.0.1:80", "10.0.0.1:80", "169.254.169.254:80", "100.64.0.1:80", "[::1]:80"}, TimeoutMS: 1000}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	valid.Targets = nil
	for i := range 30 {
		valid.Targets = append(valid.Targets, fmt.Sprintf("probe%d.example.com:443", i))
	}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"https://example.com:443", "0.0.0.0:80", "[::]:80", "224.0.0.1:80", "[ff02::1]:80", "example.com:0", "example.com:65536", "bad..example:80", "example.com:443/path"} {
		cfg := valid
		cfg.Targets = []string{target}
		if cfg.Validate() == nil {
			t.Errorf("accepted %s", target)
		}
	}
	for _, change := range []func(*TCPProbe){
		func(p *TCPProbe) { p.Targets = append(p.Targets, "example.net:443") },
		func(p *TCPProbe) { p.Targets = []string{"example.com:443", "EXAMPLE.COM.:443"} },
		func(p *TCPProbe) { p.TimeoutMS = 1001 },
	} {
		cfg := valid
		change(&cfg)
		if cfg.Validate() == nil {
			t.Error("accepted invalid bounds")
		}
	}
}

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"golang.org/x/sys/unix"
)

func TestServiceMeterStatus(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("netlink: %w", unix.EPERM), v1.ServiceMeterDenied},
		{unix.EACCES, v1.ServiceMeterDenied},
		{unix.EOPNOTSUPP, v1.ServiceMeterUnsupported},
		{unix.EPROTONOSUPPORT, v1.ServiceMeterUnsupported},
		{errors.New("unexpected counter rule"), v1.ServiceMeterTableError},
		{context.DeadlineExceeded, v1.ServiceMeterWaiting},
		{nil, v1.ServiceMeterWaiting},
	} {
		if got := serviceMeterStatus(tc.err, nil); got != tc.want {
			t.Fatalf("status for %v: %s", tc.err, got)
		}
	}
	zero := uint64(0)
	l := serviceListener{sample: &v1.TelemetryEngineServiceActivity{Bytes: &zero}}
	if serviceMeterStatus(nil, []serviceListener{l}) != v1.ServiceMeterWaiting {
		t.Fatal("accepted missing epoch")
	}
	l.sample.CounterEpoch = "0123456789abcdef0123456789abcdef"
	if serviceMeterStatus(nil, []serviceListener{l}) != v1.ServiceMeterReady {
		t.Fatal("real zero observation rejected")
	}
	l.sample.Bytes = nil
	if serviceMeterStatus(nil, []serviceListener{l}) != v1.ServiceMeterWaiting {
		t.Fatal("missing count became zero")
	}
}

func TestServiceMeterReadRequiresAppliedIdentity(t *testing.T) {
	m := NewManaged()
	m.root = t.TempDir()
	if err := os.Mkdir(filepath.Join(m.root, "sing-box"), 0700); err != nil {
		t.Fatal(err)
	}
	c := renderCommand(t, "sing-box")
	if err := m.save(t.Context(), "sing-box", managedState{EngineID: "engine-a", Installed: true, Command: c}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []*v1.TelemetryServiceMeterTarget{
		{EngineID: "engine-b", ServiceID: c.Services[0].ID, Revision: c.Revision},
		{EngineID: "engine-a", ServiceID: "another", Revision: c.Revision},
		{EngineID: "engine-a", ServiceID: c.Services[0].ID, Revision: c.Revision + 1},
	} {
		r := m.ReadServiceMeters(t.Context(), v1.TelemetryServiceMeterRequest{Targets: []*v1.TelemetryServiceMeterTarget{target}})
		if r.Status != v1.ServiceMeterMismatch || len(r.Samples) != 0 || m.ServiceMeterStatus() != v1.ServiceMeterWaiting {
			t.Fatalf("untrusted target: %+v", r)
		}
	}
	c.SingboxMetering = true
	c.Services[0].SharedUsers = true
	c.Services[0].Uuid = ""
	if err := m.save(t.Context(), "sing-box", managedState{EngineID: "engine-a", Installed: true, Command: c}); err != nil {
		t.Fatal(err)
	}
	r := m.ReadServiceMeters(t.Context(), v1.TelemetryServiceMeterRequest{Targets: []*v1.TelemetryServiceMeterTarget{
		{EngineID: "engine-a", ServiceID: c.Services[0].ID, Revision: c.Revision},
	}})
	if r.Status != v1.ServiceMeterMismatch || len(r.Samples) != 0 {
		t.Fatalf("shared listener used as a dedicated counter: %+v", r)
	}
}

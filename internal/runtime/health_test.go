package runtime

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestHealthRetriesOnlyUnreadyListenersAndVerifiesRecovery(t *testing.T) {
	listen := func(addr string) *net.TCPListener {
		t.Helper()
		tcp, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		listener, err := net.ListenTCP("tcp", tcp)
		if err != nil {
			t.Fatal(err)
		}
		return listener
	}
	service := func(l *net.TCPListener) *v1.EngineService {
		return &v1.EngineService{Enabled: true, ListenHost: "127.0.0.1", ListenPort: uint64(l.Addr().(*net.TCPAddr).Port)}
	}
	stable := listen("127.0.0.1:0")
	defer stable.Close()
	later := listen("127.0.0.1:0")
	laterAddr := later.Addr().String()
	command := v1.EngineCommand{Name: "realm", Services: []*v1.EngineService{service(stable), service(later)}}
	later.Close()
	m := NewManaged()
	m.container = false // This fixture mocks a native init manager.
	round := 0
	m.run = func(context.Context, string, ...string) error {
		round++
		if round == 1 {
			return errors.New("starting")
		}
		if round == 4 {
			later = listen(laterAddr)
			t.Cleanup(func() { later.Close() })
		}
		return nil
	}
	if err := m.healthy(t.Context(), command); err != nil || round != 4 {
		t.Fatal(err, round)
	}
	count := func(l *net.TCPListener) int {
		t.Helper()
		if err := l.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		n := 0
		for {
			conn, err := l.Accept()
			if err != nil {
				var failure net.Error
				if !errors.As(err, &failure) || !failure.Timeout() {
					t.Fatal(err)
				}
				return n
			}
			conn.Close()
			n++
		}
	}
	if good, recovered := count(stable), count(later); good != 2 || recovered != 1 {
		t.Fatal("stable/recovered connection counts", good, recovered)
	}
}

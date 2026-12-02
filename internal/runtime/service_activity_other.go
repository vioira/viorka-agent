//go:build !linux

package runtime

import (
	"context"
	"errors"
	"net/netip"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func (*Managed) ServiceActivity(context.Context) []*v1.TelemetryEngineServiceActivity { return nil }

func realmUDPSockets(context.Context, string, string) (map[netip.AddrPort]bool, error) {
	return nil, errors.New("managed Realm requires Linux")
}

func realmListenerSockets(context.Context, string, string, string, string) (map[netip.AddrPort]bool, error) {
	return nil, errors.New("managed Realm requires Linux")
}

//go:build !linux

package runtime

import (
	"context"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func (*Managed) ServiceActivity(context.Context) []*v1.TelemetryEngineServiceActivity { return nil }

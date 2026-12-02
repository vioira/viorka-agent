//go:build !linux

package runtime

import (
	"context"
	"errors"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func SupportsRelayAdmission() bool { return false }
func setRelayAdmission(context.Context, v1.EngineCommand, bool) error {
	return errors.New("relay admission requires Linux")
}

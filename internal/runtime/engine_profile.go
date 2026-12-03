package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

var errEngineProfileBudget = errors.New("configuration exceeds the single-engine node resource budget")

const lowResourceSharedUsers = 128

func (m *Managed) checkSingleRunningEngine(ctx context.Context, selected string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	for _, name := range []string{"realm", "sing-box", "xray"} {
		if name == selected {
			continue
		}
		state, err := m.state(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "engine_io_failed", err
		}
		if state.Installed {
			status, code := m.recoveryStatus(ctx, name)
			if code != "" {
				return code, fmt.Errorf("cannot confirm whether the managed %s engine is stopped", name)
			}
			if status == "running" {
				return "engine_invalid_config", fmt.Errorf("the managed %s engine is still running", name)
			}
		}
	}
	return "", nil
}

func engineProfileFits(c v1.EngineCommand) bool {
	active := 0
	for _, service := range c.Services {
		if service.Enabled {
			active++
		}
	}
	return active <= 8 && len(c.Outbounds) <= 4 && (c.Routing == nil || len(c.Routing.Rules) <= 16)
}

func singboxProfileFits(c v1.EngineCommand, grants []singboxGrant) bool {
	routes := 1 // The final policy may add a marked route for each active user.
	if c.Routing != nil {
		routes += len(c.Routing.Rules)
	}
	// These conservative bounds include routes that may be folded during
	// rendering. Check before allocating the per-user route and outbound maps.
	return engineProfileFits(c) && len(grants) <= lowResourceSharedUsers && len(grants)*routes <= 512 && len(grants)*(len(c.Outbounds)+1) <= 256
}

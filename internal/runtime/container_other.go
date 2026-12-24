//go:build !linux

package runtime

import (
	"context"
	"errors"
)

func supportsPIDFD() bool { return false }

func containerControl(context.Context, string, string, string) error {
	return errors.New("container services require Linux")
}

func ClaimContainerAgent(bool) error {
	return errors.New("container services require Linux")
}

func ContainerSupervisorMatches() bool { return false }

func NotifyContainerSupervisor() error { return errors.ErrUnsupported }

func LaunchContainerService(context.Context, string) error {
	return errors.New("container services require Linux")
}

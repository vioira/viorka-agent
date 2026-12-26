//go:build !linux

package runtime

import (
	"context"
	"errors"
)

func SupportsHopping() bool                                            { return false }
func checkHoppingSockets(context.Context, string, []hopListener) error { return errors.ErrUnsupported }
func syncHopping(context.Context, string, []hopListener, bool) error   { return errors.ErrUnsupported }

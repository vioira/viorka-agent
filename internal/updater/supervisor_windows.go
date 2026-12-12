package updater

import (
	"context"
	"errors"
)

const directService = false

func serviceMatches(context.Context) bool { return false }
func Supervise(context.Context) error     { return errors.ErrUnsupported }
func EnterUpdate() error                  { return errors.ErrUnsupported }

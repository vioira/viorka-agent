package updater

import (
	"context"
	"errors"
)

const directService = false

func updateSpace(string) (int64, error) { return 0, errors.ErrUnsupported }

func serviceMatches(context.Context) bool { return false }
func Supervise(context.Context) error     { return errors.ErrUnsupported }
func EnterUpdate() error                  { return errors.ErrUnsupported }

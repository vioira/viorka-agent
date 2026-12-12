package runtime

import (
	"context"
	"errors"
	"os"
)

// No managed runtime or Linux /proc image can be owned on a Windows probe.
func recoveryOwned(os.FileInfo) bool                             { return false }
func gcompatSingboxArgs(string, string, string, bool) []byte     { return nil }
func lockSingboxStartup(context.Context, string) (func(), error) { return nil, errors.ErrUnsupported }

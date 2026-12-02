//go:build !linux

package runtime

import "errors"

func xrayGeneration(string) ([16]byte, error) {
	return [16]byte{}, errors.New("unsupported engine platform")
}

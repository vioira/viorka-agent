//go:build !windows

package collector

import "syscall"

var probeResourceErrors = [...]error{
	syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM,
}

package collector

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

func statTelemetryFilesystem(path string) (filesystemCapacity, error) {
	// O_PATH allows capacity queries without read access to the directory.
	fd, err := syscall.Open(path, unix.O_PATH|syscall.O_DIRECTORY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err == syscall.ENOTDIR {
		return filesystemCapacity{}, errNotFilesystemDirectory
	}
	if err != nil {
		return filesystemCapacity{}, err
	}
	defer syscall.Close(fd)
	var stat syscall.Statfs_t
	if err = syscall.Fstatfs(fd, &stat); err != nil {
		return filesystemCapacity{}, err
	}
	if stat.Bsize <= 0 {
		return filesystemCapacity{}, fmt.Errorf("invalid filesystem block size")
	}
	var info syscall.Stat_t
	if err := syscall.Fstat(fd, &info); err != nil {
		return filesystemCapacity{}, err
	}
	dev := uint64(info.Dev)
	device := fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev))
	identity := fmt.Sprintf("%d:%v", stat.Type, stat.Fsid)
	if stat.Fsid == (syscall.Fsid{}) {
		// An unset fsid is not evidence that two volumes are the same.
		identity = "dev:" + device
	}
	value, err := capacityFromBlocks(identity, stat.Blocks, stat.Bfree, stat.Bavail, uint64(stat.Bsize))
	if err != nil {
		return filesystemCapacity{}, err
	}
	value.device = device
	return value, nil
}

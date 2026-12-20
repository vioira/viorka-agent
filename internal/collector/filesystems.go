package collector

import (
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode/utf8"
)

var errNotFilesystemDirectory = errors.New("mount is not a directory")

type filesystemMount struct{ point, kind, device, source string }

// Only local disk filesystems are probed. In particular, never stat NFS, CIFS,
// FUSE or autofs mounts, which can wait on an unavailable remote server.
func localFilesystem(kind, point string) bool {
	switch kind {
	case "ext2", "ext3", "ext4", "xfs", "btrfs", "f2fs", "jfs", "reiserfs", "nilfs2", "bcachefs", "vfat", "exfat", "ntfs3":
		return true
	case "overlay", "overlayfs", "simfs":
		return point == "/" // Container root, never count nested overlay views.
	case "zfs":
		// Include quota-limited container roots. Other datasets can share pool
		// capacity, so summing every ZFS mount would overstate available space.
		return point == "/"
	}
	return false
}

func mountPath(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+3 >= len(s) {
			return "", fmt.Errorf("invalid mount escape")
		}
		switch s[i : i+4] {
		case `\040`:
			b.WriteByte(' ')
		case `\134`:
			b.WriteByte('\\')
		default:
			return "", fmt.Errorf("unsupported mount path escape")
		}
		i += 3
	}
	p := b.String()
	if len(p) == 0 || len(p) > 512 || p[0] != '/' || path.Clean(p) != p || !utf8.ValidString(p) || strings.ContainsAny(p, "\x00\n\r\t") {
		return "", fmt.Errorf("invalid mount path")
	}
	return p, nil
}

// /proc/mounts is a namespace-local fallback for restricted procfs setups.
// It lacks major:minor identifiers, so use the source for bind aliases.
func parseFilesystemMounts(data string, mountInfo bool) ([]filesystemMount, error) {
	if len(data) > 262144 {
		return nil, fmt.Errorf("mount table too large")
	}
	mounts := []filesystemMount{}
	lines := strings.Split(strings.TrimSpace(data), "\n")
	if len(lines) > 4096 {
		return nil, fmt.Errorf("too many mounts")
	}
	for _, line := range lines {
		f := strings.Fields(line)
		var m filesystemMount
		if mountInfo {
			sep := 6
			for sep < len(f) && f[sep] != "-" {
				sep++
			}
			if len(f) < sep+4 {
				return nil, fmt.Errorf("invalid mountinfo")
			}
			m = filesystemMount{f[4], f[sep+1], f[2], f[sep+2]}
		} else {
			if len(f) != 6 {
				return nil, fmt.Errorf("invalid mounts")
			}
			m = filesystemMount{f[1], f[2], f[0], f[0]}
		}
		// Filter types before decoding paths or probing anything.
		if !localFilesystem(m.kind, m.point) {
			continue
		}
		point, err := mountPath(m.point)
		if err != nil {
			return nil, err
		}
		m.point = point
		mounts = append(mounts, m)
		if len(mounts) > 128 {
			return nil, fmt.Errorf("too many local mount candidates")
		}
	}
	// Root first, then the shortest mount path: stable choice for bind aliases.
	sort.Slice(mounts, func(i, j int) bool {
		if len(mounts[i].point) != len(mounts[j].point) {
			return len(mounts[i].point) < len(mounts[j].point)
		}
		return mounts[i].point < mounts[j].point
	})
	return mounts, nil
}

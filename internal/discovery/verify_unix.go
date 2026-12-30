//go:build unix

package discovery

import (
	"os"
	"path/filepath"
	"syscall"
)

func trustedSnellBinary(path string) bool {
	return isTrustedBinary(path, 0, "")
}

// isTrustedBinary verifies that path is an absolute, non-symlink, executable
// regular file owned by requiredUID without group or world write bits, and that
// every ancestor directory up to stopAt (or the filesystem root when empty) is
// a non-symlink directory owned by requiredUID without group or world write bits.
func isTrustedBinary(path string, requiredUID uint32, stopAt string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	clean := filepath.Clean(path)
	info, err := os.Lstat(clean)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if info.Mode()&0o111 == 0 || info.Mode().Perm()&0o022 != 0 {
		return false
	}
	if !ownedByUID(info, requiredUID) {
		return false
	}
	stop := ""
	if stopAt != "" {
		stop = filepath.Clean(stopAt)
	}
	dir := filepath.Dir(clean)
	for {
		dirInfo, err := os.Lstat(dir)
		if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
			return false
		}
		if dirInfo.Mode().Perm()&0o022 != 0 || !ownedByUID(dirInfo, requiredUID) {
			return false
		}
		if stop != "" && dir == stop {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return stop == ""
		}
		dir = parent
	}
}

func ownedByUID(info os.FileInfo, uid uint32) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uid
}

//go:build darwin

package profile

import "golang.org/x/sys/unix"

func tryCloneFile(src, dst string) bool {
	// unix.Clonefile fails if src lacks read permission or if cross-device.
	return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) == nil
}

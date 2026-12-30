package tlsprobe

import "golang.org/x/sys/unix"

// isOverlay reports whether a file is on an overlay mount, whose device number belongs
// to the mount and not to the file beneath it.
func isOverlay(path string) bool {
	var st unix.Statfs_t
	return unix.Statfs(path, &st) == nil && st.Type == unix.OVERLAYFS_SUPER_MAGIC
}

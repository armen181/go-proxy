//go:build !windows

package admin

import "syscall"

// diskSpace is the free and the total space of the disk with path (0, 0 when
// it cannot be read).
func diskSpace(path string) (free, total int64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	return int64(st.Bavail) * int64(st.Bsize), int64(st.Blocks) * int64(st.Bsize)
}

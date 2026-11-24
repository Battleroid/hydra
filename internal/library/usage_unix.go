//go:build unix

package library

import "syscall"

// Usage reports the used and free bytes of the filesystem holding the root
// (free is what an unprivileged writer can still use).
func (f *FS) Usage() (used, free int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(f.root, &st); err != nil {
		return 0, 0, err
	}
	bs := int64(st.Bsize)
	used = (int64(st.Blocks) - int64(st.Bfree)) * bs
	free = int64(st.Bavail) * bs
	return used, free, nil
}

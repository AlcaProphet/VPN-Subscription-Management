package backup

import "syscall"

func volumeBlockSize(stat syscall.Statfs_t) uint64 {
	return uint64(stat.Bsize)
}

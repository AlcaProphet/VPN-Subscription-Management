//go:build !darwin && !linux

package restore

import "os"

func volumeInode(_, _ os.FileInfo) (uint64, error) {
	return 0, ErrSwitchUnresolved
}

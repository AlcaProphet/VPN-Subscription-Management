//go:build darwin || linux

package restore

import (
	"os"
	"syscall"
)

// 设备号在重挂载后可改变。同一次检查内比较设备号，持久记录保留同卷 inode。
func volumeInode(info, root os.FileInfo) (uint64, error) {
	entry, ok := info.Sys().(*syscall.Stat_t)
	volume, volumeOK := root.Sys().(*syscall.Stat_t)
	if !ok || !volumeOK || entry.Dev != volume.Dev || entry.Ino == 0 || !info.IsDir() && entry.Nlink != 1 {
		return 0, ErrSwitchUnresolved
	}
	return entry.Ino, nil
}

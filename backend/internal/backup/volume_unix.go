//go:build linux || darwin

package backup

import (
	"errors"
	"math"
	"os"
	"syscall"
)

const regularReadFlags = os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK

func ownedByProcess(info os.FileInfo) bool {
	return info.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

func singleLink(info os.FileInfo) bool {
	return info.Sys().(*syscall.Stat_t).Nlink == 1
}

func availableSpace(root *os.Root) (_ volumeSpace, retErr error) {
	dir, err := root.Open(".")
	if err != nil {
		return volumeSpace{}, err
	}
	defer func() { retErr = errors.Join(retErr, dir.Close()) }()
	info, err := dir.Stat()
	if err != nil {
		return volumeSpace{}, err
	}
	var stat syscall.Statfs_t
	if err := syscall.Fstatfs(int(dir.Fd()), &stat); err != nil {
		return volumeSpace{}, err
	}
	blockSize := volumeBlockSize(stat)
	if blockSize == 0 || stat.Bavail > math.MaxUint64/blockSize {
		return volumeSpace{}, errors.New("文件系统容量统计无效")
	}
	return volumeSpace{device: uint64(info.Sys().(*syscall.Stat_t).Dev), available: stat.Bavail * blockSize}, nil
}

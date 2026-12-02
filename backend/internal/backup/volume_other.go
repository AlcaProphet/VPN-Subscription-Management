//go:build !linux && !darwin

package backup

import (
	"errors"
	"os"
)

const regularReadFlags = os.O_RDONLY

// 保留既有服务的编译入口，整站备份要求可核对目录属主、链接数和卷容量。
func ownedByProcess(os.FileInfo) bool { return false }
func singleLink(os.FileInfo) bool     { return false }

func availableSpace(*os.Root) (volumeSpace, error) {
	return volumeSpace{}, errors.New("当前平台不支持整站备份卷容量检查")
}

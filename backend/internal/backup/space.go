package backup

import (
	"errors"
	"fmt"
	"math"
	"os"
	"time"
)

const (
	businessReserve  = 256 << 20
	archiveReserve   = 128 << 20
	maxUploadBytes   = 1 << 30
	maxDatabaseBytes = 1 << 30
	maxExpandedBytes = 2 << 30
	drainTimeout     = 30 * time.Second
	snapshotTimeout  = 60 * time.Second
)

type volumeSpace struct {
	device    uint64
	available uint64
}

// spaceNeed 只计当前阶段尚未写入且可能同时存在的字节。已有业务、旧备份、
// 已落盘的暂存文件和以同卷改名保留的数据都已反映在文件系统余额中。
type spaceNeed struct {
	database, sqliteTemp, files    uint64
	upload, expanded, switchRecord uint64
	artifact, publishRecord        uint64
}

// spaceError 使用稳定的卷标识，便于控制面安全报告容量不足。
type spaceError struct {
	volume              string
	required, available uint64
}

var ErrInsufficientSpace = errors.New("备份或恢复空间不足")

func (e *spaceError) Unwrap() error { return ErrInsufficientSpace }

func (e *spaceError) Error() string {
	return fmt.Sprintf("%s卷可用空间不足（需要 %d 字节，可用 %d 字节）", e.volume, e.required, e.available)
}

func checkSpace(business, archive *os.Root, need spaceNeed) error {
	businessSpace, err := availableSpace(business)
	if err != nil {
		return fmt.Errorf("查询业务卷容量失败: %w", err)
	}
	var archiveSpace *volumeSpace
	if archive != nil {
		free, err := availableSpace(archive)
		if err != nil {
			return fmt.Errorf("查询归档卷容量失败: %w", err)
		}
		archiveSpace = &free
	}
	return checkVolumeSpace(businessSpace, archiveSpace, need)
}

func checkVolumeSpace(business volumeSpace, archive *volumeSpace, need spaceNeed) error {
	businessBytes, err := sumSpace(businessReserve, need.database, need.sqliteTemp, need.files,
		need.upload, need.expanded, need.switchRecord)
	if err != nil {
		return err
	}
	archiveBytes, err := sumSpace(need.artifact, need.publishRecord)
	if err != nil {
		return err
	}
	label := "业务"
	switch {
	case archive == nil:
		if archiveBytes != 0 {
			return errors.New("归档卷尚未打开")
		}
	case archive.device == business.device:
		businessBytes, err = sumSpace(businessBytes, archiveBytes)
		if err != nil {
			return err
		}
		business.available = min(business.available, archive.available)
		label = "业务及归档共享"
	}
	if business.available < businessBytes {
		return &spaceError{volume: label, required: businessBytes, available: business.available}
	}
	if archive != nil && archive.device != business.device {
		required, err := sumSpace(archiveReserve, archiveBytes)
		if err != nil {
			return err
		}
		if archive.available < required {
			return &spaceError{volume: "归档", required: required, available: archive.available}
		}
	}
	return nil
}

// uploadLimit 计算当前接收上限，保留业务和已知的后续阶段空间。
func uploadLimit(business volumeSpace, expanded, sqliteTemp, switchRecord uint64) (uint64, error) {
	required, err := sumSpace(businessReserve, expanded, sqliteTemp, switchRecord, 1)
	if err != nil {
		return 0, err
	}
	if business.available < required {
		return 0, &spaceError{volume: "业务", required: required, available: business.available}
	}
	return min(maxUploadBytes, business.available-(required-1)), nil
}

func sumSpace(values ...uint64) (uint64, error) {
	var total uint64
	for _, value := range values {
		if value > math.MaxUint64-total {
			return 0, errors.New("备份空间预算超出可表示范围")
		}
		total += value
	}
	return total, nil
}

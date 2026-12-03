package backup

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
)

func TestReceiveArchiveRechecksSpaceAndUploadLimit(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	service := NewService(nil, root.Name(), "prod", slog.New(slog.DiscardHandler))
	callbacks := 0
	service.archiveSpace = func(_ *os.Root, _ *os.Root, need spaceNeed) error {
		callbacks++
		if callbacks == 2 {
			return &spaceError{volume: "业务"}
		}
		if need.upload != 128<<10 {
			t.Fatalf("接收预留金额错误: %d", need.upload)
		}
		return nil
	}
	noValidation := func() error { t.Fatal("上传失败后仍进入展开"); return nil }
	_, err = service.ReceiveArchive(t.Context(), root, strings.NewReader(strings.Repeat("x", 256<<10)), "", 256<<10, noValidation)
	if !errors.Is(err, ErrInsufficientSpace) || callbacks != 2 {
		t.Fatalf("下跌的卷余额未阻止第二次写入: %v", err)
	}
	if _, err := root.Stat("upload"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("容量失败后仍有上传残留: %v", err)
	}
	service.archiveSpace = func(*os.Root, *os.Root, spaceNeed) error { return nil }
	_, err = service.ReceiveArchive(t.Context(), root, io.MultiReader(bytes.NewReader([]byte("abc")), strings.NewReader("d")), "", 3, noValidation)
	if !errors.Is(err, ErrArchiveLimit) {
		t.Fatalf("未知长度的上传越过字节上限: %v", err)
	}
}

package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
)

// CreateBackup 保留旧下载的 tar.gz 格式。归档读取已固定的私有副本，
// 旧格式的 current 链接按快照库重建。
func (s *Service) CreateBackup(ctx context.Context, out io.Writer) error {
	var fixed FixedSnapshot
	err := s.withSnapshot(ctx, Online, func(ctx context.Context, snapshot FixedSnapshot) error {
		fixed = snapshot
		if err := snapshot.managed.RestoreCurrentLinks(ctx, snapshot.work.root); err != nil {
			return err
		}
		return writeLegacyArchive(ctx, snapshot.work.root.FS(), out)
	})
	if err == nil {
		s.log.Warn("备份下载已执行", "snapshot_at", fixed.SnapshotAt, "resumed_at", fixed.ResumedAt)
	}
	return err
}

func writeLegacyArchive(ctx context.Context, source fs.FS, out io.Writer) error {
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var link string
		if info.Mode()&fs.ModeSymlink != 0 {
			link, err = fs.ReadLink(source, name)
			if err != nil {
				return err
			}
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		header.Name = path.Clean(name)
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := source.Open(name)
		if err != nil {
			return err
		}
		return errors.Join(copyExact(ctx, tw, f, info.Size(), nil), f.Close())
	})
	return errors.Join(err, tw.Close(), gz.Close())
}

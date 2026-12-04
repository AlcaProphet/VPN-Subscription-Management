package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
)

const StagedCandidateDirectory = "candidate"

var ErrUploadTimeout = errors.New("上传进度不足或传输超时，请重新上传")

// UploadLimit 根据实际卷余额计算当前接收上限。
func (s *Service) UploadLimit(root *os.Root) (uint64, error) {
	free, err := availableSpace(root)
	if err != nil {
		return 0, ErrCandidateStorage
	}
	return uploadLimit(free, 0, 0, 0)
}

// ReceiveArchive 把上传流固定在本次操作的目录。已占用空间由卷余额反映，
// 展开阶段从清单计算实际预算。调用方统一负责撤销整个操作目录。
func (s *Service) ReceiveArchive(ctx context.Context, root *os.Root, source io.Reader, password string, limit uint64,
	validate func() error) (_ *Candidate, retErr error) {
	if s.mode != "prod" {
		return nil, ErrMode
	}
	const upload = "upload"
	f, err := root.OpenFile(upload, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, ErrCandidateStorage
	}
	var candidate *Candidate
	defer func() {
		if err := errors.Join(f.Close(), root.Remove(upload)); err != nil {
			retErr = errors.Join(retErr, ErrCandidateStorage)
		}
		if retErr != nil && candidate != nil && candidate.Close() != nil {
			retErr = errors.Join(retErr, ErrCandidateStorage)
		}
	}()
	buf := make([]byte, 128<<10)
	in := &archiveInput{ctx: ctx, src: source, remaining: int64(limit)}
	for {
		n, err := in.Read(buf)
		if n > 0 {
			if err := s.archiveSpace(root, nil, spaceNeed{upload: uint64(n)}); err != nil {
				return nil, err
			}
			if _, err := f.Write(buf[:n]); err != nil {
				return nil, candidateFileError(err)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if errors.Is(err, ErrUploadTimeout) {
				return nil, ErrUploadTimeout
			}
			return nil, archiveReadError(ctx, err)
		}
	}
	if err := validate(); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, ErrCandidateStorage
	}
	if err := root.Mkdir(StagedCandidateDirectory, 0o700); err != nil {
		return nil, ErrCandidateStorage
	}
	candidate, err = OpenStagedCandidate(root)
	if err != nil {
		return nil, err
	}
	candidate.Manifest, err = s.decodeArchive(ctx, f, password, candidate.root)
	if err != nil {
		return nil, archiveReadError(ctx, err)
	}
	return candidate, nil
}

// OpenStagedCandidate 打开本次操作固定的内部候选目录。关闭句柄由调用方
// 负责，保留或撤销其文件由持久操作状态决定。
func OpenStagedCandidate(root *os.Root) (*Candidate, error) {
	dir, err := OpenPrivateDirectory(filepath.Join(root.Name(), StagedCandidateDirectory))
	if err != nil {
		return nil, ErrCandidateStorage
	}
	return &Candidate{root: dir, close: sync.OnceValue(dir.Close)}, nil
}

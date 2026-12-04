package backup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sync"
	"syscall"

	"filippo.io/age"
)

const (
	archiveTempName = "artifact.vpnbackup"
	ageIntro        = "age-encryption.org/v1\n"
	maxAgeHeader    = 16 << 10
	ageWorkFactor   = 18
)

var (
	ErrArchiveInvalid   = errors.New("备份文件损坏、格式不支持或密码不正确")
	ErrArchiveLegacy    = errors.New("旧版整站备份需先通过对应版本恢复，再生成新版备份")
	ErrArchiveVersion   = errors.New("备份格式版本过高，请升级目标镜像")
	ErrArchiveLimit     = errors.New("备份传输大小、条目数或元数据超过上限")
	ErrArchivePassword  = errors.New("请输入备份加密密码")
	ErrCandidateStorage = errors.New("无法写入或清理本次恢复工作区")
)

// WithArchive 固定源快照并生成同卷私有临时文件。回调只会在写入层全部
// 关闭且文件同步后执行，文件名称仅在回调内有效，由后续发布流程决定是否移动。
func (s *Service) WithArchive(ctx context.Context, mode Mode, archiveDir, appVersion string, envelope Envelope, password string,
	consume func(context.Context, Manifest, string) error) error {
	if envelope != PlainGzip && envelope != AgeV1 {
		return ErrArchiveInvalid
	}
	if envelope == AgeV1 && password == "" {
		return ErrArchivePassword
	}
	return s.WithSnapshot(ctx, mode, func(ctx context.Context, snap FixedSnapshot) (retErr error) {
		archive, err := openArchiveDirectory(s.dataDir, archiveDir)
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, archive.Close()) }()
		work, err := newWorkspace(archive)
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, work.remove()) }()
		m, _, err := s.writeArchive(ctx, snap, work, appVersion, envelope, password, 0)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return consume(ctx, m, filepath.Join(work.root.Name(), archiveTempName))
	})
}

func (s *Service) writeArchive(ctx context.Context, snap FixedSnapshot, work *workspace, appVersion string,
	envelope Envelope, password string, publishRecord uint64) (Manifest, string, error) {
	m, err := makeManifest(ctx, snap, s.mode, appVersion, envelope)
	if err != nil {
		return Manifest{}, "", err
	}
	if _, err := m.validate(envelope); err != nil {
		return Manifest{}, "", err
	}
	manifest, err := json.Marshal(m)
	if err != nil {
		return Manifest{}, "", err
	}
	if len(manifest) > maxManifest {
		return Manifest{}, "", ErrArchiveLimit
	}
	if err := checkTarBudget(len(manifest), m.Files); err != nil {
		return Manifest{}, "", err
	}
	check := func(n uint64) error {
		return s.archiveSpace(snap.work.root, work.root, spaceNeed{artifact: n, publishRecord: publishRecord})
	}
	if err := check(0); err != nil {
		return Manifest{}, "", err
	}
	out, err := work.root.OpenFile(archiveTempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Manifest{}, "", err
	}
	hash := sha256.New()
	err = finishArchiveFile(out, func() error {
		limited := &archiveOutput{ctx: ctx, out: io.MultiWriter(out, hash), remaining: maxUploadBytes, check: check}
		buffered := bufio.NewWriterSize(limited, 1<<20)
		if err := s.encodeArchive(ctx, buffered, envelope, password, func(tw *tar.Writer) error {
			return writeTarContents(ctx, tw, snap.work.root, manifest, m.Files)
		}); err != nil {
			return err
		}
		return buffered.Flush()
	}, func() error { return errors.Join(ctx.Err(), check(0)) })
	return m, fmt.Sprintf("%x", hash.Sum(nil)), err
}

type syncFile interface {
	Sync() error
	Close() error
}

func finishArchiveFile(file syncFile, encode, check func() error) (retErr error) {
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	if err := encode(); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	return file.Sync()
}

func (s *Service) encodeArchive(ctx context.Context, out io.Writer, envelope Envelope, password string, entries func(*tar.Writer) error) error {
	if envelope == PlainGzip {
		return writeGzipTar(out, entries)
	}
	recipient, err := age.NewScryptRecipient(password)
	if err != nil {
		return ErrArchivePassword
	}
	recipient.SetWorkFactor(ageWorkFactor)
	var encrypted io.WriteCloser
	err = s.withScrypt(ctx, func() error {
		var err error
		encrypted, err = age.Encrypt(out, recipient)
		return err
	})
	if err != nil {
		return err
	}
	return errors.Join(writeGzipTar(encrypted, entries), encrypted.Close())
}

func writeGzipTar(out io.Writer, entries func(*tar.Writer) error) error {
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	return errors.Join(entries(tw), tw.Close(), gz.Close())
}

func writeTarContents(ctx context.Context, out *tar.Writer, source *os.Root, manifest []byte, files []fileDigest) error {
	if err := out.WriteHeader(archiveTarHeader(manifestName, int64(len(manifest)))); err != nil {
		return err
	}
	if _, err := out.Write(manifest); err != nil {
		return err
	}
	for _, file := range files {
		if err := out.WriteHeader(archiveTarHeader(file.Path, file.Size)); err != nil {
			return err
		}
		if err := writeTarFile(ctx, out, source, file); err != nil {
			return err
		}
	}
	return nil
}

func writeTarFile(ctx context.Context, out io.Writer, source *os.Root, file fileDigest) (retErr error) {
	in, info, err := openRegularFile(source, file.Path)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, in.Close()) }()
	if info.Size() != file.Size {
		return errors.New("固定文件大小已变化")
	}
	hash := sha256.New()
	if err := copyExact(ctx, io.MultiWriter(out, hash), in, file.Size, nil); err != nil {
		return err
	}
	return verifyDigest(hash.Sum(nil), file)
}

// Candidate 持有已验证完整归档的私有文件。使用方须关闭候选以清理工作区。
type Candidate struct {
	Manifest Manifest
	root     *os.Root
	close    func() error
}

func (c *Candidate) Root() *os.Root { return c.root }
func (c *Candidate) Close() error   { return c.close() }

// ReserveSQLiteWrite 复查候选卷容量，计入回滚日志和 SQLite 临时页。
func (c *Candidate) ReserveSQLiteWrite(size int64) error {
	if err := checkSpace(c.root, nil, spaceNeed{sqliteTemp: 2 * uint64(size)}); err != nil {
		var space *spaceError
		if errors.As(err, &space) {
			return space
		}
		return ErrCandidateStorage
	}
	return nil
}

// ExtractArchive 读取单个完整输入。调用方负责底层输入的关闭和读期限。
func (s *Service) ExtractArchive(ctx context.Context, source io.Reader, password string) (_ *Candidate, retErr error) {
	if s.mode != "prod" {
		return nil, ErrMode
	}
	work, err := openWorkDirectory(s.dataDir)
	if err != nil {
		return nil, ErrCandidateStorage
	}
	defer func() {
		if retErr != nil && work.Close() != nil {
			retErr = errors.Join(retErr, ErrCandidateStorage)
		}
	}()
	candidate, err := newWorkspace(work)
	if err != nil {
		return nil, ErrCandidateStorage
	}
	defer func() {
		if retErr != nil && candidate.remove() != nil {
			retErr = errors.Join(retErr, ErrCandidateStorage)
		}
	}()
	manifest, err := s.decodeArchive(ctx, source, password, candidate.root)
	if err != nil {
		return nil, archiveReadError(ctx, err)
	}
	return &Candidate{Manifest: manifest, root: candidate.root, close: sync.OnceValue(func() error {
		return errors.Join(candidate.remove(), work.Close())
	})}, nil
}

func (s *Service) decodeArchive(ctx context.Context, src io.Reader, password string, target *os.Root) (_ Manifest, retErr error) {
	raw := bufio.NewReaderSize(&archiveInput{ctx: ctx, src: src, remaining: maxUploadBytes}, maxAgeHeader)
	envelope, gzipInput, err := s.openEnvelope(ctx, raw, password)
	if err != nil {
		return Manifest{}, err
	}
	gz, err := gzip.NewReader(gzipInput)
	if err != nil {
		return Manifest{}, err
	}
	defer func() { retErr = errors.Join(retErr, gz.Close()) }()
	gz.Multistream(false)
	t := strictTar{r: &archiveInput{ctx: ctx, src: gz, remaining: maxExpandedBytes + maxArchiveOverhead}}
	m, total, err := readTarManifest(&t, envelope)
	if err != nil {
		return Manifest{}, err
	}
	check := func() error { return s.archiveSpace(target, nil, spaceNeed{expanded: uint64(total)}) }
	if err := check(); err != nil {
		return Manifest{}, err
	}
	for _, file := range m.Files {
		h, err := t.header(false)
		if err != nil {
			return Manifest{}, err
		}
		if h.Name != file.Path || h.Size != file.Size {
			return Manifest{}, ErrArchiveInvalid
		}
		if err := extractFile(ctx, target, t.r, file, func(n int64) error {
			if err := check(); err != nil {
				return err
			}
			total -= n
			return nil
		}); err != nil {
			return Manifest{}, err
		}
		if err := t.padding(file.Size); err != nil {
			return Manifest{}, err
		}
	}
	if err := t.finish(); err != nil {
		return Manifest{}, err
	}
	// gzip 的 EOF 校验 CRC/长度，下一层的 EOF 校验单成员和 age 终块。
	for _, input := range []io.Reader{t.r, gzipInput, raw} {
		if err := streamEOF(input); err != nil {
			return Manifest{}, err
		}
	}
	return m, errors.Join(ctx.Err(), check())
}

func readTarManifest(t *strictTar, envelope Envelope) (Manifest, int64, error) {
	h, err := t.header(true)
	if err != nil {
		return Manifest{}, 0, err
	}
	raw := make([]byte, h.Size)
	if _, err := io.ReadFull(t.r, raw); err != nil {
		return Manifest{}, 0, err
	}
	if err := t.padding(h.Size); err != nil {
		return Manifest{}, 0, err
	}
	m, err := decodeManifest(raw)
	if err != nil {
		return Manifest{}, 0, err
	}
	total, err := m.validate(envelope)
	return m, total, err
}

func extractFile(ctx context.Context, target *os.Root, src io.Reader, file fileDigest, check func(int64) error) (retErr error) {
	if err := target.MkdirAll(path.Dir(file.Path), 0o700); err != nil {
		return candidateFileError(err)
	}
	out, err := target.OpenFile(file.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return candidateFileError(err)
	}
	defer func() {
		if out.Close() != nil {
			retErr = errors.Join(retErr, ErrCandidateStorage)
		}
	}()
	hash := sha256.New()
	if err := copyExact(ctx, io.MultiWriter(out, hash), io.LimitReader(src, file.Size), file.Size, check); err != nil {
		var disk *os.PathError
		if errors.As(err, &disk) {
			return candidateFileError(disk)
		}
		return err
	}
	return verifyDigest(hash.Sum(nil), file)
}

func candidateFileError(err error) error {
	if errors.Is(err, os.ErrExist) || errors.Is(err, syscall.ENOTDIR) {
		return ErrArchiveInvalid
	}
	return ErrCandidateStorage
}

func archiveReadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var space *spaceError
	if errors.As(err, &space) {
		return space
	}
	for _, known := range []error{ErrArchiveLimit, ErrArchiveLegacy, ErrArchiveVersion, ErrDatabaseLimit, ErrExpandedLimit, ErrMode, ErrCandidateStorage} {
		if errors.Is(err, known) {
			return known
		}
	}
	return ErrArchiveInvalid
}

func (s *Service) openEnvelope(ctx context.Context, raw *bufio.Reader, password string) (Envelope, *bufio.Reader, error) {
	prefix, err := raw.Peek(2)
	if err != nil {
		return "", nil, err
	}
	if prefix[0] == 0x1f && prefix[1] == 0x8b {
		return PlainGzip, raw, nil
	}
	prefix, err = raw.Peek(len(ageIntro))
	if err != nil || string(prefix) != ageIntro || password == "" {
		return "", nil, ErrArchiveInvalid
	}
	var header bytes.Buffer
	for {
		line, err := raw.ReadSlice('\n')
		if len(line)+header.Len() > maxAgeHeader || errors.Is(err, bufio.ErrBufferFull) {
			return "", nil, ErrArchiveLimit
		}
		if err != nil {
			return "", nil, err
		}
		if _, err := header.Write(line); err != nil {
			return "", nil, err
		}
		if bytes.HasPrefix(line, []byte("--- ")) {
			break
		}
	}
	identity, err := age.NewScryptIdentity(password)
	if err != nil {
		return "", nil, ErrArchiveInvalid
	}
	identity.SetMaxWorkFactor(ageWorkFactor)
	var payload io.Reader
	err = s.withScrypt(ctx, func() error {
		var err error
		payload, err = age.Decrypt(io.MultiReader(&header, raw), identity)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	return AgeV1, bufio.NewReader(payload), nil
}

func (s *Service) withScrypt(ctx context.Context, derive func() error) error {
	select {
	case s.scrypt <- struct{}{}:
		defer func() { <-s.scrypt }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return derive()
}

type archiveInput struct {
	ctx       context.Context
	src       io.Reader
	remaining int64
	err       error
}

func (r *archiveInput) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.err != nil {
		return 0, r.err
	}
	if r.remaining == 0 {
		n, err := r.src.Read(p[:1])
		if n != 0 {
			err = ErrArchiveLimit
		}
		r.err = err
		return 0, err
	}
	n, err := r.src.Read(p[:min(int64(len(p)), r.remaining)])
	r.remaining -= int64(n)
	r.err = err
	return n, err
}

type archiveOutput struct {
	ctx       context.Context
	out       io.Writer
	remaining int64
	check     func(uint64) error
}

func (w *archiveOutput) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, ErrArchiveLimit
	}
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if err := w.check(uint64(len(p))); err != nil {
		return 0, err
	}
	n, err := w.out.Write(p)
	w.remaining -= int64(n)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func streamEOF(r io.Reader) error {
	var extra [1]byte
	n, err := io.ReadFull(r, extra[:])
	if n != 0 {
		return ErrArchiveInvalid
	}
	if err == io.EOF {
		return nil
	}
	return err
}

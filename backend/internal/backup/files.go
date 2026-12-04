package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"unicode"

	"vpn-sub/internal/config"
	"vpn-sub/internal/platform"
	"vpn-sub/internal/version"
)

const (
	maxArchiveFiles = 100_000
	maxArchivePath  = 1024
	maxPathSegment  = 255
	copyCheckBytes  = 8 << 20
)

type managedReference struct {
	path    string
	maxSize int64
	icon    bool
}

// ManagedFiles 是已校验数据库中的业务文件声明，可供候选预检复用。
type ManagedFiles struct {
	references []managedReference
	versions   []version.BackupFile
}

// ReadManagedFiles 只从数据库副本声明业务文件，快照和恢复共用此合同。
func ReadManagedFiles(ctx context.Context, db *sql.DB) (ManagedFiles, error) {
	icon, err := config.BackupSiteIcon(ctx, db)
	if err != nil {
		return ManagedFiles{}, err
	}
	remaining := maxArchiveFiles - 2 // manifest.json 与 app.db 各占一个逻辑条目
	if icon != "" {
		remaining--
	}
	versions, err := version.BackupFiles(ctx, db, remaining)
	if err != nil {
		return ManagedFiles{}, fmt.Errorf("读取备份版本引用: %w", err)
	}
	installers, err := platform.BackupInstallers(ctx, db, remaining-len(versions))
	if err != nil {
		return ManagedFiles{}, fmt.Errorf("读取备份安装包引用: %w", err)
	}
	refs := make([]managedReference, 0, len(versions)+len(installers)+1)
	for _, file := range versions {
		refs = append(refs, managedReference{path: "contents/" + file.Path(), maxSize: version.MaxContentSize})
	}
	for _, installer := range installers {
		if !validArchivePath(installer.Path) {
			return ManagedFiles{}, fmt.Errorf("平台 %d 的安装包路径无效", installer.PlatformID)
		}
		refs = append(refs, managedReference{path: installer.Path, maxSize: platform.MaxInstallerSize})
	}
	if icon != "" {
		refs = append(refs, managedReference{path: icon, maxSize: config.MaxIconSize, icon: true})
	}
	slices.SortFunc(refs, func(a, b managedReference) int { return strings.Compare(a.path, b.path) })
	for i := 1; i < len(refs); i++ {
		if refs[i-1].path == refs[i].path {
			return ManagedFiles{}, errors.New("业务库重复引用同一备份路径")
		}
	}
	return ManagedFiles{references: refs, versions: versions}, nil
}

func validArchivePath(name string) bool {
	if len(name) > maxArchivePath || !fs.ValidPath(name) || name == "." ||
		strings.ContainsAny(name, "\\:") || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if len(part) > maxPathSegment {
			return false
		}
	}
	return true
}

type sizedFile struct {
	managedReference
	size int64
}

type inspectedFiles struct {
	files          []sizedFile
	total          uint64
	excludedPublic int
}

// inspectSource 核对引用并为固定阶段估算字节，计数提示被排除的公开文件。
func (m ManagedFiles) inspectSource(ctx context.Context, source *os.Root) (inspectedFiles, error) {
	result, err := m.inspect(ctx, source)
	if err != nil {
		if errors.Is(err, config.ErrSiteIconTypeMismatch) {
			err = fmt.Errorf("%w。请在面板配置中替换站点图标或恢复默认图标后重试", err)
		}
		return inspectedFiles{}, err
	}
	result.excludedPublic, err = countUnmanaged(ctx, source, "public", m.references)
	return result, err
}

func (m ManagedFiles) inspect(ctx context.Context, root *os.Root) (inspectedFiles, error) {
	result := inspectedFiles{files: make([]sizedFile, 0, len(m.references))}
	for _, ref := range m.references {
		if err := ctx.Err(); err != nil {
			return inspectedFiles{}, err
		}
		f, size, err := openManagedFile(root, ref)
		if err != nil {
			return inspectedFiles{}, fmt.Errorf("核验受管文件 %s: %w", ref.path, err)
		}
		if err := f.Close(); err != nil {
			return inspectedFiles{}, err
		}
		result.total += uint64(size)
		if result.total > maxExpandedBytes {
			return inspectedFiles{}, errors.New("受管文件总量超过备份展开上限")
		}
		result.files = append(result.files, sizedFile{managedReference: ref, size: size})
	}
	return result, nil
}

func openManagedFile(root *os.Root, ref managedReference) (*os.File, int64, error) {
	f, info, err := openRegularFile(root, ref.path)
	if err != nil {
		return nil, 0, err
	}
	if info.Size() < 0 || info.Size() > ref.maxSize {
		return nil, 0, errors.Join(errors.New("文件超过所属领域大小限制"), f.Close())
	}
	if ref.icon {
		var header [512]byte
		n, err := f.ReadAt(header[:], 0)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, errors.Join(err, f.Close())
		}
		if err := config.ValidateSiteIconType(ref.path, header[:n]); err != nil {
			return nil, 0, errors.Join(err, f.Close())
		}
	}
	return f, info.Size(), nil
}

func openRegularFile(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	if !validArchivePath(name) {
		return nil, nil, errors.New("文件路径不是规范的备份相对路径")
	}
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		info, err := root.Lstat(parent)
		if err != nil {
			return nil, nil, err
		}
		if !info.IsDir() {
			return nil, nil, errors.New("文件父路径必须为实际目录")
		}
	}
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || !singleLink(info) {
		return nil, nil, errors.New("受管条目必须为无链接的普通文件")
	}
	f, err := root.OpenFile(name, regularReadFlags, 0)
	if err != nil {
		return nil, nil, err
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) || !actual.Mode().IsRegular() || !singleLink(actual) {
		return nil, nil, errors.Join(errors.New("受管文件在打开时已变化"), err, f.Close())
	}
	return f, actual, nil
}

func countUnmanaged(ctx context.Context, root *os.Root, dir string, refs []managedReference) (int, error) {
	info, err := root.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return 1, nil
	}
	count := 0
	err = fs.WalkDir(root.FS(), dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.IsDir() {
			_, declared := slices.BinarySearchFunc(refs, name, func(ref managedReference, name string) int {
				return strings.Compare(ref.path, name)
			})
			if !declared {
				count++
			}
		}
		return nil
	})
	return count, err
}

// fix 仅复制已声明的文件。固定中止后撤销本作业，包括同工作区内的数据库副本。
func (p inspectedFiles) fix(ctx context.Context, source *os.Root, target *workspace) (retErr error) {
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, target.remove())
		}
	}()
	if err := checkSpace(target.root, nil, spaceNeed{files: p.total}); err != nil {
		return err
	}
	for _, file := range p.files {
		if err := copyManagedFile(ctx, source, target.root, file); err != nil {
			return fmt.Errorf("固定受管文件 %s: %w", file.path, err)
		}
	}
	return checkSpace(target.root, nil, spaceNeed{})
}

func copyManagedFile(ctx context.Context, source, target *os.Root, file sizedFile) (retErr error) {
	in, size, err := openManagedFile(source, file.managedReference)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, in.Close()) }()
	if size != file.size {
		return errors.New("受管文件大小在固定前已变化")
	}
	if err := target.MkdirAll(path.Dir(file.path), 0o700); err != nil {
		return err
	}
	out, err := target.OpenFile(file.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, out.Close()) }()
	return copyExact(ctx, out, in, size, func(next int64) error {
		return checkSpace(target, nil, spaceNeed{files: uint64(next)})
	})
}

func copyExact(ctx context.Context, out io.Writer, in io.Reader, size int64, beforeWrite func(int64) error) error {
	for remaining := size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		next := min(remaining, copyCheckBytes)
		if beforeWrite != nil {
			if err := beforeWrite(next); err != nil {
				return err
			}
		}
		if _, err := io.CopyN(out, in, next); err != nil {
			return err
		}
		remaining -= next
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var extra [1]byte
	n, err := io.ReadFull(in, extra[:])
	if n != 0 {
		return errors.New("文件大小超过预期")
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

type fileDigest struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// digests 在固定完成后读取独立副本，供后续归档清单使用。
func (p inspectedFiles) digests(ctx context.Context, fixed *os.Root) ([]fileDigest, error) {
	result := make([]fileDigest, 0, len(p.files))
	for _, file := range p.files {
		digest, err := digestFile(ctx, fixed, file.path, file.size)
		if err != nil {
			return nil, err
		}
		result = append(result, digest)
	}
	return result, nil
}

func digestFile(ctx context.Context, root *os.Root, name string, size int64) (_ fileDigest, retErr error) {
	in, info, err := openRegularFile(root, name)
	if err != nil {
		return fileDigest{}, err
	}
	defer func() { retErr = errors.Join(retErr, in.Close()) }()
	if size != info.Size() {
		return fileDigest{}, errors.New("固定文件大小已变化")
	}
	h := sha256.New()
	if err := copyExact(ctx, h, in, size, nil); err != nil {
		return fileDigest{}, err
	}
	return fileDigest{Path: name, Size: size, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// VerifyCandidate 预检已解包的业务文件，只接受数据库声明的集合。
func (m ManagedFiles) VerifyCandidate(ctx context.Context, root *os.Root) error {
	if _, err := m.inspect(ctx, root); err != nil {
		return err
	}
	for _, dir := range []string{"contents", "public"} {
		count, err := countUnmanaged(ctx, root, dir, m.references)
		if err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("候选 %s 目录包含 %d 个未声明条目", dir, count)
		}
	}
	return nil
}

// RestoreCurrentLinks 在候选数据通过预检后重建当前指针。
func (m ManagedFiles) RestoreCurrentLinks(ctx context.Context, root *os.Root) error {
	for _, file := range m.versions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := file.RestoreCurrentLink(root); err != nil {
			return fmt.Errorf("重建当前版本指针: %w", err)
		}
	}
	return nil
}

// VerifyInstalled 从实际业务路径读取声明及已经生成的当前版本指针。
func (m ManagedFiles) VerifyInstalled(ctx context.Context, root *os.Root) error {
	if _, err := m.inspect(ctx, root); err != nil {
		return err
	}
	for _, file := range m.versions {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := file.VerifyCurrentLink(root); err != nil {
			return err
		}
	}
	return nil
}

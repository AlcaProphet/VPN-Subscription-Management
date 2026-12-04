package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

const (
	workDirectory    = ".restore"
	archiveDirectory = ".backups"
)

type ArchiveDirectoryStatus struct {
	Path      string `json:"path"`
	Available bool   `json:"available"`
}

// ArchiveDirectory 检查实际进程身份、目录写入与卷最低预留。
func (s *Service) ArchiveDirectory(override string) ArchiveDirectoryStatus {
	status := ArchiveDirectoryStatus{Path: filepath.Join(s.dataDir, archiveDirectory)}
	if override != "" {
		status.Path = override
	}
	root, err := openArchiveDirectory(s.dataDir, override)
	if err != nil {
		return status
	}
	status.Path = root.Name()
	work, err := newWorkspace(root)
	if err == nil {
		business, openErr := os.OpenRoot(s.dataDir)
		err = openErr
		if openErr == nil {
			err = errors.Join(checkSpace(business, root, spaceNeed{}), business.Close())
		}
		err = errors.Join(err, work.remove())
	}
	status.Available = errors.Join(err, root.Close()) == nil
	return status
}

func openWorkDirectory(dataDir string) (*os.Root, error) {
	data, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return nil, err
	}
	work, err := openPrivateDirectory(filepath.Join(data, workDirectory))
	if err != nil {
		return nil, err
	}
	if err := checkWorkspaceRename(data, work.Name()); err != nil {
		return nil, errors.Join(fmt.Errorf("恢复工作区无法与业务目录同卷改名: %w", err), work.Close())
	}
	return work, nil
}

// OpenRestoreDirectory 验证恢复根的权限与同卷改名能力。
func OpenRestoreDirectory(dataDir string) (*os.Root, error) {
	return openWorkDirectory(dataDir)
}

func openArchiveDirectory(dataDir, override string) (*os.Root, error) {
	data, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return nil, err
	}
	data, err = filepath.Abs(data)
	if err != nil {
		return nil, err
	}
	base := filepath.Join(data, archiveDirectory)
	if override != "" {
		base, err = physicalPath(override)
		if err != nil {
			return nil, err
		}
	}
	if withinPath(base, data) {
		return nil, errors.New("归档目录不能覆盖业务数据目录")
	}
	for _, name := range []string{"public", "contents", workDirectory} {
		reserved := filepath.Join(data, name)
		if withinPath(base, reserved) || withinPath(reserved, base) {
			return nil, errors.New("归档目录必须独立于公开、内容和恢复目录")
		}
		if physical, err := filepath.EvalSymlinks(reserved); err == nil &&
			(withinPath(base, physical) || withinPath(physical, base)) {
			return nil, errors.New("归档目录与业务目录的实际路径重合")
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return openPrivateDirectory(base)
}

// physicalPath 规范化已存在的父目录，保留末端名称以便拒绝末端链接。
func physicalPath(name string) (string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}

func withinPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	// 文件系统可能忽略大小写，绑定挂载也可能以不同路径引用同一目录。
	p, err := os.Stat(parent)
	if err != nil {
		return false
	}
	for dir := child; ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && os.SameFile(p, info) {
			return true
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}

func openPrivateDirectory(name string) (*os.Root, error) {
	if err := os.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return OpenPrivateDirectory(name)
}

// OpenPrivateDirectory 打开已有的应用私有目录，拒绝错误权限、属主及链接。
func OpenPrivateDirectory(name string) (*os.Root, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode() != os.ModeDir|0o700 || !ownedByProcess(info) {
		return nil, errors.New("私有目录须由应用身份持有且权限为 0700")
	}
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		return nil, errors.Join(errors.New("私有目录已变化"), err, root.Close())
	}
	return root, nil
}

// 同设备号的独立绑定挂载也可能无法改名，使用本次创建的空目录验证。
func checkWorkspaceRename(dataDir, workDir string) (retErr error) {
	dir, err := os.MkdirTemp(workDir, ".rename-probe-")
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, os.Remove(dir)) }()
	probe, err := os.MkdirTemp(dataDir, ".restore-probe-")
	if err != nil {
		return err
	}
	dest := filepath.Join(dir, "source")
	if err := os.Rename(probe, dest); err != nil {
		return errors.Join(err, os.Remove(probe))
	}
	return os.Remove(dest)
}

type workspace struct {
	parent *os.Root
	root   *os.Root
	name   string
	info   os.FileInfo
	closed bool
}

// newWorkspace 在业务或归档卷的私有根下创建仅本作业拥有的目录。
func newWorkspace(parent *os.Root) (*workspace, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return nil, err
	}
	return createWorkspace(parent, "job-"+id.String())
}

func createWorkspace(parent *os.Root, name string) (*workspace, error) {
	if err := parent.Mkdir(name, 0o700); err != nil {
		return nil, err
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, errors.Join(err, parent.Remove(name))
	}
	info, err := root.Stat(".")
	if err != nil {
		return nil, errors.Join(err, root.Close(), parent.Remove(name))
	}
	return &workspace{parent: parent, root: root, name: name, info: info}, nil
}

func syncBackupDirectory(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// remove 只清理本作业目录；已发布产物和其他作业的目录均在其作用范围外。
func (w *workspace) remove() error {
	var closeErr error
	if !w.closed {
		closeErr = w.root.Close()
		w.closed = true
	}
	actual, err := w.parent.Lstat(w.name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return closeErr
	case err != nil:
		return errors.Join(closeErr, err)
	case !os.SameFile(w.info, actual):
		return errors.Join(closeErr, errors.New("工作区归属已变化"))
	default:
		return errors.Join(closeErr, w.parent.RemoveAll(w.name))
	}
}

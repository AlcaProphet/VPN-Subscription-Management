//go:build linux || darwin

package backup

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestBackupSpaceBudgets(t *testing.T) {
	const mib = 1 << 20
	need := spaceNeed{database: 5 * mib, sqliteTemp: 6 * mib, files: 664 * mib, artifact: 665 * mib, publishRecord: mib}
	needBusiness := uint64(businessReserve + 675*mib)
	needArchive := uint64(archiveReserve + 666*mib)
	needShared := uint64(businessReserve + 1341*mib)
	for _, tc := range []struct {
		name             string
		business, output uint64
		archiveDevice    uint64
		wantVolume       string
		wantRequired     uint64
	}{
		{"同卷刚好满足", needShared, needShared, 1, "", 0},
		{"同卷累计超限", needShared - 1, needShared, 1, "业务及归档共享", needShared},
		{"同卷取较低余额", needShared, needShared - 1, 1, "业务及归档共享", needShared},
		{"独立挂载刚好满足", needBusiness, needArchive, 2, "", 0},
		{"业务卷不足", needBusiness - 1, needArchive, 2, "业务", needBusiness},
		{"归档卷不足", needBusiness, needArchive - 1, 2, "归档", needArchive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkVolumeSpace(volumeSpace{1, tc.business}, &volumeSpace{tc.archiveDevice, tc.output}, need)
			if tc.wantVolume == "" {
				mustBackup(t, err)
				return
			}
			var low *spaceError
			if !errors.As(err, &low) || low.volume != tc.wantVolume || low.required != tc.wantRequired {
				t.Fatalf("空间错误信息不匹配：%v", err)
			}
		})
	}
	total := uint64(businessReserve + (665+665+10+1)*mib)
	restore := spaceNeed{upload: 665 * mib, expanded: 665 * mib, sqliteTemp: 10 * mib, switchRecord: mib}
	mustBackup(t, checkVolumeSpace(volumeSpace{1, total}, nil, restore))
	var low *spaceError
	if err := checkVolumeSpace(volumeSpace{1, total - 1}, nil, restore); !errors.As(err, &low) ||
		low.required != total || low.volume != "业务" {
		t.Fatalf("恢复峰值预算错误：%v", err)
	}
	if err := checkVolumeSpace(volumeSpace{1, math.MaxUint64}, nil, spaceNeed{files: math.MaxUint64}); err == nil {
		t.Fatal("空间预算发生溢出")
	}
}

func TestRestoreUploadLimit(t *testing.T) {
	const mib = 1 << 20
	const remaining = 257 * mib
	const alreadyBudgeted = businessReserve + 42*mib + 2*mib + mib
	upper, err := uploadLimit(volumeSpace{1, alreadyBudgeted + remaining}, 42*mib, 2*mib, mib)
	mustBackup(t, err)
	if upper != remaining {
		t.Fatalf("动态上限为 %d", upper)
	}
	upper, err = uploadLimit(volumeSpace{1, alreadyBudgeted + 4*maxUploadBytes}, 42*mib, 2*mib, mib)
	mustBackup(t, err)
	if upper != maxUploadBytes {
		t.Fatalf("上传上限超过冻结值：%d", upper)
	}
	var low *spaceError
	if upper, err := uploadLimit(volumeSpace{1, alreadyBudgeted}, 42*mib, 2*mib, mib); upper != 0 || !errors.As(err, &low) {
		t.Fatalf("容量耗尽仍允许上传：%d，%v", upper, err)
	}
}

func TestPrivateDirectoriesAndOwnedCleanup(t *testing.T) {
	dir := t.TempDir()
	work := simulatedWorkspace(t, dir)
	root, err := openArchiveDirectory(dir, "")
	mustBackup(t, err)
	t.Cleanup(func() { mustBackup(t, root.Close()) })
	for _, location := range []*os.Root{work.parent, work.root, root} {
		info, err := location.Stat(".")
		mustBackup(t, err)
		if info.Mode().Perm() != 0o700 || !ownedByProcess(info) {
			t.Fatalf("私有根权限或属主错误：%s", info.Mode())
		}
	}
	public := filepath.Join(dir, "public")
	mustBackup(t, os.Mkdir(public, 0o755))
	alias := filepath.Join(dir, "public-alias")
	mustBackup(t, os.Symlink(public, alias))
	for _, override := range []string{dir, public, filepath.Join(public, "archives"),
		filepath.Join(alias, "archives"), filepath.Join(dir, workDirectory), filepath.Join(dir, "contents")} {
		if _, err := openArchiveDirectory(dir, override); err == nil {
			t.Fatalf("接受了业务或公开目录 %s", override)
		}
	}
	external := filepath.Join(t.TempDir(), "archives")
	mustBackup(t, os.Mkdir(external, 0o755))
	if _, err := openArchiveDirectory(dir, external); err == nil {
		t.Fatal("接受了权限过宽的归档目录")
	}
	mustBackup(t, os.Chmod(external, 0o700))
	outsideAlias := filepath.Join(dir, "archive-alias")
	mustBackup(t, os.Symlink(external, outsideAlias))
	if _, err := openArchiveDirectory(dir, outsideAlias); err == nil {
		t.Fatal("接受了符号链接形式的归档根")
	}
	archive, err := openArchiveDirectory(dir, external)
	mustBackup(t, err)
	t.Cleanup(func() { mustBackup(t, archive.Close()) })
	pending, err := newWorkspace(archive)
	mustBackup(t, err)
	_, err = availableSpace(archive)
	mustBackup(t, err)
	putManagedTestFile(t, pending.root, "temp", []byte("新产物"))
	putManagedTestFile(t, archive, "previous", []byte("旧产物"))
	mustBackup(t, archive.Rename(filepath.Join(pending.name, "temp"), "ready"))
	mustBackup(t, pending.remove())
	mustBackup(t, pending.remove())
	for _, name := range []string{"previous", "ready"} {
		_, err := archive.Stat(name)
		mustBackup(t, err)
	}
	mustBackup(t, work.parent.Rename(work.name, "retained"))
	mustBackup(t, work.parent.Mkdir(work.name, 0o700))
	if err := work.remove(); err == nil {
		t.Fatal("清理误认已替换的作业目录")
	}
	_, err = work.parent.Stat(work.name)
	mustBackup(t, err)
	mustBackup(t, work.parent.Remove(work.name))
}

// 在隔离 Linux 容器中传入独立的小容量可写挂载，验证真实文件系统的报告和早退。
func TestIndependentArchiveMount(t *testing.T) {
	mount := os.Getenv("VPN_BACKUP_TEST_ARCHIVE_MOUNT")
	if mount == "" {
		t.Skip("需要独立挂载")
	}
	dir := t.TempDir()
	db := managedTestStore(t, dir).DB()
	work := simulatedWorkspace(t, dir)
	archiveDir, err := os.MkdirTemp(mount, "backup-test-")
	mustBackup(t, err)
	t.Cleanup(func() { mustBackup(t, os.RemoveAll(archiveDir)) })
	archive, err := openArchiveDirectory(dir, archiveDir)
	mustBackup(t, err)
	t.Cleanup(func() { mustBackup(t, archive.Close()) })
	business, err := availableSpace(work.root)
	mustBackup(t, err)
	other, err := availableSpace(archive)
	mustBackup(t, err)
	if other.device == business.device || other.available >= archiveReserve {
		t.Fatalf("测试需要独立且小于 %d 字节的挂载：%+v", archiveReserve, other)
	}
	var low *spaceError
	if err := checkSpace(work.root, archive, spaceNeed{artifact: 1}); !errors.As(err, &low) || low.volume != "归档" {
		t.Fatalf("独立归档挂载容量判定错误：%v", err)
	}
	entries, err := os.ReadDir(archiveDir)
	mustBackup(t, err)
	if len(entries) != 0 {
		t.Fatalf("低空间仍创建了归档：%v", entries)
	}
	backupExec(t, db, `INSERT INTO system_config (key, value) VALUES ('backup_probe', 'write-after-rejection')`)
	var value string
	mustBackup(t, db.QueryRowContext(context.Background(), `SELECT value FROM system_config WHERE key='backup_probe'`).Scan(&value))
	if value != "write-after-rejection" {
		t.Fatal("空间不足后业务库写入失败")
	}
	same, err := openArchiveDirectory(dir, "")
	mustBackup(t, err)
	t.Cleanup(func() { mustBackup(t, same.Close()) })
	mustBackup(t, checkSpace(work.root, same, spaceNeed{artifact: 1}))
	if err := checkWorkspaceRename(dir, archiveDir); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("测试环境未拒绝跨卷改名：%v", err)
	}
	lowData, err := os.MkdirTemp(mount, "business-test-")
	mustBackup(t, err)
	t.Cleanup(func() { mustBackup(t, os.RemoveAll(lowData)) })
	lowWork := simulatedWorkspace(t, lowData)
	source := backupRoot(t, dir)
	const file = "contents/rule/1/v1"
	putManagedTestFile(t, source, file, []byte("small"))
	refs := ManagedFiles{references: []managedReference{{path: file, maxSize: 10}}}
	ctx := context.Background()
	plan, err := refs.inspectSource(ctx, source)
	mustBackup(t, err)
	if err := plan.fix(ctx, source, lowWork); !errors.As(err, &low) || low.volume != "业务" {
		t.Fatalf("业务卷空间不足仍尝试固定文件：%v", err)
	}
	if _, err := lowWork.parent.Stat(lowWork.name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("低空间中止后工作区仍存在：%v", err)
	}
	mustBackup(t, plan.fix(ctx, source, work))
}

//go:build linux || darwin

package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"vpn-sub/internal/config"
	"vpn-sub/internal/platform"
	"vpn-sub/internal/store"
	"vpn-sub/migrations"
)

func managedTestStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(dir, "live.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mustBackup(t, st.Close()) })
	mustBackup(t, st.Migrate(context.Background(), migrations.FS))
	return st
}

func mustBackup(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func backupExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	_, err := db.Exec(query, args...)
	mustBackup(t, err)
}

func backupRoot(t *testing.T, name string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(name)
	mustBackup(t, err)
	t.Cleanup(func() { mustBackup(t, root.Close()) })
	return root
}

func putManagedTestFile(t *testing.T, root *os.Root, name string, data []byte) {
	t.Helper()
	mustBackup(t, root.MkdirAll(filepath.Dir(name), 0o700))
	mustBackup(t, root.WriteFile(name, data, 0o600))
}

func simulatedWorkspace(t *testing.T, dir string) *workspace {
	t.Helper()
	work, err := openWorkDirectory(dir)
	mustBackup(t, err)
	t.Cleanup(func() { mustBackup(t, work.Close()) })
	w, err := newWorkspace(work)
	mustBackup(t, err)
	t.Cleanup(func() { mustBackup(t, w.remove()) })
	return w
}

func TestManagedFilesSnapshotAndRestore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := managedTestStore(t, dir).DB()
	source := backupRoot(t, dir)
	backupExec(t, db, `INSERT INTO platforms (id, slug, name, installer_files, installer_urls)
		VALUES (1, 'p1', '合成平台', '[{"name":"下载名.zip","file":"installer-1.zip"}]',
		'[{"name":"外链","url":"https://example.invalid/app"}]')`)
	backupExec(t, db, `INSERT INTO users (id, username, user_source) VALUES (1, 'test', 'local')`)
	backupExec(t, db, `INSERT INTO subscriptions (id, slug, name, platform_id, current_version) VALUES (1, 'sub', '订阅', 1, 2)`)
	backupExec(t, db, `INSERT INTO rules (id, slug, name, current_version) VALUES (2, 'rules', '规则', 1)`)
	backupExec(t, db, `INSERT INTO custom_subscriptions (id, slug, user_id, platform_id, current_version) VALUES (3, 'custom', 1, 1, 1)`)
	backupExec(t, db, `INSERT INTO share_subscriptions (id, slug, name, current_version) VALUES (4, 'share', '分享', 1)`)
	backupExec(t, db, `INSERT INTO versions (owner_type, owner_id, version_no, file_path) VALUES
		('subscription', 1, 1, 'subscription/1/v1'), ('subscription', 1, 2, 'subscription/1/v2'),
		('rule', 2, 1, 'rule/2/v1'), ('custom', 3, 1, 'custom/3/v1'), ('share', 4, 1, 'share/4/v1')`)
	backupExec(t, db, `INSERT INTO system_config (key, value) VALUES ('site_icon_url', '/public/site/icon.png?v=7')`)
	icon := []byte("\x89PNG\r\n\x1a\nicon")
	content := map[string][]byte{
		"contents/subscription/1/v1": []byte("old"), "contents/subscription/1/v2": []byte("current"),
		"contents/rule/2/v1": []byte("rule"), "contents/custom/3/v1": []byte("custom"),
		"contents/share/4/v1": []byte("share"), "public/site/icon.png": icon,
		"public/installers/installer-1.zip": {0x50, 0x4b, 0, 0xff},
	}
	for path, data := range content {
		putManagedTestFile(t, source, path, data)
	}
	mustBackup(t, source.Symlink("v1", "contents/subscription/1/current"))
	putManagedTestFile(t, source, "contents/rule/2/v99", []byte("未引用版本"))
	putManagedTestFile(t, source, "public/site/icon.jpg", []byte("旧图标"))
	putManagedTestFile(t, source, "public/nested/deep/readme.txt", []byte("未声明"))
	mustBackup(t, source.Symlink("../live.db", "public/outside"))

	work := simulatedWorkspace(t, dir)
	backupExec(t, db, `VACUUM INTO ?`, filepath.Join(work.root.Name(), "app.db"))
	snapshot, err := sql.Open("sqlite", filepath.Join(work.root.Name(), "app.db")+"?mode=ro")
	mustBackup(t, err)
	defer snapshot.Close()
	manifest, err := ReadManagedFiles(ctx, snapshot)
	mustBackup(t, err)
	plan, err := manifest.inspectSource(ctx, source)
	mustBackup(t, err)
	if plan.excludedPublic != 3 {
		t.Fatalf("未声明公开文件：%d", plan.excludedPublic)
	}
	mustBackup(t, plan.fix(ctx, source, work))
	putManagedTestFile(t, source, "public/site/icon.png", []byte("源图标原地覆盖"))
	digests, err := plan.digests(ctx, work.root)
	mustBackup(t, err)
	if len(digests) != len(content) || !slices.IsSortedFunc(digests, func(a, b fileDigest) int {
		return strings.Compare(a.Path, b.Path)
	}) {
		t.Fatalf("清单文件数或排序错误：%v", digests)
	}
	for _, file := range digests {
		want := content[file.Path]
		sum := sha256.Sum256(want)
		if file.Size != int64(len(want)) || file.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("固定后的文件摘要不匹配：%+v", file)
		}
		info, err := work.root.Stat(file.Path)
		mustBackup(t, err)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("私有文件权限错误：%s", info.Mode())
		}
	}
	var raw string
	mustBackup(t, snapshot.QueryRow(`SELECT installer_files FROM platforms WHERE id = 1`).Scan(&raw))
	if !strings.Contains(raw, "下载名.zip") {
		t.Fatalf("平台安装包展示名未保留：%s", raw)
	}
	installers, err := platform.BackupInstallers(ctx, snapshot, 1)
	mustBackup(t, err)
	if len(installers) != 1 || installers[0].PlatformID != 1 {
		t.Fatalf("平台归属错误：%v", installers)
	}
	mustBackup(t, manifest.VerifyCandidate(ctx, work.root))
	putManagedTestFile(t, work.root, "public/site/extra.txt", []byte("未声明"))
	if err := manifest.VerifyCandidate(ctx, work.root); err == nil {
		t.Fatal("候选数据接受了未声明文件")
	}
	mustBackup(t, work.root.Remove("public/site/extra.txt"))
	mustBackup(t, manifest.RestoreCurrentLinks(ctx, work.root))
	for dir, want := range map[string]string{
		"subscription/1": "v2", "rule/2": "v1", "custom/3": "v1", "share/4": "v1",
	} {
		link, err := work.root.Readlink("contents/" + dir + "/current")
		mustBackup(t, err)
		if link != want {
			t.Fatalf("重建 %s 指针得到 %q，预期 %q", dir, link, want)
		}
	}
}

func TestManagedFilesRejectInvalidReferences(t *testing.T) {
	ctx := context.Background()
	db := managedTestStore(t, t.TempDir()).DB()
	backupExec(t, db, `INSERT INTO rules (id, slug, name) VALUES (1, 'rules', '规则')`)
	for _, tc := range []struct {
		name, sql, undo string
	}{
		{"版本路径别名", `INSERT INTO versions (owner_type, owner_id, version_no, file_path)
			VALUES ('rule', 1, 1, 'rule/1/./v1')`, `DELETE FROM versions`},
		{"版本归属缺失", `INSERT INTO versions (owner_type, owner_id, version_no, file_path)
			VALUES ('rule', 9, 1, 'rule/9/v1')`, `DELETE FROM versions`},
		{"当前指针缺失", `UPDATE rules SET current_version = 9`, `UPDATE rules SET current_version = 0`},
		{"图标路径别名", `INSERT INTO system_config (key, value)
			VALUES ('site_icon_url', '/public/site//icon.png?v=1')`, `DELETE FROM system_config WHERE key = 'site_icon_url'`},
		{"外部图标", `INSERT INTO system_config (key, value)
			VALUES ('site_icon_url', 'https://example.invalid/public/site/icon.png')`, `DELETE FROM system_config WHERE key = 'site_icon_url'`},
		{"危险安装包类型", `INSERT INTO platforms (slug, name, installer_files)
			VALUES ('p1', '平台', '[{"file":"installer-1.svg"}]')`, `DELETE FROM platforms`},
		{"重复安装包", `INSERT INTO platforms (slug, name, installer_files)
			VALUES ('p1', '平台', '[{"file":"installer-1.zip"}]'), ('p2', '平台', '[{"file":"installer-1.zip"}]')`, `DELETE FROM platforms`},
		{"损坏的安装包列表", `INSERT INTO platforms (slug, name, installer_files)
			VALUES ('p1', '平台', 'null')`, `DELETE FROM platforms`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backupExec(t, db, tc.sql)
			defer backupExec(t, db, tc.undo)
			if _, err := ReadManagedFiles(ctx, db); err == nil {
				t.Fatal("接受了无效的数据库引用")
			}
		})
	}
}

func TestManagedFilesRejectInvalidDiskEntries(t *testing.T) {
	const name = "public/site/icon.png"
	refs := ManagedFiles{references: []managedReference{{path: name, maxSize: 512, icon: true}}}
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *os.Root)
	}{
		{"引用缺失", func(t *testing.T, root *os.Root) {}},
		{"内容类型不符", func(t *testing.T, root *os.Root) {
			putManagedTestFile(t, root, name, []byte("<html>wrong</html>"))
		}},
		{"文件是目录", func(t *testing.T, root *os.Root) { mustBackup(t, root.MkdirAll(name, 0o700)) }},
		{"文件是符号链接", func(t *testing.T, root *os.Root) {
			putManagedTestFile(t, root, "public/site/other.png", []byte("\x89PNG\r\n\x1a\n"))
			mustBackup(t, root.Symlink("other.png", name))
		}},
		{"文件是硬链接", func(t *testing.T, root *os.Root) {
			putManagedTestFile(t, root, "public/site/other.png", []byte("\x89PNG\r\n\x1a\n"))
			mustBackup(t, root.Link("public/site/other.png", name))
		}},
		{"父目录是符号链接", func(t *testing.T, root *os.Root) {
			putManagedTestFile(t, root, "public/elsewhere/icon.png", []byte("\x89PNG\r\n\x1a\n"))
			mustBackup(t, root.Symlink("elsewhere", "public/site"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := backupRoot(t, t.TempDir())
			tc.prepare(t, root)
			if _, err := refs.inspectSource(context.Background(), root); err == nil {
				t.Fatal("导出接受了无效文件")
			}
			if err := refs.VerifyCandidate(context.Background(), root); err == nil {
				t.Fatal("恢复接受了无效文件")
			}
		})
	}
}

func TestManagedFilesLegacyIconRemediation(t *testing.T) {
	ctx := context.Background()
	for _, replace := range []bool{true, false} {
		name := "恢复默认图标"
		if replace {
			name = "替换站点图标"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			st := managedTestStore(t, dir)
			source := backupRoot(t, dir)
			const iconPath = "public/site/icon.png"
			backupExec(t, st.DB(), `INSERT INTO system_config (key, value) VALUES
				('site_icon_url', '/public/site/icon.png?v=7'), ('site_icon_version', '7')`)
			putManagedTestFile(t, source, iconPath, []byte("\xff\xd8\xff"))
			manifest, err := ReadManagedFiles(ctx, st.DB())
			mustBackup(t, err)
			if _, err := manifest.inspectSource(ctx, source); !errors.Is(err, config.ErrSiteIconTypeMismatch) ||
				!strings.Contains(err.Error(), "替换站点图标或恢复默认图标") {
				t.Fatalf("旧图标应阻止导出并提供处理方法，得到 %v", err)
			}
			if err := manifest.VerifyCandidate(ctx, source); !errors.Is(err, config.ErrSiteIconTypeMismatch) {
				t.Fatalf("候选校验应拒绝同一图标，得到 %v", err)
			}

			logger := slog.Default()
			cfg := config.NewService(st, logger)
			admin := config.NewAdminService(cfg, st, nil, dir, "prod", logger, nil)
			if replace {
				mustBackup(t, admin.SaveSiteInfo(ctx, "测试站点", strings.NewReader("\x89PNG\r\n\x1a\n"), "icon.png"))
			} else {
				mustBackup(t, admin.DeleteSiteIcon(ctx))
			}
			manifest, err = ReadManagedFiles(ctx, st.DB())
			mustBackup(t, err)
			plan, err := manifest.inspectSource(ctx, source)
			mustBackup(t, err)
			wantFiles := 0
			if replace {
				wantFiles = 1
			}
			if len(plan.files) != wantFiles {
				t.Fatalf("修正后的受管图标数量为 %d，预期 %d", len(plan.files), wantFiles)
			}
			mustBackup(t, manifest.VerifyCandidate(ctx, source))
		})
	}
}

func TestManagedFilesMaximumInstallerAndMultipleFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	source := backupRoot(t, dir)
	mustBackup(t, source.MkdirAll("public/installers", 0o700))
	var refs ManagedFiles
	for i, size := range []int64{platform.MaxInstallerSize, platform.MaxInstallerSize, 64 << 20} {
		name := "public/installers/installer-" + strconv.Itoa(i+1) + ".zip"
		file, err := source.Create(name)
		mustBackup(t, err)
		mustBackup(t, file.Truncate(size))
		_, err = file.WriteAt([]byte{byte(i + 1)}, size-1)
		mustBackup(t, err)
		mustBackup(t, file.Close())
		refs.references = append(refs.references, managedReference{path: name, maxSize: platform.MaxInstallerSize})
	}
	plan, err := refs.inspectSource(ctx, source)
	mustBackup(t, err)
	if plan.total != 664<<20 {
		t.Fatalf("固定预算为 %d，预期 664 MiB", plan.total)
	}
	work := simulatedWorkspace(t, dir)
	mustBackup(t, plan.fix(ctx, source, work))
	original, err := plan.digests(ctx, source)
	mustBackup(t, err)
	copied, err := plan.digests(ctx, work.root)
	mustBackup(t, err)
	if !reflect.DeepEqual(original, copied) || copied[0].Size != platform.MaxInstallerSize {
		t.Fatal("大文件固定后的字节或大小发生变化")
	}
	oversize, err := source.OpenFile(refs.references[0].path, os.O_WRONLY, 0)
	mustBackup(t, err)
	mustBackup(t, oversize.Truncate(platform.MaxInstallerSize+1))
	mustBackup(t, oversize.Close())
	if _, err := refs.inspectSource(ctx, source); err == nil {
		t.Fatal("接受了超过 300 MiB 的安装包")
	}
}

func TestManagedFilesInterruptedCopyCleansOnlyCurrentWorkspace(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	source := backupRoot(t, dir)
	putManagedTestFile(t, source, "contents/rule/1/v1", []byte("first"))
	putManagedTestFile(t, source, "contents/rule/1/v2", []byte("second"))
	refs := ManagedFiles{references: []managedReference{
		{path: "contents/rule/1/v1", maxSize: 50}, {path: "contents/rule/1/v2", maxSize: 50},
	}}
	plan, err := refs.inspectSource(ctx, source)
	mustBackup(t, err)
	current := simulatedWorkspace(t, dir)
	other := simulatedWorkspace(t, dir)
	putManagedTestFile(t, other.root, "keep", []byte("另一作业"))
	archive, err := openArchiveDirectory(dir, "")
	mustBackup(t, err)
	defer archive.Close()
	putManagedTestFile(t, archive, "published", []byte("已发布"))
	mustBackup(t, source.Remove("contents/rule/1/v2"))
	if err := plan.fix(ctx, source, current); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("预期第二个文件中断固定，得到 %v", err)
	}
	if _, err := current.parent.Lstat(current.name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("作业残留：%v", err)
	}
	_, err = other.root.Stat("keep")
	mustBackup(t, err)
	_, err = archive.Stat("published")
	mustBackup(t, err)
	_, err = source.Stat("contents/rule/1/v1")
	mustBackup(t, err)
}

func TestArchivePathAndCopyLimits(t *testing.T) {
	for _, name := range []string{".", "/", "a//b", "a/./b", "a/../b", "a/b/", "a\\b",
		"C:/b", "a/\x00b", "a/\xff", "a/" + strings.Repeat("中", 86), strings.Repeat(strings.Repeat("x", 255)+"/", 5) + "x"} {
		if validArchivePath(name) {
			t.Errorf("接受了路径别名或超限路径 %q", name)
		}
	}
	if !validArchivePath("contents/share/1/v5") || !validArchivePath("public/站点/image.png") {
		t.Fatal("拒绝合法嵌套路径")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := copyExact(ctx, io.Discard, strings.NewReader("123"), 3, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("未处理取消：%v", err)
	}
	if err := copyExact(context.Background(), io.Discard, strings.NewReader("123"), 2, nil); err == nil {
		t.Fatal("接受超出预期的字节")
	}
	if err := copyExact(context.Background(), io.Discard, strings.NewReader("12"), 3, nil); err == nil {
		t.Fatal("接受短读")
	}
}

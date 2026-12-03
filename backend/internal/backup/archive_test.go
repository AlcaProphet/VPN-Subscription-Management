package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

const archiveTestPassword = "synthetic-archive-password"

func TestArchiveRoundTrip(t *testing.T) {
	st, svc, dir := newTestBackup(t)
	ctx := t.Context()
	key := [32]byte{0, 0xff, 0xfe, 0x80, 2, 13, 0}
	_, err := st.DB().Exec(`INSERT INTO system_config (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, config.KeySigningKey, string(key[:]))
	mustBackup(t, err)
	const installer = "版本安装包.bin"
	mustBackup(t, addArchiveInstaller(t, st, dir, installer, strings.NewReader("合成安装包"), int64(len("合成安装包"))))

	var previous []fileDigest
	for _, envelope := range []Envelope{PlainGzip, AgeV1} {
		t.Run(string(envelope), func(t *testing.T) {
			var manifest Manifest
			var archive []byte
			var temporary string
			mustBackup(t, svc.WithArchive(ctx, Maintenance, "", "v4.1.8-test", envelope, archiveTestPassword,
				func(_ context.Context, m Manifest, name string) error {
					manifest, temporary = m, name
					info, err := os.Stat(name)
					mustBackup(t, err)
					if info.Mode().Perm() != 0o600 || filepath.Ext(name) != ".vpnbackup" {
						t.Fatal("临时归档权限或后缀错误")
					}
					archive, err = os.ReadFile(name)
					return err
				}))
			if _, err := os.Stat(temporary); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("回调后临时文件应清理: %v", err)
			}
			if envelope == AgeV1 {
				if !bytes.HasPrefix(archive, []byte(ageIntro)) ||
					!strings.HasSuffix(strings.SplitN(string(archive), "\n", 3)[1], " 18") {
					t.Fatal("导出未使用标准 age v1 scrypt 或默认工作因子")
				}
				identity, err := age.NewScryptIdentity(archiveTestPassword)
				mustBackup(t, err)
				identity.SetMaxWorkFactor(ageWorkFactor)
				plain, err := age.Decrypt(bytes.NewReader(archive), identity)
				mustBackup(t, err)
				gz, err := gzip.NewReader(plain)
				mustBackup(t, err)
				_, err = io.Copy(io.Discard, gz)
				mustBackup(t, errors.Join(err, gz.Close()))
			}
			candidate, err := svc.ExtractArchive(ctx, &archiveFragment{r: bytes.NewReader(archive), size: 29}, archiveTestPassword)
			mustBackup(t, err)
			defer func() { mustBackup(t, candidate.Close()) }()
			m := candidate.Manifest
			if !reflect.DeepEqual(m, manifest) || m.SourceMode != "prod" || m.SchemaVersion != 5 ||
				m.SnapshotAt.IsZero() || m.SnapshotAt.Location() != time.UTC || len(m.Files) != 4 {
				t.Fatalf("清单往返不一致: %+v", m)
			}
			for _, want := range m.Files {
				got, err := digestFile(ctx, candidate.Root(), want.Path, want.Size)
				mustBackup(t, err)
				if got != want {
					t.Fatalf("摘要往返不一致: %s", want.Path)
				}
			}
			if previous != nil && !reflect.DeepEqual(previous, m.Files) {
				t.Fatal("两种封装的 SQLite 和受管文件摘要不同")
			}
			previous = m.Files
			db, err := store.OpenReadOnly(filepath.Join(candidate.Root().Name(), "app.db"))
			mustBackup(t, err)
			defer func() { mustBackup(t, db.Close()) }()
			var got []byte
			mustBackup(t, db.QueryRow(`SELECT value FROM system_config WHERE key = ?`, config.KeySigningKey).Scan(&got))
			if !bytes.Equal(got, key[:]) {
				t.Fatal("原密钥字节发生变化")
			}
			managed, err := ReadManagedFiles(ctx, db)
			mustBackup(t, err)
			mustBackup(t, managed.VerifyCandidate(ctx, candidate.Root()))
			if _, err := candidate.Root().Lstat("contents/subscription/1/current"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("归档出现业务链接")
			}
		})
	}
	assertArchiveDirectoryEmpty(t, filepath.Join(dir, workDirectory))
	assertArchiveDirectoryEmpty(t, filepath.Join(dir, archiveDirectory))
}

func TestArchiveRejectsInvalidLayerEnds(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(nil, dir, "prod", nil)
	m, entries := archiveFixture(PlainGzip)
	raw := fixtureTar(t, m, entries)
	good := fixtureGzip(t, raw, nil)
	crc := bytes.Clone(good)
	crc[len(crc)-8] ^= 1
	withAge, ageEntries := archiveFixture(AgeV1)
	ageRaw := fixtureGzip(t, fixtureTar(t, withAge, ageEntries), nil)
	encrypted := fixtureAge(t, ageRaw, 4)
	ageMAC := bytes.Clone(encrypted)
	ageMAC[len(ageMAC)-1] ^= 1
	full := fixtureGzip(t, fixtureTar(t, withAge, ageEntries), make([]byte, (64<<10)-len(ageRaw)-2))
	if len(full) != 64<<10 {
		t.Fatal("age 测试样本未对齐到完整的终块")
	}
	fullAge := fixtureAge(t, full, 4)
	for _, tc := range []struct {
		name, password string
		data           []byte
		want           error
	}{
		{name: "无两个 tar 零块", data: fixtureGzip(t, raw[:len(raw)-2*tarBlock], nil), want: ErrArchiveInvalid},
		{name: "只剩一个 tar 零块", data: fixtureGzip(t, raw[:len(raw)-tarBlock], nil), want: ErrArchiveInvalid},
		{name: "tar 终块后有数据", data: fixtureGzip(t, append(bytes.Clone(raw), 0), nil), want: ErrArchiveInvalid},
		{name: "gzip 校验和错误", data: crc, want: ErrArchiveInvalid},
		{name: "gzip 截断", data: good[:len(good)-1], want: ErrArchiveInvalid},
		{name: "gzip 第二个成员", data: append(bytes.Clone(good), good...), want: ErrArchiveInvalid},
		{name: "gzip 外尾随", data: append(bytes.Clone(good), 0), want: ErrArchiveInvalid},
		{name: "age 密码不正确", data: encrypted, password: "wrong", want: ErrArchiveInvalid},
		{name: "age 终块缺失", data: encrypted[:len(encrypted)-17], password: archiveTestPassword, want: ErrArchiveInvalid},
		{name: "age 终块认证失败", data: ageMAC, password: archiveTestPassword, want: ErrArchiveInvalid},
		{name: "age 短终块后尾随", data: append(bytes.Clone(encrypted), 0), password: archiveTestPassword, want: ErrArchiveInvalid},
		{name: "age 完整终块后尾随", data: append(bytes.Clone(fullAge), 0), password: archiveTestPassword, want: ErrArchiveInvalid},
		{name: "age 明文 gzip 外尾随", data: fixtureAge(t, append(bytes.Clone(ageRaw), 0), 4), password: archiveTestPassword, want: ErrArchiveInvalid},
		{name: "age 外层和清单不一致", data: fixtureAge(t, good, 4), password: archiveTestPassword, want: ErrArchiveInvalid},
		{name: "gzip 外层和清单不一致", data: ageRaw, want: ErrArchiveInvalid},
		{name: "age 工作因子越界", data: bytes.Replace(encrypted, []byte(" 4\n"), []byte(" 19\n"), 1), password: archiveTestPassword, want: ErrArchiveInvalid},
		{name: "age 头越界", data: []byte(ageIntro + strings.Repeat("X\n", maxAgeHeader)), password: archiveTestPassword, want: ErrArchiveLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertArchiveRejected(t, svc, bytes.NewReader(tc.data), tc.password, tc.want)
		})
	}
	for _, data := range [][]byte{good, encrypted, fullAge} {
		candidate, err := svc.ExtractArchive(t.Context(), bytes.NewReader(data), archiveTestPassword)
		mustBackup(t, err)
		mustBackup(t, candidate.Close())
	}
}

func TestArchiveRejectsInvalidManifestAndEntries(t *testing.T) {
	svc := NewService(nil, t.TempDir(), "prod", nil)
	m, entries := archiveFixture(PlainGzip)
	valid, err := json.Marshal(m)
	mustBackup(t, err)
	mutate := func(old, replacement string) []byte { return bytes.Replace(valid, []byte(old), []byte(replacement), 1) }
	for _, tc := range []struct {
		name string
		raw  []byte
		want error
	}{
		{"重复清单字段", mutate(`"format_version":1`, `"format_version":1,"format_version":1`), ErrArchiveInvalid},
		{"重复文件字段", mutate(`"size":2`, `"size":2,"size":2`), ErrArchiveInvalid},
		{"大小缺项", mutate(`"size":2,`, ``), ErrArchiveInvalid},
		{"null", mutate(`"size":2`, `"size":null`), ErrArchiveInvalid},
		{"错误类型", mutate(`"size":2`, `"size":"2"`), ErrArchiveInvalid},
		{"未知字段", mutate(`"source_mode"`, `"Source_Mode"`), ErrArchiveInvalid},
		{"尾随清单数据", append(bytes.Clone(valid), []byte(`{}`)...), ErrArchiveInvalid},
		{"UTC 表示", mutate(`05:20:00Z`, `05:20:00+00:00`), ErrArchiveInvalid},
		{"未来版本", mutate(`"format_version":1`, `"format_version":2`), ErrArchiveVersion},
		{"非 Production", mutate(`"source_mode":"prod"`, `"source_mode":"dev"`), ErrMode},
		{"SQLite 文件超限", mutate(`"size":2`, `"size":1073741825`), ErrDatabaseLimit},
		{"有效展开超限", mutate(`"size":3`, `"size":2147483648`), ErrExpandedLimit},
		{"非法摘要", mutate(m.Files[0].SHA256, strings.ToUpper(m.Files[0].SHA256)), ErrArchiveInvalid},
		{"摘要不一致", mutate(m.Files[0].SHA256, strings.Repeat("0", 64)), ErrArchiveInvalid},
		{"清单声明重复路径", mutate(`"contents/item"`, `"app.db"`), ErrArchiveInvalid},
		{"非法公开路径", mutate(`"contents/item"`, `"public/other"`), ErrArchiveInvalid},
		{"路径遍历", mutate(`"contents/item"`, `"contents/../item"`), ErrArchiveInvalid},
		{"路径空段", mutate(`"contents/item"`, `"contents//item"`), ErrArchiveInvalid},
		{"路径反斜杠", mutate(`"contents/item"`, `"contents/it\\em"`), ErrArchiveInvalid},
		{"路径非 UTF-8", mutate(`"contents/item"`, "\"contents/\xff\""), ErrArchiveInvalid},
		{"路径段超限", mutate(`"contents/item"`, `"contents/`+strings.Repeat("x", maxPathSegment+1)+`"`), ErrArchiveInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertArchiveRejected(t, svc, bytes.NewReader(fixtureGzip(t, fixtureRawTar(t, tc.raw, entries), nil)), "", tc.want)
		})
	}

	for _, tc := range []struct {
		name    string
		entries []archiveFixtureEntry
	}{
		{"缺失声明文件", entries[:1]},
		{"重复 tar 路径", []archiveFixtureEntry{entries[0], entries[0]}},
		{"额外 tar 文件", append(append([]archiveFixtureEntry(nil), entries...), entries[1])},
		{"乱序 tar 文件", []archiveFixtureEntry{entries[1], entries[0]}},
		{"链接", []archiveFixtureEntry{entries[0], {header: tar.Header{Name: "contents/item", Typeflag: tar.TypeSymlink, Linkname: "app.db"}}}},
		{"硬链接", []archiveFixtureEntry{entries[0], {header: tar.Header{Name: "contents/item", Typeflag: tar.TypeLink, Linkname: "app.db"}}}},
		{"FIFO", []archiveFixtureEntry{entries[0], {header: tar.Header{Name: "contents/item", Typeflag: tar.TypeFifo}}}},
		{"目录条目", []archiveFixtureEntry{entries[0], {header: tar.Header{Name: "contents/item", Typeflag: tar.TypeDir}}}},
		{"超出声明字节数", []archiveFixtureEntry{entries[0], fixtureFile("contents/item", "extra")}},
		{"声明之外的 PAX 字段", []archiveFixtureEntry{entries[0], {header: tar.Header{Name: "contents/item", Size: 3, PAXRecords: map[string]string{"SCHILY.xattr.test": "x"}}, data: "abc"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertArchiveRejected(t, svc, bytes.NewReader(fixtureGzip(t, fixtureTar(t, m, tc.entries), nil)), "", ErrArchiveInvalid)
		})
	}
	oversizedPAX := entries[1]
	oversizedPAX.header.PAXRecords = map[string]string{"comment": strings.Repeat("x", maxPAXEntry)}
	assertArchiveRejected(t, svc, bytes.NewReader(fixtureGzip(t, fixtureTar(t, m, []archiveFixtureEntry{entries[0], oversizedPAX}), nil)), "", ErrArchiveLimit)
	conflict := fixtureFile("contents/item/subfile", "file")
	m.Files = append(m.Files, fixtureDigest(conflict))
	assertArchiveRejected(t, svc, bytes.NewReader(fixtureGzip(t, fixtureTar(t, m, append(entries, conflict)), nil)), "", ErrArchiveInvalid)
	assertArchiveRejected(t, svc, bytes.NewReader(fixtureGzip(t, fixtureRawTar(t, nil, entries), nil)), "", ErrArchiveLegacy)
	assertArchiveRejected(t, svc, bytes.NewReader(fixtureGzip(t, fixtureRawTar(t, make([]byte, maxManifest+1), nil), nil)), "", ErrArchiveLimit)
}

func TestArchiveLimitsAndScryptSlot(t *testing.T) {
	var b tarBudget
	mustBackup(t, b.add(maxManifest, 0, true))
	for range maxPAXBytes / maxPAXEntry {
		mustBackup(t, b.add(1, maxPAXEntry, false))
	}
	if !errors.Is(b.add(0, 1, false), ErrArchiveLimit) ||
		!errors.Is((&tarBudget{}).add(0, maxPAXEntry+1, false), ErrArchiveLimit) ||
		!errors.Is((&tarBudget{logical: maxArchiveFiles}).add(0, 0, false), ErrArchiveLimit) ||
		!errors.Is((&tarBudget{headers: maxTarHeaders}).add(0, 0, false), ErrArchiveLimit) ||
		!errors.Is((&tarBudget{overhead: maxArchiveOverhead}).add(0, 0, false), ErrArchiveLimit) {
		t.Fatal("tar 独立预算未生效")
	}
	for _, in := range []struct {
		data string
		want error
	}{{"ab", nil}, {"abc", ErrArchiveLimit}} {
		limited := &archiveInput{ctx: t.Context(), src: strings.NewReader(in.data), remaining: 2}
		data, err := io.ReadAll(limited)
		if string(data) != "ab" || !errors.Is(err, in.want) {
			t.Fatalf("文件上限边界错误: %q %v", data, err)
		}
	}
	out := &archiveOutput{ctx: t.Context(), out: io.Discard, remaining: 2, check: func(uint64) error { return nil }}
	_, err := out.Write([]byte("ab"))
	mustBackup(t, err)
	if _, err := out.Write([]byte("c")); !errors.Is(err, ErrArchiveLimit) {
		t.Fatal("导出超过原始文件上限")
	}
	svc := NewService(nil, t.TempDir(), "prod", nil)
	held, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- svc.withScrypt(t.Context(), func() error { close(held); <-release; return nil })
	}()
	<-held
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	err = svc.withScrypt(ctx, func() error { t.Error("第二次 scrypt 提前执行"); return nil })
	cancel()
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("scrypt 等待不可取消: %v", err)
	}
	mustBackup(t, <-finished)
	mustBackup(t, svc.withScrypt(t.Context(), func() error { return nil }))
}

func TestArchiveSlowStreamAndDisconnect(t *testing.T) {
	svc := NewService(nil, t.TempDir(), "prod", nil)
	m, entries := archiveFixture(PlainGzip)
	archive := fixtureGzip(t, fixtureTar(t, m, entries), nil)
	slow := &archiveFragment{r: bytes.NewReader(archive), size: 5, delay: time.Millisecond}
	candidate, err := svc.ExtractArchive(t.Context(), slow, "")
	mustBackup(t, err)
	mustBackup(t, candidate.Close())
	mustBackup(t, candidate.Close())
	disconnected := errors.New("合成断流中的私密信息")
	for _, n := range []int{len(archive) / 2, len(archive)} {
		reader := io.MultiReader(bytes.NewReader(archive[:n]), archiveReadFunc(func([]byte) (int, error) {
			return 0, disconnected
		}))
		assertArchiveRejected(t, svc, reader, "", ErrArchiveInvalid)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := io.MultiReader(bytes.NewReader(archive), archiveReadFunc(func([]byte) (int, error) {
		cancel()
		return 0, ctx.Err()
	}))
	candidate, err = svc.ExtractArchive(ctx, reader, "")
	if candidate != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("读取结束前取消没有清理候选: %v", err)
	}
	assertArchiveDirectoryEmpty(t, filepath.Join(svc.dataDir, workDirectory))
}

func TestArchiveSpaceDropsAfterWrites(t *testing.T) {
	st, svc, dir := newTestBackup(t)
	mustBackup(t, addArchiveInstaller(t, st, dir, "capacity.bin", rand.Reader, 12<<20))
	archiveDir := t.TempDir()
	mustBackup(t, os.Chmod(archiveDir, 0o700))
	published := filepath.Join(archiveDir, "previous.vpnbackup")
	mustBackup(t, os.WriteFile(published, []byte("旧备份"), 0o600))
	var checks int
	svc.archiveSpace = func(business, archive *os.Root, need spaceNeed) error {
		mustBackup(t, checkSpace(business, archive, need))
		if need.artifact > 0 {
			checks++
		}
		if checks == 2 {
			info, err := archive.Stat(archiveTempName)
			mustBackup(t, err)
			if info.Size() == 0 {
				t.Fatal("预期在临时归档开始落盘后触发空间不足")
			}
			return &spaceError{volume: "归档"}
		}
		return nil
	}
	consume := func(context.Context, Manifest, string) error {
		t.Error("失败归档进入发布回调")
		return nil
	}
	err := svc.WithArchive(t.Context(), Online, archiveDir, "synthetic", PlainGzip, "", consume)
	var space *spaceError
	if !errors.As(err, &space) || space.volume != "归档" {
		t.Fatalf("预期归档卷容量错误: %v", err)
	}
	svc.archiveSpace = checkSpace
	var archiveFile []byte
	var remaining uint64
	mustBackup(t, svc.WithArchive(t.Context(), Online, archiveDir, "synthetic", PlainGzip, "",
		func(_ context.Context, manifest Manifest, file string) error {
			for _, entry := range manifest.Files {
				if entry.Path >= "public/installers/capacity.bin" {
					remaining += uint64(entry.Size)
				}
			}
			var err error
			archiveFile, err = os.ReadFile(file)
			return err
		}))
	drop := &spaceError{volume: "业务"}
	svc.archiveSpace = func(business, archive *os.Root, need spaceNeed) error {
		info, err := business.Stat("public/installers/capacity.bin")
		if err == nil && info.Size() >= copyCheckBytes {
			if need.expanded != remaining-copyCheckBytes {
				t.Fatalf("展开后续预算错误: %d", need.expanded)
			}
			return drop
		}
		return checkSpace(business, archive, need)
	}
	assertArchiveRejected(t, svc, bytes.NewReader(archiveFile), "", drop)
	svc.archiveSpace = checkSpace
	candidate, err := svc.ExtractArchive(t.Context(), bytes.NewReader(archiveFile), "")
	mustBackup(t, err)
	mustBackup(t, candidate.Close())
	previous, err := os.ReadFile(published)
	mustBackup(t, err)
	files, err := os.ReadDir(archiveDir)
	mustBackup(t, err)
	if string(previous) != "旧备份" || len(files) != 1 {
		t.Fatalf("旧产物变化或临时文件残留: %v", files)
	}
	info, err := os.Stat(filepath.Join(dir, "public/installers/capacity.bin"))
	mustBackup(t, err)
	if info.Size() != 12<<20 {
		t.Fatal("原业务文件发生变化")
	}
}

func TestArchiveCloseAndSyncFailures(t *testing.T) {
	fail := errors.New("合成写入故障")
	err := writeGzipTar(io.Discard, func(tw *tar.Writer) error { return tw.WriteHeader(archiveTarHeader("app.db", 1)) })
	if err == nil || !strings.Contains(err.Error(), "missed writing") {
		t.Fatalf("tar 关闭错误未传播: %v", err)
	}
	var gzBytes bytes.Buffer
	writeTinyTar := func(tw *tar.Writer) error {
		if err := tw.WriteHeader(archiveTarHeader("app.db", 1)); err != nil {
			return err
		}
		_, err := tw.Write([]byte("x"))
		return err
	}
	mustBackup(t, writeGzipTar(&gzBytes, writeTinyTar))
	w := &boundedArchiveTestWriter{remaining: gzBytes.Len() - 8, failure: fail}
	if err := writeGzipTar(w, writeTinyTar); !errors.Is(err, fail) {
		t.Fatalf("gzip 校验尾部写失败未传播: %v", err)
	}
	svc := NewService(nil, t.TempDir(), "prod", nil)
	canWrite := true
	err = svc.encodeArchive(t.Context(), archiveWriteFunc(func(p []byte) (int, error) {
		if !canWrite {
			return 0, fail
		}
		return len(p), nil
	}), AgeV1, archiveTestPassword, func(tw *tar.Writer) error {
		canWrite = false // 极小 gzip 载荷只在 age Close 时写出加密终块。
		return writeTinyTar(tw)
	})
	if !errors.Is(err, fail) {
		t.Fatalf("age 关闭错误未传播: %v", err)
	}
	for _, tc := range []struct {
		name         string
		encode       error
		syncErr      error
		closeErr     error
		wantOrdering string
	}{
		{"写入失败后只关闭", fail, nil, nil, "encode,close"},
		{"同步失败后关闭", nil, fail, nil, "encode,check,sync,close"},
		{"关闭失败", nil, nil, fail, "encode,check,sync,close"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := archiveSyncTestFile{syncErr: tc.syncErr, closeErr: tc.closeErr}
			err := finishArchiveFile(&f, func() error { f.calls = append(f.calls, "encode"); return tc.encode },
				func() error { f.calls = append(f.calls, "check"); return nil })
			if !errors.Is(err, fail) || strings.Join(f.calls, ",") != tc.wantOrdering {
				t.Fatalf("失败传播或关闭顺序错误: %v %v", err, f.calls)
			}
		})
	}
}

type archiveReadFunc func([]byte) (int, error)

func (f archiveReadFunc) Read(p []byte) (int, error) { return f(p) }

type archiveWriteFunc func([]byte) (int, error)

func (f archiveWriteFunc) Write(p []byte) (int, error) { return f(p) }

type boundedArchiveTestWriter struct {
	remaining int
	failure   error
}

func (w *boundedArchiveTestWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, w.failure
	}
	w.remaining -= len(p)
	return len(p), nil
}

type archiveSyncTestFile struct {
	syncErr, closeErr error
	calls             []string
}

func (f *archiveSyncTestFile) Sync() error {
	f.calls = append(f.calls, "sync")
	return f.syncErr
}

func (f *archiveSyncTestFile) Close() error {
	f.calls = append(f.calls, "close")
	return f.closeErr
}

type archiveFixtureEntry struct {
	header tar.Header
	data   string
}

func fixtureFile(path, data string) archiveFixtureEntry {
	return archiveFixtureEntry{header: *archiveTarHeader(path, int64(len(data))), data: data}
}

func fixtureDigest(entry archiveFixtureEntry) fileDigest {
	sum := sha256.Sum256([]byte(entry.data))
	return fileDigest{Path: entry.header.Name, Size: int64(len(entry.data)), SHA256: hex.EncodeToString(sum[:])}
}

func archiveFixture(envelope Envelope) (Manifest, []archiveFixtureEntry) {
	entries := []archiveFixtureEntry{fixtureFile("app.db", "db"), fixtureFile("contents/item", "abc")}
	return Manifest{FormatVersion: archiveVersion, Envelope: envelope, SourceMode: "prod", AppVersion: "synthetic",
		SchemaVersion: 5, SnapshotAt: time.Date(2026, 12, 3, 5, 20, 0, 0, time.UTC),
		Files: []fileDigest{fixtureDigest(entries[0]), fixtureDigest(entries[1])}}, entries
}

func fixtureTar(t *testing.T, manifest Manifest, entries []archiveFixtureEntry) []byte {
	t.Helper()
	encoded, err := json.Marshal(manifest)
	mustBackup(t, err)
	return fixtureRawTar(t, encoded, entries)
}

func fixtureRawTar(t *testing.T, manifest []byte, entries []archiveFixtureEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	if manifest != nil {
		mustBackup(t, w.WriteHeader(archiveTarHeader(manifestName, int64(len(manifest)))))
		_, err := w.Write(manifest)
		mustBackup(t, err)
	}
	for _, entry := range entries {
		mustBackup(t, w.WriteHeader(&entry.header))
		_, err := io.WriteString(w, entry.data)
		mustBackup(t, err)
	}
	mustBackup(t, w.Close())
	return buf.Bytes()
}

func fixtureGzip(t *testing.T, data, extra []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Extra = extra
	_, err := w.Write(data)
	mustBackup(t, err)
	mustBackup(t, w.Close())
	return buf.Bytes()
}

func fixtureAge(t *testing.T, data []byte, workFactor int) []byte {
	t.Helper()
	recipient, err := age.NewScryptRecipient(archiveTestPassword)
	mustBackup(t, err)
	recipient.SetWorkFactor(workFactor)
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, recipient)
	mustBackup(t, err)
	_, err = w.Write(data)
	mustBackup(t, err)
	mustBackup(t, w.Close())
	return buf.Bytes()
}

type archiveFragment struct {
	r     io.Reader
	size  int
	delay time.Duration
}

func (r *archiveFragment) Read(p []byte) (int, error) {
	if r.delay != 0 {
		time.Sleep(r.delay)
	}
	return r.r.Read(p[:min(len(p), r.size)])
}

func assertArchiveRejected(t *testing.T, svc *Service, source io.Reader, password string, want error) {
	t.Helper()
	candidate, err := svc.ExtractArchive(t.Context(), source, password)
	if candidate != nil {
		mustBackup(t, candidate.Close())
		t.Fatal("失败输入返回了候选")
	}
	if !errors.Is(err, want) {
		t.Fatalf("预期 %v，实际 %v", want, err)
	}
	assertArchiveDirectoryEmpty(t, filepath.Join(svc.dataDir, workDirectory))
}

func assertArchiveDirectoryEmpty(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	mustBackup(t, err)
	if len(files) != 0 {
		t.Fatalf("私有目录残留: %v", files)
	}
}

func addArchiveInstaller(t *testing.T, st *store.Store, dir, name string, data io.Reader, size int64) error {
	t.Helper()
	entries, err := json.Marshal([]map[string]string{{"file": name, "name": "合成安装包"}})
	mustBackup(t, err)
	_, err = st.DB().Exec(`UPDATE platforms SET installer_files = ? WHERE id = 1`, string(entries))
	mustBackup(t, err)
	parent := filepath.Join(dir, "public", "installers")
	mustBackup(t, os.MkdirAll(parent, 0o700))
	f, err := os.Create(filepath.Join(parent, name))
	mustBackup(t, err)
	_, err = io.CopyN(f, data, size)
	return errors.Join(err, f.Close())
}

func TestArchiveLargeStream(t *testing.T) {
	mode := os.Getenv("VPN_SUB_TEST_LARGE_ARCHIVE")
	if mode == "" {
		t.Skip("独立进程 RSS 实测使用 VPN_SUB_TEST_LARGE_ARCHIVE=gzip 或 age-v1")
	}
	st, svc, dir := newTestBackup(t)
	const size = 300 << 20
	h := sha256.New()
	mustBackup(t, addArchiveInstaller(t, st, dir, "large.bin", io.TeeReader(rand.Reader, h), size))
	want := hex.EncodeToString(h.Sum(nil))
	mustBackup(t, svc.WithArchive(t.Context(), Online, "", "synthetic", Envelope(mode), archiveTestPassword,
		func(ctx context.Context, m Manifest, file string) error {
			f, err := os.Open(file)
			mustBackup(t, err)
			defer func() { mustBackup(t, f.Close()) }()
			info, err := f.Stat()
			mustBackup(t, err)
			if info.Size() <= size {
				t.Fatal("不可压缩流体积异常")
			}
			candidate, err := svc.ExtractArchive(ctx, &archiveFragment{r: f, size: 8191}, archiveTestPassword)
			mustBackup(t, err)
			defer func() { mustBackup(t, candidate.Close()) }()
			got, err := digestFile(ctx, candidate.Root(), "public/installers/large.bin", size)
			mustBackup(t, err)
			if got.SHA256 != want || !reflect.DeepEqual(candidate.Manifest, m) {
				t.Fatal("大文件内容往返不一致")
			}
			t.Logf("%s 归档 %d 字节，安装包 %d 字节", mode, info.Size(), size)
			return nil
		}))
	assertArchiveDirectoryEmpty(t, filepath.Join(dir, workDirectory))
}

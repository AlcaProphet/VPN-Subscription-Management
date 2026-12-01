package providertraffic

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"vpn-sub/internal/config"
	"vpn-sub/internal/log"
	"vpn-sub/internal/store"
	"vpn-sub/migrations"
)

func TestDisplayOrderSurvivesUpgradeRebindAndSnapshot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(dir, "traffic.db")
	if err != nil {
		t.Fatal(err)
	}
	closeStore := func(st *store.Store) {
		t.Cleanup(func() {
			if err := st.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	closeStore(st)
	names, err := fs.Glob(migrations.FS, "000[1-4]_*.sql")
	if err != nil {
		t.Fatal(err)
	}
	oldMigrations := fstest.MapFS{}
	for _, name := range names {
		data, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		oldMigrations[name] = &fstest.MapFile{Data: data}
	}
	if err := st.Migrate(ctx, oldMigrations); err != nil {
		t.Fatal(err)
	}
	lg := log.New("error", "console")
	cfg := config.NewService(st, lg)
	if err := cfg.Set(ctx, config.KeyConfigured, "true"); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := st.DB().ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO provider_traffic_settings (id, enabled, home_enabled, interval_minutes) VALUES (1, 1, 1, 41)`)
	ciphertexts := make(map[string]string)
	for _, id := range []string{"acct-a", "acct-z-free", "acct-b", "acct-y-free", "kiwi-z", "kiwi-a"} {
		ciphertext, err := cfg.EncryptSensitive(ctx, "synthetic-"+id)
		if err != nil {
			t.Fatal(err)
		}
		ciphertexts[id] = ciphertext
	}
	exec(`INSERT INTO provider_traffic_accounts
		(id, provider, name, legacy, credential_ciphertext, credential_revision, edit_revision)
		VALUES ('acct-a', 'vps', 'A', 0, ?, 'cr-a', 'ae-a'),
			('acct-z-free', 'vps', 'Z', 0, ?, 'cr-z', 'ae-z'),
			('acct-b', 'vps', 'B', 0, ?, 'cr-b', 'ae-b'),
			('acct-y-free', 'vps', 'Y', 0, ?, 'cr-y', 'ae-y'),
			('vps-legacy', 'vps', '旧账号', 1, NULL, NULL, 'ae-legacy')`,
		ciphertexts["acct-a"], ciphertexts["acct-z-free"], ciphertexts["acct-b"], ciphertexts["acct-y-free"])
	exec(`INSERT INTO provider_traffic_hosts
		(id, provider, instance_id, name, enabled, half_remaining, account_id, credential_ciphertext, revision, edit_revision)
		VALUES ('vps-z', 'vps', '201', 'VPS Z', 1, 0, 'acct-a', NULL, 'r-vz', 'e-vz'),
			('kiwi-z', 'kiwivm', '101', 'Kiwi Z', 1, 1, NULL, ?, 'r-kz', 'e-kz'),
			('vps-a', 'vps', '202', 'VPS A', 1, 0, 'acct-a', NULL, 'r-va', 'e-va'),
			('vps-e', 'vps', '203', 'VPS E', 0, 0, 'acct-b', NULL, 'r-ve', 'e-ve'),
			('kiwi-a', 'kiwivm', '102', 'Kiwi A', 1, 0, NULL, ?, 'r-ka', 'e-ka'),
			('vps-old', 'vps', '204', 'VPS Old', 0, 0, 'vps-legacy', NULL, 'r-old', 'e-old')`,
		ciphertexts["kiwi-z"], ciphertexts["kiwi-a"])
	// 迁移前换绑最早主机，旧管理投影 B 先于 A，尽管 A 更早创建。
	exec(`UPDATE provider_traffic_hosts SET account_id = 'acct-b' WHERE id = 'vps-z'`)
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	exec(`INSERT INTO provider_traffic_latest (host_id, binding_revision, attempted_at, sampled_at, remaining, unit)
		VALUES ('kiwi-z', 'r-kz', ?, ?, 40, 'GiB'), ('kiwi-a', 'r-ka', ?, ?, 31, 'GiB'),
			('vps-a', 'r-va', ?, ?, 72, 'GB')`, now, now, now, now, now, now)
	if err := st.Migrate(ctx, migrations.FS); err != nil {
		t.Fatal(err)
	}
	svc := NewService(st, cfg, lg)
	read := func(svc *Service) Settings {
		t.Helper()
		got, err := svc.GetSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	assertAccounts := func(got []VPSAccount, want []string) {
		t.Helper()
		var ids []string
		for _, account := range got {
			ids = append(ids, account.ID)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("账号顺序=%v，期望 %v", ids, want)
		}
	}
	upgraded := read(svc)
	wantAccounts := []string{"acct-z-free", "acct-y-free", "acct-b", "acct-a", "vps-legacy"}
	assertAccounts(upgraded.Accounts, wantAccounts)
	accounts, err := svc.VPSAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertAccounts(accounts, wantAccounts)
	var hostIDs []string
	for _, host := range upgraded.Hosts {
		hostIDs = append(hostIDs, host.ID)
	}
	if !slices.Equal(hostIDs, []string{"kiwi-z", "kiwi-a", "vps-z", "vps-a", "vps-e", "vps-old"}) {
		t.Fatalf("主机目录或组内顺序不符: %v", hostIDs)
	}
	if !upgraded.Enabled || !upgraded.HomeEnabled || upgraded.IntervalMinutes != 41 || upgraded.Accounts[4].CredentialConfigured ||
		upgraded.Accounts[2].EditRevision != "ae-b" || upgraded.Hosts[2].AccountID != "acct-b" ||
		upgraded.Hosts[2].EditRevision != "e-vz" || upgraded.Hosts[2].Revision != "r-vz" ||
		upgraded.Hosts[5].CredentialConfigured || upgraded.Hosts[5].Enabled || !upgraded.Hosts[0].HalfRemaining {
		t.Fatalf("迁移前的设置、绑定、修订或凭据状态丢失: %+v", upgraded)
	}
	for _, probe := range []struct{ id, query string }{
		{"kiwi-z", `SELECT credential_ciphertext FROM provider_traffic_hosts WHERE id = ?`},
		{"acct-b", `SELECT credential_ciphertext FROM provider_traffic_accounts WHERE id = ?`},
	} {
		var got string
		if err := st.DB().QueryRowContext(ctx, probe.query, probe.id).Scan(&got); err != nil || got != ciphertexts[probe.id] {
			t.Fatalf("%s 的原密文未保留: %v", probe.id, err)
		}
	}

	host := upgraded.Hosts[2]
	if _, err := svc.SaveUsageHost(ctx, SaveHostInput{ID: host.ID, Provider: host.Provider, AccountID: "acct-a",
		InstanceID: host.InstanceID, Name: host.Name, Enabled: host.Enabled, Revision: &host.EditRevision,
		Credential: CredentialInput{Omitted: true}}); err != nil {
		t.Fatal(err)
	}
	assertAccounts(read(svc).Accounts, wantAccounts)
	if _, err := svc.clearHost(ctx, upgraded.Hosts[4].key(), "e-ve", false); err != nil {
		t.Fatal(err)
	}
	assertAccounts(read(svc).Accounts, wantAccounts)
	if err := svc.DeleteVPSAccount(ctx, "acct-y-free", "ae-y"); err != nil {
		t.Fatal(err)
	}
	wantAccounts = slices.Delete(wantAccounts, 1, 2)
	const additions = 6
	completed := make(chan error, additions)
	for i := range additions {
		go func() {
			name := fmt.Sprintf("新账号 %d", i)
			_, err := svc.CreateVPSAccountWithHost(ctx, name, "synthetic-"+name, SaveHostInput{
				Name: name, InstanceID: fmt.Sprint(301 + i),
			})
			completed <- err
		}()
	}
	for range additions {
		if err := <-completed; err != nil {
			t.Fatal(err)
		}
	}
	before := read(svc)
	if len(before.Accounts) != 4+additions || len(before.Hosts) != 5+additions {
		t.Fatalf("并发新增后账号数=%d，主机数=%d", len(before.Accounts), len(before.Hosts))
	}
	assertAccounts(before.Accounts[:4], wantAccounts)
	for i, account := range before.Accounts[4:] {
		host := before.Hosts[5+i]
		var accountPosition, hostPosition int
		if err := st.DB().QueryRowContext(ctx, `SELECT a.display_order, h.display_order
			FROM provider_traffic_hosts h JOIN provider_traffic_accounts a ON a.id = h.account_id
			WHERE h.id = ?`, host.ID).Scan(&accountPosition, &hostPosition); err != nil {
			t.Fatal(err)
		}
		if host.AccountID != account.ID || accountPosition != 6+i || hostPosition != 5+i {
			t.Fatalf("并发新增未从各自范围末尾追加: 账号位置=%d，主机位置=%d", accountPosition, hostPosition)
		}
	}
	var accountGap, hostGap int
	if err := st.DB().QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM provider_traffic_accounts WHERE display_order = 2),
		(SELECT COUNT(*) FROM provider_traffic_hosts WHERE provider = 'vps' AND display_order = 3)`).
		Scan(&accountGap, &hostGap); err != nil || accountGap != 0 || hostGap != 0 {
		t.Fatalf("删除位置应保持空缺: 账号=%d，主机=%d，错误=%v", accountGap, hostGap, err)
	}
	exec(`VACUUM INTO ?`, filepath.Join(dir, "snapshot.db"))
	snapshot, err := store.Open(dir, "snapshot.db")
	if err != nil {
		t.Fatal(err)
	}
	closeStore(snapshot)
	if err := snapshot.Migrate(ctx, migrations.FS); err != nil {
		t.Fatal(err)
	}
	snapshotConfig := config.NewService(snapshot, lg)
	snapshotService := NewService(snapshot, snapshotConfig, lg)
	if after := read(snapshotService); !reflect.DeepEqual(after, before) {
		t.Fatal("快照重新打开后设置、顺序、绑定或读数发生变化")
	}
	results, err := NewCollector(snapshotService, snapshotConfig, lg).UsageResults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 4 || results[0].HostID != "kiwi-z" || results[0].Sample == nil || results[0].Sample.Remaining != 20 ||
		results[1].HostID != "kiwi-a" || results[1].Sample == nil || results[1].Sample.Remaining != 31 ||
		results[2].HostID != "vps-z" || results[2].Sample != nil ||
		results[3].HostID != "vps-a" || results[3].Sample == nil || results[3].Sample.Remaining != 72 {
		t.Fatalf("首页顺序、折半或主机读数归属异常: %+v", results)
	}
}

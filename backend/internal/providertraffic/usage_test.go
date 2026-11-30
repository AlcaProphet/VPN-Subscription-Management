package providertraffic

import (
	"context"
	"testing"
	"time"

	"vpn-sub/internal/config"
)

func TestUsageSettingsAndAccountBindings(t *testing.T) {
	st, _, svc := newTestTraffic(t)
	ctx := context.Background()
	getSettings := func() Settings {
		t.Helper()
		settings, err := svc.GetSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return settings
	}
	if got := getSettings(); got.Enabled || got.HomeEnabled || got.IntervalMinutes != 15 {
		t.Fatalf("新站点默认设置有误: %+v", got)
	}
	_, err := svc.SaveSiteSettings(ctx, true, false, 4)
	mustErrIs(t, err, ErrInvalidInterval)
	_, err = svc.SaveSiteSettings(ctx, true, false, 1441)
	mustErrIs(t, err, ErrInvalidInterval)
	if _, err := svc.SaveSiteSettings(ctx, true, false, 5); err != nil {
		t.Fatal(err)
	}
	if got := getSettings(); !got.Enabled || got.HomeEnabled || got.IntervalMinutes != 5 {
		t.Fatalf("独立开关或采集周期保存失败: %+v", got)
	}
	_, err = svc.SaveUsageHost(ctx, SaveHostInput{Provider: ProviderVPS, Name: "未选账号",
		InstanceID: "2001", Credential: CredentialInput{Omitted: true}})
	mustErrIs(t, err, ErrVPSAccountRequired)

	settings, err := svc.CreateVPSAccountWithHost(ctx, "账号 A", "synthetic-a", SaveHostInput{
		Name: "主机 A", InstanceID: "2001", Enabled: true, HalfRemaining: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	first := settings.Hosts[0]
	if first.Enabled || !first.HalfRemaining || first.AccountID == "" || !first.CredentialConfigured || settings.VPSRevision != "" {
		t.Fatalf("正式版主机初始状态或兼容账号投影有误: %+v", first)
	}
	settings, err = svc.CreateVPSAccountWithHost(ctx, "账号 B", "synthetic-b", SaveHostInput{Name: "主机 B", InstanceID: "2002"})
	if err != nil {
		t.Fatal(err)
	}
	second := settings.Hosts[1]
	if second.AccountID == first.AccountID {
		t.Fatal("两个账号必须各有自己的标识")
	}
	for _, tc := range []struct {
		host ProviderBinding
		want string
	}{{first, "synthetic-a"}, {second, "synthetic-b"}} {
		credential, err := svc.loadCredential(ctx, tc.host.key(), tc.host.accountRevision)
		if err != nil || credential != tc.want {
			t.Fatalf("主机没有取得所属账号的凭据: %v", err)
		}
	}
	_, err = svc.loadCredential(ctx, first.key(), second.accountRevision)
	mustErrIs(t, err, ErrNotBound)
	updated, err := svc.updateAccountCredential(ctx, first.AccountID, second.accountRevision, "synthetic-wrong-revision")
	if err != nil || updated {
		t.Fatalf("另一个账号的修订不得更新当前账号: %t, %v", updated, err)
	}

	for _, accountID := range []string{first.AccountID, second.AccountID} {
		_, err := svc.SaveUsageHost(ctx, SaveHostInput{Provider: ProviderVPS, AccountID: accountID,
			Name: "重复主机", InstanceID: first.InstanceID, Credential: CredentialInput{Omitted: true}})
		mustErrIs(t, err, ErrDuplicateInstance)
	}
	_, err = svc.CreateVPSAccountWithHost(ctx, "回滚账号", "synthetic-conflict", SaveHostInput{Name: "重复主机", InstanceID: first.InstanceID})
	mustErrIs(t, err, ErrDuplicateInstance)
	accounts, err := svc.VPSAccounts(ctx)
	if err != nil || len(accounts) != 2 || len(getSettings().Hosts) != 2 {
		t.Fatalf("实例冲突后应只保留两组原账号和主机: %d 个账号, %v", len(accounts), err)
	}
	mustErrIs(t, svc.DeleteVPSAccount(ctx, first.AccountID, "stale"), ErrRevisionConflict)
	mustErrIs(t, svc.DeleteVPSAccount(ctx, first.AccountID, accounts[0].EditRevision), ErrVPSHostsExist)

	for _, query := range []string{
		`UPDATE provider_traffic_hosts SET provider = 'kiwivm' WHERE id = ?`,
		`UPDATE provider_traffic_hosts SET settings_id = 2 WHERE id = ?`,
		`UPDATE provider_traffic_hosts SET credential_ciphertext = 'unexpected' WHERE id = ?`,
	} {
		if _, err := st.DB().Exec(query, first.ID); err == nil {
			t.Fatalf("数据库应拒绝错误的账号归属或同时保存两类凭据: %s", query)
		}
	}
	if _, err := svc.clearHost(ctx, first.key(), first.EditRevision, false); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteVPSAccount(ctx, first.AccountID, accounts[0].EditRevision); err != nil {
		t.Fatal(err)
	}
	accounts, err = svc.VPSAccounts(ctx)
	if err != nil || len(accounts) != 1 || accounts[0].ID != second.AccountID {
		t.Fatalf("删除账号应保留另一个账号: %+v, %v", accounts, err)
	}
	settings, err = svc.SaveUsageHost(ctx, SaveHostInput{Provider: ProviderVPS, AccountID: second.AccountID,
		Name: "已有账号的另一台主机", InstanceID: "2003", Enabled: true, Credential: CredentialInput{Omitted: true}})
	if err != nil {
		t.Fatal(err)
	}
	added := settings.Hosts[1]
	if added.AccountID != second.AccountID || added.Enabled || !added.CredentialConfigured {
		t.Fatalf("选择已有账号时应绑定到该账号并默认停用: %+v", added)
	}
}

func TestCollectorCanDisableMigratedHostWithoutAccountCredential(t *testing.T) {
	h := newCollectorHarness(t)
	ctx := context.Background()
	host := h.saveBinding(t, ProviderVPS, true, "2001", "synthetic-vps").Hosts[0]
	if _, err := h.st.DB().ExecContext(ctx, `UPDATE provider_traffic_accounts
		SET credential_ciphertext = NULL, credential_revision = NULL WHERE id = ?`, host.AccountID); err != nil {
		t.Fatal(err)
	}
	h.setTotal(t, true)
	h.start(t)
	h.waitCycle(t)
	_, err := h.c.SubmitHostRefresh(ctx, host.Provider, host.ID, host.EditRevision)
	mustErrIs(t, err, ErrNotReady)
	settings, err := h.c.SaveUsageHost(ctx, SaveHostInput{Provider: host.Provider, ID: host.ID, Name: host.Name,
		InstanceID: host.InstanceID, Revision: &host.EditRevision, Credential: CredentialInput{Omitted: true}})
	if err != nil {
		t.Fatal(err)
	}
	if got := settings.Hosts[0]; got.Enabled || got.CredentialConfigured || got.AccountID != host.AccountID {
		t.Fatalf("迁移主机应可停用并保留待补凭据的账号关联: %+v", got)
	}
}

func TestLatestSnapshotPreservesZeroAndLastSuccess(t *testing.T) {
	st, cfg, svc := newTestTraffic(t)
	ctx := context.Background()
	if _, err := svc.SaveSiteSettings(ctx, true, true, 1440); err != nil {
		t.Fatal(err)
	}
	in := SaveHostInput{Provider: ProviderKiwiVM, Name: "主机", InstanceID: "1001", Enabled: true,
		Credential: CredentialInput{Value: "synthetic-key"}}
	settings, err := svc.SaveUsageHost(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	host := settings.Hosts[0]
	now := time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)
	mustErrIs(t, svc.SaveLatestSnapshot(ctx, host.ID, host.Revision, now, nil, UpstreamUnavailable), ErrDiscarded)
	in.ID, in.Revision, in.Credential = host.ID, &host.EditRevision, CredentialInput{Omitted: true}
	settings, err = svc.SaveUsageHost(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	host = settings.Hosts[0]
	get := func() *LatestSnapshot {
		t.Helper()
		snapshot, err := svc.LatestSnapshot(ctx, host.ID)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	if get() != nil {
		t.Fatal("尚未尝试时应无快照")
	}
	if err := svc.SaveLatestSnapshot(ctx, host.ID, host.Revision, now, nil, UpstreamUnavailable); err != nil {
		t.Fatal(err)
	}
	if got := get(); got == nil || got.Sample != nil || !got.SampledAt.IsZero() ||
		got.ErrorCategory != UpstreamUnavailable || !got.AttemptedAt.Equal(now) {
		t.Fatalf("首次失败应只有尝试状态: %+v", got)
	}

	zero := 0.0
	success := now.Add(time.Minute)
	if err := svc.SaveLatestSnapshot(ctx, host.ID, host.Revision, success, &TrafficSample{
		Remaining: 0, Unit: UnitGiB, Used: &zero,
	}, ""); err != nil {
		t.Fatal(err)
	}
	failure := success.Add(time.Minute)
	if err := svc.SaveLatestSnapshot(ctx, host.ID, host.Revision, failure, nil, UpstreamRateLimited); err != nil {
		t.Fatal(err)
	}
	in.Name, in.HalfRemaining, in.Revision = "主机改名", true, &host.EditRevision
	settings, err = svc.SaveUsageHost(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	host = settings.Hosts[0]
	if got := get(); got == nil || got.Sample == nil || got.Sample.Remaining != 0 || got.Sample.Used == nil ||
		*got.Sample.Used != 0 || got.Sample.Total != nil || got.Sample.Unit != UnitGiB ||
		!got.SampledAt.Equal(success) || !got.AttemptedAt.Equal(failure) || got.ErrorCategory != UpstreamRateLimited {
		t.Fatalf("失败、改名及折半后应保留上次成功的零值和时间: %+v", got)
	}

	oldRevision := host.Revision
	in.InstanceID, in.Revision, in.Credential = "1002", &host.EditRevision, CredentialInput{Value: "synthetic-new-key"}
	settings, err = svc.SaveUsageHost(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	host = settings.Hosts[0]
	mustErrIs(t, svc.SaveLatestSnapshot(ctx, host.ID, oldRevision, failure, nil, UpstreamUnavailable), ErrDiscarded)
	if got := get(); got != nil {
		t.Fatalf("换绑后不得保留旧绑定的快照: %+v", got)
	}
	if err := svc.SaveLatestSnapshot(ctx, host.ID, host.Revision, failure, nil, UpstreamUnavailable); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.clearHost(ctx, host.key(), host.EditRevision, false); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM provider_traffic_latest`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("删除主机应级联删除快照: %d, %v", rows, err)
	}
	if _, err := svc.CreateVPSAccountWithHost(ctx, "V.PS", "synthetic-vps", SaveHostInput{Name: "VPS", InstanceID: "2001"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`DELETE FROM provider_traffic_settings WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().QueryRow(`SELECT (SELECT COUNT(*) FROM provider_traffic_accounts) +
		(SELECT COUNT(*) FROM provider_traffic_hosts) + (SELECT COUNT(*) FROM provider_traffic_latest)`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("删除设置根应级联清理所有追踪数据: %d, %v", rows, err)
	}
	if configured, err := cfg.Get(ctx, config.KeyConfigured); err != nil || configured != "true" {
		t.Fatalf("删除设置根应保留站点配置: %q, %v", configured, err)
	}
}

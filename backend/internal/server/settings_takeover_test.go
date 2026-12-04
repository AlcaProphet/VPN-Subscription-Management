package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	handlercmd "github.com/xtls/xray-core/app/proxyman/command"
	statscmd "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"

	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
	"vpn-sub/internal/version"
)

type takeoverXrayStub struct {
	handlercmd.UnimplementedHandlerServiceServer
	statscmd.UnimplementedStatsServiceServer
	collected atomic.Int64
	explicit  atomic.Int64
}

func (s *takeoverXrayStub) QueryStats(context.Context, *statscmd.QueryStatsRequest) (*statscmd.QueryStatsResponse, error) {
	s.collected.Add(1)
	return &statscmd.QueryStatsResponse{}, nil
}

func (s *takeoverXrayStub) ListInbounds(context.Context, *handlercmd.ListInboundsRequest) (*handlercmd.ListInboundsResponse, error) {
	s.explicit.Add(1)
	return &handlercmd.ListInboundsResponse{}, nil
}

func TestRestoredSiteTakeoverRoutesAndWake(t *testing.T) {
	ctx := t.Context()
	srv := newFullMigrationServerInMode(t, "prod")
	oldToken := regUser(t, srv, "fixture-admin", "fixture-admin@example.com", "password123")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	xrayServer := grpc.NewServer()
	xrayStub := new(takeoverXrayStub)
	var poolCalls atomic.Int64
	poolRemote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		poolCalls.Add(1)
		if _, err := w.Write([]byte("example.org\nexample.net\n")); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(poolRemote.Close)
	handlercmd.RegisterHandlerServiceServer(xrayServer, xrayStub)
	statscmd.RegisterStatsServiceServer(xrayServer, xrayStub)
	go func() {
		if err := xrayServer.Serve(listener); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(xrayServer.Stop)
	t.Cleanup(srv.xrayInstances.CloseAll)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := srv.store.DB().ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO groups(id, slug, name, is_default) VALUES
		(21, 'fixture-bound', '联动组', 0), (22, 'fixture-local', '本地组', 1);
		INSERT INTO users(id, username, email, user_source, status, group_id, password_hash)
		SELECT 11, '联动用户', 'fixture-member@example.com', 'local', 'active', 21, password_hash FROM users WHERE id = 1;
		INSERT INTO users(id, username, user_source, status, group_id) VALUES
		(12, '本地用户', 'local', 'active', 22), (13, '联动审批', 'local', 'pending', 21),
		(14, '本地审批', 'local', 'pending', 22);
		INSERT INTO platforms(id, slug, name) VALUES (21, 'fixture-static', '静态'), (22, 'fixture-bound', '联动');
		INSERT INTO subscriptions(id, slug, name, platform_id) VALUES
		(21, 'fixture-static-sub', '静态订阅', 21), (22, 'fixture-bound-sub', '联动订阅', 22);
		INSERT INTO download_tokens(token, user_id, platform_id) VALUES ('fixture-pass', 1, 21);
		INSERT INTO rule_pools(id, name, auto_sync, sync_time) VALUES (21, '素材任务', 1, '00:00');`)
	exec(`INSERT INTO rule_pool_sources(pool_id, kind, url, sort_order) VALUES (21, 'url', ?, 0)`, poolRemote.URL)
	exec(`INSERT INTO xray_instances(id, name, slug, api_addr) VALUES (21, '替身', 'fixture-xray', ?)`, listener.Addr().String())
	exec(`INSERT INTO nodes(id, source, name, instance_id, tag, protocol, host, port) VALUES
		(21, 'xray', 'fixture-bound-node', 21, 'bound', 'vless', 'example.com', 443),
		(22, 'xray', 'fixture-unused-node', 21, 'unused', 'vless', 'example.com', 443),
		(23, 'xray', 'fixture-missing-node', 21, 'missing', 'vless', 'example.com', 443);
		UPDATE nodes SET missing = 1 WHERE id = 23;
		INSERT INTO group_nodes(group_id, node_id) VALUES (21, 21);
		INSERT INTO xray_users(user_id,instance_id,inbound_tag,node_id,email,sync_status)
		VALUES (11,21,'bound',21,'user-11@vpn.local','synced'), (11,21,'missing',23,'user-11@vpn.local','synced');`)
	ver := version.NewService(srv.store, filepath.Dir(srv.store.DBPath()), srv.log)
	for _, id := range []int64{21, 22, 22} {
		if _, _, err := ver.CreateVersion(ctx, version.OwnerSubscription, id, version.TextContent{Text: []byte("proxies: []\n")}, version.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO assembly_blueprints(version_id, target_syntax, selection_json)
		SELECT id, 'clash-yaml', '{"xray_candidates":["fixture-bound-node"]}' FROM versions
		WHERE owner_type = 'subscription' AND owner_id = 22 AND version_no = 1`)
	if err := srv.cfg.Set(ctx, config.KeyConfigured, "true"); err != nil {
		t.Fatal(err)
	}
	if err := srv.cfg.Set(ctx, config.KeyAdvancedMode, "true"); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.TxImmediate(ctx, func(tx *sql.Tx) error {
		if err := srv.cfg.RenewSessionGenerationTx(ctx, tx); err != nil {
			return err
		}
		return srv.cfg.SetTx(ctx, tx, store.KeyRecoveryTakeover, store.RecoveryPendingTakeover)
	}); err != nil {
		t.Fatal(err)
	}
	stop := srv.startBackground()
	t.Cleanup(stop)
	login := func(email string) string {
		t.Helper()
		w := profileReq(t, srv, http.MethodPost, "/api/auth/login", "", map[string]string{"email": email, "password": "password123"})
		providerTrafficRequireStatus(t, w, http.StatusOK)
		var body struct{ Data struct{ Token string } }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Data.Token == "" {
			t.Fatalf("登录响应无法读取: %v", err)
		}
		return body.Data.Token
	}
	admin, member := login("fixture-admin@example.com"), login("fixture-member@example.com")
	const takeoverPath = "/api/admin/settings/recovery/takeover"
	const xrayProbe = "/api/admin/xray/instances/test"
	providerTrafficRequireStatus(t, profileReq(t, srv, http.MethodGet, takeoverPath, oldToken, nil), http.StatusUnauthorized)
	providerTrafficRequireStatus(t, profileReq(t, srv, http.MethodPost, takeoverPath, member, map[string]bool{"confirm": true}), http.StatusForbidden)
	w := profileReq(t, srv, http.MethodGet, takeoverPath, admin, nil)
	providerTrafficRequireStatus(t, w, http.StatusOK)
	assertProviderTrafficNoStore(t, w)
	for _, sample := range []string{`"state":"pending_takeover"`, `"sync_time_utc":"00:00"`, `"available":true`} {
		if !strings.Contains(w.Body.String(), sample) {
			t.Fatalf("接管状态缺少 %s: %s", sample, w.Body.String())
		}
	}
	providerTrafficRequireStatus(t, profileReq(t, srv, http.MethodPost, takeoverPath, admin, map[string]bool{"confirm": false}), http.StatusBadRequest)
	download := doReq(t, srv, http.MethodGet, "/subscriptions/fixture-static/download?token=fixture-pass")
	providerTrafficRequireStatus(t, download, http.StatusOK)
	if download.Body.String() != "proxies: []\n" {
		t.Fatal("恢复前已发布订阅字节发生变化")
	}
	for _, test := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/admin/pools/21/sync", nil},
		{http.MethodPost, "/api/admin/xray/init", nil},
		{http.MethodPost, xrayProbe, map[string]string{"api_addr": listener.Addr().String()}},
		{http.MethodPut, "/api/admin/users/11/status", map[string]bool{"disabled": true}},
		{http.MethodDelete, "/api/admin/users/11", nil},
		{http.MethodPut, "/api/admin/users/11", map[string]int{"group_id": 22}},
		{http.MethodPut, "/api/admin/users/12", map[string]int{"group_id": 21}},
		{http.MethodPost, "/api/admin/approvals/13/approve", nil},
		{http.MethodPost, "/api/admin/approvals/13/reject", nil},
		{http.MethodPut, "/api/admin/nodes/21/toggle", map[string]bool{"enabled": false}},
		{http.MethodDelete, "/api/admin/nodes/23", nil},
		{http.MethodPut, "/api/admin/subscriptions/22/versions/current", map[string]int{"version_no": 2}},
		{http.MethodDelete, "/api/admin/subscriptions/22", nil},
		{http.MethodDelete, "/api/admin/platforms/22", nil},
	} {
		w := profileReq(t, srv, test.method, test.path, admin, test.body)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"state":"pending_takeover"`) {
			t.Fatalf("%s %s: %d %s", test.method, test.path, w.Code, w.Body.String())
		}
	}
	providerTrafficRequireStatus(t, profileReq(t, srv, http.MethodPut, "/api/admin/nodes/22/toggle", admin, map[string]bool{"enabled": false}), http.StatusOK)
	for _, test := range []struct {
		ids       []int
		succeeded int
	}{
		{[]int{13}, 0},
		{[]int{13, 14}, 1},
	} {
		w := profileReq(t, srv, http.MethodPost, "/api/admin/approvals/batch_approve", admin, map[string][]int{"ids": test.ids})
		providerTrafficRequireStatus(t, w, http.StatusConflict)
		assertProviderTrafficNoStore(t, w)
		var result struct {
			Data struct {
				State     string
				Succeeded int
				Failed    int
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil ||
			result.Data.State != "pending_takeover" || result.Data.Succeeded != test.succeeded || result.Data.Failed != 1 {
			t.Fatalf("批量审批暂缓回执错误: %s %v", w.Body.Bytes(), err)
		}
	}
	var localStatus string
	if err := srv.store.DB().QueryRowContext(ctx, "SELECT status FROM users WHERE id = 14").Scan(&localStatus); err != nil || localStatus != "active" {
		t.Fatalf("纯本地审批未提交: %s %v", localStatus, err)
	}
	var conflicts int
	if err := srv.store.DB().QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM users WHERE id = 11 AND status = 'active' AND group_id = 21 AND credential_version = 0)
		+ (SELECT COUNT(*) FROM users WHERE id = 13 AND status = 'pending')
		+ (SELECT COUNT(*) FROM nodes WHERE id IN (21,23) AND enabled = 1)
		+ (SELECT COUNT(*) FROM xray_users WHERE user_id = 11 AND sync_status = 'synced')
		+ (SELECT COUNT(*) FROM versions WHERE owner_type = 'subscription' AND owner_id = 22)
		- (SELECT COUNT(*) FROM pool_sync_tasks)`).Scan(&conflicts); err != nil || conflicts != 8 {
		t.Fatalf("暂缓请求改变了持久状态: %d, %v", conflicts, err)
	}
	if xrayStub.collected.Load()+xrayStub.explicit.Load()+poolCalls.Load() != 0 {
		t.Fatal("接管前调用了远端替身")
	}
	var confirmations sync.WaitGroup
	for range 3 {
		confirmations.Go(func() {
			w := profileReq(t, srv, http.MethodPost, takeoverPath, admin, map[string]bool{"confirm": true})
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"active"`) {
				t.Errorf("接管结果: %d %s", w.Code, w.Body.String())
			}
		})
	}
	confirmations.Wait()
	providerTrafficRequireStatus(t, profileReq(t, srv, http.MethodPost, xrayProbe, admin, map[string]string{"api_addr": listener.Addr().String()}), http.StatusOK)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var finished int
		if err := srv.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_sync_tasks WHERE status = 'succeeded'`).Scan(&finished); err != nil {
			t.Fatal(err)
		}
		if finished == 1 && poolCalls.Load() == 1 && xrayStub.collected.Load() == 4 && xrayStub.explicit.Load() == 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("确认后素材池或 Xray 调度未按原开关唤醒一次，素材 %d，采集 %d，探测 %d",
		poolCalls.Load(), xrayStub.collected.Load(), xrayStub.explicit.Load())
}

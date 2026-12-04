package restore

import (
	"errors"
	"testing"

	"vpn-sub/internal/config"
	"vpn-sub/internal/providertraffic"
	"vpn-sub/internal/store"
	"vpn-sub/migrations"
)

func TestTakeoverReadsDurableStateOnEveryOpen(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	var reopened, stored string
	for _, state := range []string{"", store.RecoveryPendingTakeover, store.RecoveryActive} {
		func() {
			st, err := store.Open(dir, "app-prod.db")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := st.Close(); err != nil {
					t.Error(err)
				}
			}()
			if err := st.Migrate(ctx, migrations.FS); err != nil {
				t.Fatal(err)
			}
			cfg := config.NewService(st, nil)
			takeover := NewTakeover(st, cfg, providertraffic.NewService(st, cfg, nil))
			reopened, err = takeover.State(ctx)
			if err != nil {
				t.Fatal(err)
			}
			stored, err = cfg.Get(ctx, store.KeyRecoveryTakeover)
			if err != nil {
				t.Fatal(err)
			}
			if stored != state {
				t.Fatalf("重开后的持久标记 = %q，期望 %q", stored, state)
			}
			select {
			case <-st.TakeoverDone():
				t.Fatal("新进程继承了上一进程的唤醒信号")
			default:
			}
			switch state {
			case "":
				if reopened != store.RecoveryActive {
					t.Fatal("普通站点没有接管标记时应正常运行")
				}
				if err := cfg.Set(ctx, store.KeyRecoveryTakeover, store.RecoveryPendingTakeover); err != nil {
					t.Fatal(err)
				}
			case store.RecoveryPendingTakeover:
				if reopened != state || !errors.Is(store.CheckTakeover(ctx, st.DB()), store.ErrTakeoverPending) {
					t.Fatal("重启丢失了等待接管门禁")
				}
				// 模拟已提交、进程尚未发送唤醒信号。
				if err := cfg.Set(ctx, store.KeyRecoveryTakeover, store.RecoveryActive); err != nil {
					t.Fatal(err)
				}
			case store.RecoveryActive:
				if reopened != state {
					t.Fatal("崩溃后没有从已提交状态恢复")
				}
				if err := takeover.Activate(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case <-st.TakeoverDone():
					t.Fatal("重复确认启动了额外轮次")
				default:
				}
			}
		}()
	}
}

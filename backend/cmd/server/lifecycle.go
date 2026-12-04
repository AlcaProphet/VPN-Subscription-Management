package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"vpn-sub/internal/assembly"
	"vpn-sub/internal/config"
	"vpn-sub/internal/dataclear"
	"vpn-sub/internal/emergency"
	"vpn-sub/internal/log"
	"vpn-sub/internal/proxytrust"
	"vpn-sub/internal/restore"
	"vpn-sub/internal/server"
	"vpn-sub/internal/store"
	"vpn-sub/internal/user"
	"vpn-sub/internal/version"
	"vpn-sub/migrations"
)

type application struct {
	mode, dataDir, port string
	trust               *proxytrust.Policy
	runtime             log.Runtime
	stream              *log.StreamService
}

type generation struct {
	server    *server.Server
	store     *store.Store
	stop      func() error
	requests  sync.WaitGroup
	emergency bool
}

type generationRouter struct {
	mu      sync.Mutex
	current *generation
	control http.Handler
	state   string
}

func (r *generationRouter) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	gen := r.current
	if gen != nil {
		gen.requests.Add(1)
	}
	r.mu.Unlock()
	if gen == nil {
		r.control.ServeHTTP(w, req)
		return
	}
	defer gen.requests.Done()
	gen.server.Engine().ServeHTTP(w, req)
}

func (r *generationRouter) use(gen *generation, state string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current, r.state = gen, state
}

func (r *generationRouter) recoveryState() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

func (a application) run(ctx context.Context) (retErr error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lg := a.runtime.Logger
	if err := os.MkdirAll(a.dataDir, 0o755); err != nil {
		return fmt.Errorf("创建业务目录失败: %w", err)
	}
	window := restore.NewWindow(nil, nil, a.dataDir, a.mode, lg)
	switcher := restore.NewSwitcher(window)
	router := &generationRouter{state: "starting"}
	control, err := server.NewRecoveryControl(window, router.recoveryState, lg, a.mode, a.trust, a.port)
	if err != nil {
		return err
	}
	router.control = control.Engine()
	wake := make(chan struct{}, 1)
	option := server.WithRecoveryWindow(window, func() {
		router.use(nil, "switching")
		wake <- struct{}{}
	})

	var active restore.RecoveryResult
	var release func() error
	defer func() {
		if release != nil {
			retErr = errors.Join(retErr, release())
		}
	}()
	load := func() (*generation, bool, error) {
		if release == nil {
			var err error
			release, err = window.ListenLocal()
			if err != nil {
				return nil, !errors.Is(err, restore.ErrWindowBusy), err
			}
		}
		result, err := switcher.Recover()
		if err != nil {
			return nil, true, err
		}
		if result.Pending {
			active = result
		}
		gen, err := a.load(ctx, active, option)
		if err != nil {
			return nil, active.Pending, err
		}
		if active.Pending {
			if err := switcher.CompleteReload(); err != nil {
				return nil, true, errors.Join(err, gen.close())
			}
			active = restore.RecoveryResult{}
		}
		if !gen.emergency {
			gen.server.BindRestoreTarget()
		}
		router.use(gen, "ready")
		return gen, false, nil
	}

	current, retry, err := load()
	if err != nil && !retry {
		return err
	}
	httpServer := control
	if current != nil {
		httpServer = current.server
	} else {
		router.use(nil, "recovery_required")
		lg.Error("启动保留恢复控制面", "err", err)
	}
	lifecycleDone := make(chan error, 1)
	go func() {
		for {
			if current == nil {
				timer := time.NewTimer(5 * time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
					lifecycleDone <- nil
					return
				case <-timer.C:
				}
				var err error
				current, _, err = load()
				if err != nil {
					router.use(nil, "recovery_required")
					lg.Error("恢复控制等待重新装配", "err", err)
				}
				continue
			}
			select {
			case <-ctx.Done():
				router.use(nil, "stopping")
				current.requests.Wait()
				lifecycleDone <- current.close()
				return
			case <-wake:
				if err := current.drain(ctx); err != nil {
					router.use(nil, "recovery_required")
					lg.Error("旧代业务未排空，保留恢复控制面", "err", err)
					<-ctx.Done()
					current.requests.Wait()
					lifecycleDone <- current.close()
					return
				}
				switchCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
				err := switcher.Switch(switchCtx, current.store)
				done()
				err = errors.Join(err, current.store.Close())
				window.BindTarget(nil, nil)
				if err != nil {
					lg.Error("本次恢复交接未正常结束，按切换记录处理", "err", err)
				}
				current, _, err = load()
				if err != nil {
					router.use(nil, "recovery_required")
					lg.Error("恢复控制等待重新装配", "err", err)
				}
			}
		}
	}()
	httpErr := httpServer.ServeHTTPUntil(ctx, router)
	cancel()
	return errors.Join(httpErr, <-lifecycleDone)
}

// drain 等待旧代业务收尾。恢复控制使用同一监听器，已经走独立路由。
func (g *generation) drain(ctx context.Context) error {
	if done := g.server.StopBackups(); done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	_, drain, err := g.store.Admission().Pause(true)
	if err != nil {
		return err
	}
	g.requests.Wait()
	if err := g.stop(); err != nil {
		return err
	}
	return drain(ctx)
}

func (g *generation) close() error {
	err := g.stop()
	if g.store != nil {
		err = errors.Join(err, g.store.Close())
	}
	return err
}

func (a application) load(ctx context.Context, recovery restore.RecoveryResult, opt server.RecoveryOption) (_ *generation, retErr error) {
	lg := a.runtime.Logger
	dbFile := map[string]string{"dev": "app-dev.db", "prod": "app-prod.db"}[a.mode]
	st, err := store.Open(a.dataDir, dbFile, store.WithLogger(lg))
	if err != nil {
		if recovery.Pending || store.IsAccessError(err) {
			return nil, fmt.Errorf("打开业务数据库失败: %w", err)
		}
		lg.Error("打开数据库失败，自动进入应急模式", "err", err)
		return a.loadEmergency(ctx, emergency.TriggerDBCorrupt, false, nil, config.NewService(nil, lg), dbFile)
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, st.Close())
		}
	}()
	cfg := config.NewService(st, lg)
	if err := recovery.VerifyReload(ctx, st, cfg); err != nil {
		return nil, fmt.Errorf("复核恢复后的业务数据库失败: %w", err)
	}
	if err := st.Migrate(ctx, migrations.FS); err != nil {
		if recovery.Pending || store.IsAccessError(err) {
			return nil, fmt.Errorf("迁移业务数据库失败: %w", err)
		}
		lg.Error("数据库迁移失败，自动进入应急模式", "err", err)
		reason, readable := emergency.Detect(ctx, st, cfg, lg)
		if reason == emergency.TriggerNone {
			reason = emergency.TriggerDBCorrupt
		}
		return a.loadEmergency(ctx, reason, readable, st, cfg, dbFile)
	}
	if err := cfg.Set(ctx, config.KeyAppMode, a.mode); err != nil {
		return nil, fmt.Errorf("记录运行模式失败: %w", err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE pool_sync_tasks
		SET status = 'failed', error = '服务重启，任务中断', finished_at = CURRENT_TIMESTAMP
		WHERE status = 'running'`); err != nil {
		return nil, fmt.Errorf("重置素材池同步任务失败: %w", err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE rule_pools
		SET sync_status = 'failed', sync_error = '服务重启，任务中断'
		WHERE id IN (SELECT DISTINCT pool_id FROM pool_sync_tasks WHERE status = 'failed' AND error = '服务重启，任务中断')`); err != nil {
		return nil, fmt.Errorf("刷新素材池同步快照失败: %w", err)
	}
	if !recovery.Pending {
		if reason, readable := emergency.Detect(ctx, st, cfg, lg); reason != emergency.TriggerNone {
			return a.loadEmergency(ctx, reason, readable, st, cfg, dbFile)
		}
	}
	if err := assembly.MigrateRenderPlans(ctx, st, cfg); err != nil {
		return nil, fmt.Errorf("升级 Clash 渲染计划失败: %w", err)
	}
	if err := version.NewService(st, a.dataDir, lg).StartupCheck(ctx); err != nil {
		return nil, fmt.Errorf("版本指针自检失败: %w", err)
	}
	srv, err := server.New(st, cfg, user.NewService(st, cfg, lg), a.runtime, a.mode, a.trust, a.port, a.dataDir, a.stream, opt)
	if err != nil {
		return nil, err
	}
	stop, err := srv.StartServices(ctx)
	if err != nil {
		return nil, errors.Join(err, stop())
	}
	return &generation{server: srv, store: st, stop: stop}, nil
}

func (a application) loadEmergency(ctx context.Context, reason emergency.TriggerReason, readable bool, st *store.Store, cfg *config.Service, dbFile string) (*generation, error) {
	lg := a.runtime.Logger
	clear := dataclear.NewService(st, a.dataDir, lg)
	service := emergency.NewService(reason, readable, st, cfg, clear, a.dataDir, dbFile, lg)
	srv, err := server.NewEmergency(st, cfg, service, lg, a.mode, a.trust, a.port, a.dataDir)
	if err != nil {
		return nil, err
	}
	stop, err := srv.StartServices(ctx)
	if err != nil {
		return nil, errors.Join(err, stop())
	}
	return &generation{server: srv, store: st, stop: stop, emergency: true}, nil
}

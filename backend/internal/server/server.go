// Package server 提供 HTTP 服务装配（接入层）。
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/approval"
	"vpn-sub/internal/assembly"
	"vpn-sub/internal/auth"
	"vpn-sub/internal/backup"
	"vpn-sub/internal/captcha"
	"vpn-sub/internal/config"
	"vpn-sub/internal/cron"
	"vpn-sub/internal/custom"
	"vpn-sub/internal/dataclear"
	"vpn-sub/internal/download"
	"vpn-sub/internal/emergency"
	"vpn-sub/internal/group"
	"vpn-sub/internal/home"
	"vpn-sub/internal/log"
	"vpn-sub/internal/mail"
	"vpn-sub/internal/node"
	"vpn-sub/internal/oidc"
	"vpn-sub/internal/platform"
	"vpn-sub/internal/pool"
	"vpn-sub/internal/providertraffic"
	"vpn-sub/internal/proxygroup"
	"vpn-sub/internal/proxytrust"
	"vpn-sub/internal/ratelimit"
	"vpn-sub/internal/response"
	"vpn-sub/internal/restore"
	"vpn-sub/internal/rule"
	"vpn-sub/internal/setup"
	"vpn-sub/internal/share"
	"vpn-sub/internal/store"
	"vpn-sub/internal/subscription"
	"vpn-sub/internal/tasks"
	"vpn-sub/internal/token"
	"vpn-sub/internal/user"
	"vpn-sub/internal/userrender"
	"vpn-sub/internal/version"
	"vpn-sub/internal/xray"
)

// Response 统一响应结构（类型别名，定义见 internal/response）
type Response = response.Response

// ListData 列表包裹结构（类型别名）
type ListData = response.ListData

// OK 成功响应（便捷包装）
func OK(c *gin.Context, data any) { response.OK(c, data) }

// Fail 错误响应（便捷包装）；httpStatus 与业务码同步取值（400/401/403/409/429/500）
func Fail(c *gin.Context, httpStatus int, msg string) { response.Fail(c, httpStatus, msg) }

// FailSanitized 已知可安全外显的系统错误响应：对外固定文案，内部错误仅进脱敏日志。
func FailSanitized(c *gin.Context, httpStatus int, publicMsg string, internalErr error) {
	response.FailSanitized(c, httpStatus, publicMsg, internalErr)
}

type Server struct {
	engine          *gin.Engine
	httpSrv         *http.Server
	cfg             *config.Service
	store           *store.Store
	mode            string
	log             *slog.Logger
	startBackground func() func()
	xrayInstances   *xray.InstanceService
	oidcSvc         *oidc.Service              // R31-07：测试可直接用服务签发/校验流程记录
	mailDispatcher  *mail.Dispatcher           // R32-02：Server 唯一持有的邮件异步派发器
	activityLog     *mail.ActivityLog          // R32-02：短期邮件发送日志，供日志 API 使用
	mailResultLog   *mail.ResultLog            // R32-03：终态结果旁路 writer 与持久化查询
	providerTraffic *providertraffic.Collector // Build41 Step 4：正常服务的采集生命周期
	backups         *backup.Service
	backupJobs      *backup.Jobs
	backupSchedule  *backup.ScheduleService
	restoreWindow   *restore.Window
	// 后续 Step 的 Handler 经构造函数追加注入（setup/oidc...）
}

// New 构造注入装配：全部依赖经参数传入，禁止包级全局变量持有服务实例。
// 日志由 Runtime 提供 Logger + 独立 LevelVar，config.AdminService 接收 Level 控制器。
func New(st *store.Store, cfg *config.Service, users *user.Service, rt log.Runtime, mode string, trust *proxytrust.Policy, port, dataDir string, streamSvc *log.StreamService, opts ...RecoveryOption) (*Server, error) {
	lg := rt.Logger
	providerTrafficSvc := providertraffic.NewService(st, cfg, lg)
	takeover := restore.NewTakeover(st, cfg, providerTrafficSvc)
	if _, err := takeover.State(context.Background()); err != nil {
		return nil, err
	}
	engine := gin.New() // 不用 gin.Default，避免默认 logger/recovery 绕过脱敏与统一响应
	if err := applyTrustProxy(engine, trust); err != nil {
		return nil, err
	}
	backupSvc := backup.NewService(st, dataDir, mode, lg)
	backupJobs := backup.NewJobs(backupSvc, "")
	backupSchedule := backup.NewSchedule(st, cfg, backupJobs)
	window := restore.NewWindow(st, backupSvc, dataDir, mode, lg)
	restoreHandler := &setupRestoreHandler{window: window, trust: trust}
	for _, opt := range opts {
		opt(restoreHandler)
	}
	engine.Use(requestLogger(lg), panicRecovery(lg), securityHeaders(), restoreNoStore(), backupGate(st.Admission()),
		bodyLimitMiddleware(cfg), loggerContextMiddleware(lg), debugContextMiddleware(cfg), setupInitializationGate(window, restoreHandler))
	s := &Server{engine: engine, cfg: cfg, store: st, mode: mode, log: lg,
		httpSrv: newHTTPServer(":"+port, engine, cfg), restoreWindow: restoreHandler.window, backups: backupSvc, backupJobs: backupJobs, backupSchedule: backupSchedule}
	detach := func(ctx context.Context, fn func(context.Context)) {
		// 已提交业务的回调在原请求取消后仍应收尾。
		bg, release, err := st.Admission().Fork(context.WithoutCancel(ctx))
		if err != nil {
			lg.Warn("后台回调未取得业务准入", "err", err)
			return
		}
		go func() {
			defer release()
			fn(bg)
		}()
	}
	detachXray := func(ctx context.Context, fn func(context.Context)) {
		state, err := takeover.State(context.WithoutCancel(ctx))
		if err != nil {
			lg.Warn("检查 Xray 回调接管状态失败", "err", err)
			return
		}
		if state == store.RecoveryActive {
			detach(ctx, fn)
		}
	}
	registerHealth(engine)
	// 依赖装配：auth/setup/oidc/captcha/ratelimit 服务（构造注入）
	authSvc := auth.NewService(cfg, users, lg)
	registerTakeover(engine, takeover, backupSvc, backupSchedule, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	setupSvc := setup.NewService(st, cfg, lg, trust)
	oidcSvc := oidc.NewService(st, cfg, authSvc, users, mode, lg)
	s.oidcSvc = oidcSvc
	captchaSvc := captcha.NewService(cfg, lg)
	limiter := ratelimit.New(cfg, lg)
	resetSvc := auth.NewResetService(st, users, lg)
	registerStatus(engine, cfg, users, oidcSvc, captchaSvc, mode, nil)
	// 认证路由（本 Build Step 4/7）：后续业务域路由同样在此按序注册
	RegisterAuthRoutes(engine, &AuthHandler{authSvc: authSvc, userSvc: users, cfg: cfg, resetSvc: resetSvc}, limiter, captchaSvc)
	// Setup 路由（本 Build Step 5/6）；mode 使用启动值，Production 下拒绝 mock。
	RegisterSetupRoutes(engine, &SetupHandler{setupSvc: setupSvc, oidcSvc: oidcSvc, mode: mode})
	registerSetupRestore(engine, restoreHandler)
	// OIDC 路由（本 Build Step 6）
	RegisterOidcRoutes(engine, &OidcHandler{oidcSvc: oidcSvc, authSvc: authSvc, setupSvc: setupSvc, cfg: cfg, trust: trust}, authSvc.SessionMiddleware(), limiter)
	// 版本组件 + 订阅池路由（Build2 Step 2；会话 + 管理员双中间件）
	versionSvc := version.NewService(st, dataDir, lg)
	// 平台路由（Build2 Step 1；会话 + 管理员双中间件；Step 5 起持有版本组件用于完整级联）
	platformSvc := platform.NewService(st, dataDir, versionSvc, lg)
	RegisterPlatformRoutes(engine, &PlatformHandler{platformSvc: platformSvc, cfg: cfg}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	subSvc := subscription.NewService(st, versionSvc, lg)
	subHandler := &SubscriptionHandler{subSvc: subSvc, verSvc: versionSvc}
	RegisterSubscriptionRoutes(engine, subHandler, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	// 用户组服务与路由（旧分发模型已拆除：组仅保留基础 CRUD，节点分配/默认配额由 Build6 接入）
	groupSvc := group.NewService(st, lg)
	RegisterGroupRoutes(engine, &GroupHandler{groupSvc: groupSvc, cfg: cfg}, authSvc.SessionMiddleware(), auth.AdminMiddleware(), AdvancedMode(cfg))
	// 候选集重算接线：平台删除、订阅删除、版本切换
	subHandler.onVersionSwitched = func(ctx context.Context, ot version.OwnerType, ownerID int64) {
		if ot != version.OwnerSubscription {
			return
		}
		detach(ctx, func(ctx context.Context) {
			if _, err := groupSvc.RecomputeCandidateSet(ctx); err != nil {
				lg.Warn("版本切换后候选集重算失败", "err", err)
			}
		})
	}
	platformSvc.SetOnAfterDelete(func(ctx context.Context) {
		detach(ctx, func(ctx context.Context) {
			if _, err := groupSvc.RecomputeCandidateSet(ctx); err != nil {
				lg.Warn("平台删除后候选集重算失败", "err", err)
			}
		})
	})
	subSvc.SetOnAfterDelete(func(ctx context.Context, _ int64) {
		detach(ctx, func(ctx context.Context) {
			if _, err := groupSvc.RecomputeCandidateSet(ctx); err != nil {
				lg.Warn("订阅删除后候选集重算失败", "err", err)
			}
		})
	})
	// 规则素材池（Build4 Step 5：CRUD / 条目 / 异步同步与历史任务）
	poolSvc := pool.NewService(st, lg)
	RegisterPoolRoutes(engine, &PoolHandler{poolSvc: poolSvc}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	RegisterRulespecRoutes(engine, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	// 节点服务（Build5 Step 1：manual 节点 CRUD + 协议注册表 + xray 显示名/启停占位）
	nodeSvc := node.NewService(st, cfg, lg)
	if err := nodeSvc.MigrateSensitiveArrayCredentials(context.Background()); err != nil {
		return nil, fmt.Errorf("升级节点数组凭据失败: %w", err)
	}
	RegisterNodeRoutes(engine, &NodeHandler{nodeSvc: nodeSvc}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	// 全局长任务 registry + Xray 实例/检测路由（Build6 Step1）
	taskReg := tasks.NewRegistry()
	RegisterTasksRoutes(engine, &TasksHandler{registry: taskReg}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	xraySvc := xray.NewInstanceService(st, lg, taskReg)
	s.xrayInstances = xraySvc
	credsSvc := xray.NewCredentialService(st, cfg)
	extSvc := xray.NewExtService(st, cfg, xraySvc, lg)
	syncSvc := xray.NewSyncService(st, cfg, credsSvc, xraySvc, taskReg, lg)
	syncSvc.SetExtService(extSvc)
	// 组节点变化/删除后对受影响用户做精确 diff（Build6-2 补强）
	groupSvc.SetOnNodesChanged(func(ctx context.Context, _ int64, userIDs []int64) {
		detachXray(ctx, func(ctx context.Context) {
			for _, uid := range userIDs {
				if err := syncSvc.ReconcileUser(ctx, uid); err != nil {
					lg.Warn("组节点变化后同步失败", "user_id", uid, "err", err)
				}
			}
		})
	})
	s.startBackground = func() func() {
		stopPool := cron.StartPoolAutoSync(st, poolSvc, lg)
		stopXray := cron.StartXrayCollect(st, xraySvc, syncSvc, extSvc, cfg, lg)
		stopHistoryCleanup := cron.StartSyncHistoryCleanup(st, poolSvc, lg)
		stopAccessCleanup := cron.StartAccessLogCleanup(st, lg)
		stopMailCleanup := cron.StartMailResultCleanup(st, lg)
		stopResetCleanup := cron.StartResetTokenCleanup(st, lg)
		return func() {
			stopPool()
			stopXray()
			stopHistoryCleanup()
			stopAccessCleanup()
			stopMailCleanup()
			stopResetCleanup()
		}
	}
	RegisterXrayRoutes(engine, &XrayHandler{instanceSvc: xraySvc, syncSvc: syncSvc, extSvc: extSvc}, authSvc.SessionMiddleware(), auth.AdminMiddleware(), AdvancedMode(cfg))
	// 候选集重算与同步 diff 接线：节点启停/公共变化、检测可见性变化
	nodeSvc.SetOnXrayChanged(func(ctx context.Context, n node.Node, oldEnabled, oldPublic bool) {
		detach(ctx, func(ctx context.Context) {
			if _, err := groupSvc.RecomputeCandidateSet(ctx); err != nil {
				lg.Warn("节点变化后候选集重算失败", "err", err)
			}
			// Build6-2 精确 diff：只同步受该节点影响的 active 用户
			if err := syncSvc.SyncUsersForNodes(ctx, []int64{n.ID}); err != nil && !errors.Is(err, store.ErrTakeoverPending) {
				lg.Warn("节点变化后同步失败", "err", err)
			}
		})
	})
	xraySvc.SetOnNodeVisibilityChanged(func(ctx context.Context, changes []xray.NodeChange) {
		detach(ctx, func(ctx context.Context) {
			if _, err := groupSvc.RecomputeCandidateSet(ctx); err != nil {
				lg.Warn("节点检测后候选集重算失败", "err", err)
			}
			ids := make([]int64, 0, len(changes))
			seen := map[int64]bool{}
			for _, ch := range changes {
				if ch.NodeID == 0 || seen[ch.NodeID] {
					continue
				}
				seen[ch.NodeID] = true
				ids = append(ids, ch.NodeID)
			}
			if err := syncSvc.SyncUsersForNodes(ctx, ids); err != nil {
				lg.Warn("节点检测后同步失败", "err", err)
			}
		})
	})
	// 节点删除后的 Xray 清理钩子（Step1 先落地，Step3 可升级为期望集口径）
	nodeSvc.SetOnXrayNodeDeleted(func(ctx context.Context, targets []node.XrayDeleteTarget) {
		detachXray(ctx, func(ctx context.Context) {
			for _, t := range targets {
				if t.APIAddr == "" || t.Tag == "" || t.Email == "" {
					continue
				}
				client, err := xray.Dial(t.APIAddr)
				if err != nil {
					lg.Warn("节点删除后清理 Xray 用户失败（拨号）", "email", t.Email, "addr", t.APIAddr, "err", err)
					continue
				}
				rctx, cancel := context.WithTimeout(ctx, xray.RPCTimeout)
				err = client.RemoveUser(rctx, t.Tag, t.Email)
				cancel()
				_ = client.Close()
				if err != nil && !xray.IsNotFound(err) {
					lg.Warn("节点删除后清理 Xray 用户失败", "email", t.Email, "tag", t.Tag, "err", err)
				}
			}
		})
	})
	// 代理组服务（Build5 Step 2：预设/自建组 CRUD + DAG + 内容约束）
	proxyGroupSvc := proxygroup.NewService(st, lg)
	RegisterProxyGroupRoutes(engine, &ProxyGroupHandler{groupSvc: proxyGroupSvc}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	// Token 服务 + 下载解析 + 用户端数据：订阅删除 Token 级联回调注入
	tokenSvc := token.NewService(st, lg)
	subSvc.SetOnTokenDeleted(tokenSvc.DeleteBySubscriptionTx)
	dlSvc := download.NewService(st, versionSvc, cfg, lg)
	userRenderSvc := userrender.NewService(st, cfg, syncSvc, credsSvc, lg)
	dlSvc.SetRenderUser(userRenderSvc.Render)
	homeSvc := home.NewService(st, tokenSvc, cfg)
	homeHandler := &HomeHandler{homeSvc: homeSvc, trafficSvc: syncSvc}
	RegisterDownloadRoutes(engine, &DownloadHandler{dlSvc: dlSvc, limiter: limiter, sessionMW: authSvc.SessionMiddleware()})
	RegisterHomeRoutes(engine, homeHandler, authSvc.SessionMiddleware())
	// 云服务商流量：首页只读本地快照，正式版管理写入及任务统一交给本进程的采集器。
	providerTrafficCollector := providertraffic.NewCollector(providerTrafficSvc, cfg, lg)
	s.providerTraffic = providerTrafficCollector
	RegisterProviderTrafficRoutes(engine, &ProviderTrafficHandler{
		settingsSvc: providerTrafficSvc,
		collector:   providerTrafficCollector,
		cfg:         cfg,
	}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	// 自定义订阅 + 分享订阅（Build2 Step 5；会话 + 管理员双中间件）
	customSvc := custom.NewService(st, versionSvc, tokenSvc, lg)
	shareSvc := share.NewService(st, versionSvc, tokenSvc, lg)
	RegisterCustomRoutes(engine, &CustomHandler{customSvc: customSvc, verSvc: versionSvc}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	RegisterShareRoutes(engine, &ShareHandler{shareSvc: shareSvc, verSvc: versionSvc}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	// 规则 + 个人中心（Build2 Step 6）：规则 Token 全局共享；改邮箱/密码递增凭据版本号
	ruleSvc := rule.NewService(st, versionSvc, tokenSvc, subSvc, lg)
	RegisterRuleRoutes(engine, &RuleHandler{ruleSvc: ruleSvc, verSvc: versionSvc}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	// 装配端点（Build5 Step 4：context/preview/generate/blueprint）
	assemblySvc := assembly.NewService(st, cfg, lg)
	nodeSvc.SetCheckRendererDraft(assemblySvc.CheckNodeTargetDraft)
	RegisterAssemblyRoutes(engine, &AssemblyHandler{
		assemblySvc: assemblySvc, nodeSvc: nodeSvc, proxyGroupSvc: proxyGroupSvc,
		poolSvc: poolSvc, platformSvc: platformSvc, ruleSvc: ruleSvc, versionSvc: versionSvc, subSvc: subSvc,
		logger: lg,
		onGenerateActivated: func(ctx context.Context) {
			detach(ctx, func(ctx context.Context) {
				if _, err := groupSvc.RecomputeCandidateSet(ctx); err != nil {
					lg.Warn("装配首版激活后候选集重算失败", "err", err)
				}
			})
		},
	}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	RegisterProfileRoutes(engine, &ProfileHandler{userSvc: users, trafficSvc: syncSvc}, authSvc.SessionMiddleware())
	// 用户管理（Build3 Step 1）：五重管理员保护 + 全生命周期操作；复用 Token/重置令牌/版本组件
	adminUserSvc := user.NewAdminService(st, users, tokenSvc, resetSvc, cfg, versionSvc, lg)
	RegisterUserAdminRoutes(engine, &UserAdminHandler{adminSvc: adminUserSvc}, authSvc.SessionMiddleware(), auth.AdminMiddleware(), AdvancedMode(cfg))
	// 用户生命周期 Xray 同步接线（Build6 Step3）
	users.SetOnUserActive(func(ctx context.Context, userID int64) {
		detachXray(ctx, func(ctx context.Context) {
			if err := syncSvc.ReconcileUser(ctx, userID); err != nil {
				lg.Warn("用户激活后 Xray 同步失败", "user_id", userID, "err", err)
			}
		})
	})
	adminUserSvc.SetOnUserActive(func(ctx context.Context, userID int64) {
		detachXray(ctx, func(ctx context.Context) {
			if err := syncSvc.ReconcileUser(ctx, userID); err != nil {
				lg.Warn("管理员激活用户后 Xray 同步失败", "user_id", userID, "err", err)
			}
		})
	})
	adminUserSvc.SetOnUserDisabled(func(ctx context.Context, userID int64) {
		detachXray(ctx, func(ctx context.Context) {
			targets, err := syncSvc.Targets(ctx, userID)
			if err != nil {
				lg.Warn("读取禁用用户目标失败", "user_id", userID, "err", err)
				return
			}
			if _, _, err := syncSvc.RemoveUserFromTargets(ctx, userID, targets); err != nil {
				lg.Warn("禁用用户后 Xray 移除失败", "user_id", userID, "err", err)
			}
		})
	})
	adminUserSvc.SetOnUserGroupChanged(func(ctx context.Context, userID int64) {
		detachXray(ctx, func(ctx context.Context) {
			if err := syncSvc.ReconcileUser(ctx, userID); err != nil {
				lg.Warn("换组后 Xray 同步失败", "user_id", userID, "err", err)
			}
		})
	})
	// 用户删除前按“当前期望目标集”收集清理目标，删除后执行 RemoveUser（Build6-2 补强）
	adminUserSvc.SetOnUserDeleting(func(ctx context.Context, userID int64) ([]xray.Target, error) {
		return syncSvc.Targets(ctx, userID)
	})
	adminUserSvc.SetOnUserDeleted(func(ctx context.Context, userID int64, targets []xray.Target) {
		detachXray(ctx, func(ctx context.Context) {
			if _, _, err := syncSvc.RemoveUserFromTargets(ctx, userID, targets); err != nil {
				lg.Warn("删除用户后 Xray 清理失败", "user_id", userID, "err", err)
			}
		})
	})
	// 邮件服务 + 审批中心（Build3 Step 2 / R32-02）：业务邮件统一走进程内异步派发器；SMTP 测试保持同步。
	mailSvc := mail.NewService(cfg, lg)
	activityLog := mail.NewActivityLog(mail.ActivityLogCapacity)
	mailResultLog, err := mail.NewResultLogFromProvider(st, lg)
	if err != nil {
		return nil, fmt.Errorf("装配邮件结果日志失败: %w", err)
	}
	activityLog.SetResultRecorder(mailResultLog)
	mailDispatcher, err := mail.NewDispatcher(mailSvc, activityLog, lg, st.Admission())
	if err != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if stopErr := mailResultLog.Stop(stopCtx); stopErr != nil {
			lg.Warn("派发器装配失败后停止邮件结果日志服务失败", "err", stopErr)
		}
		return nil, fmt.Errorf("装配邮件派发器失败: %w", err)
	}
	s.activityLog = activityLog
	s.mailDispatcher = mailDispatcher
	s.mailResultLog = mailResultLog
	resetSvc.SetMailer(mailDispatcher)
	users.SetWelcomeSender(mailDispatcher.DispatchWelcome)
	approvalSvc := approval.NewService(st, mailDispatcher, lg)
	RegisterApprovalRoutes(engine, &ApprovalHandler{approvalSvc: approvalSvc, dispatcher: mailDispatcher, users: users},
		authSvc.SessionMiddleware(), auth.AdminMiddleware())
	approvalSvc.SetOnApproved(func(ctx context.Context, userID int64) {
		detachXray(ctx, func(ctx context.Context) {
			if err := syncSvc.ReconcileUser(ctx, userID); err != nil {
				lg.Warn("审批通过后 Xray 同步失败", "user_id", userID, "err", err)
			}
		})
	})
	approvalSvc.SetOnUserDeleting(func(ctx context.Context, userID int64) ([]xray.Target, error) {
		return syncSvc.Targets(ctx, userID)
	})
	approvalSvc.SetOnUserDeleted(func(ctx context.Context, userID int64, targets []xray.Target) {
		detachXray(ctx, func(ctx context.Context) {
			if _, _, err := syncSvc.RemoveUserFromTargets(ctx, userID, targets); err != nil {
				lg.Warn("审批拒绝后 Xray 清理失败", "user_id", userID, "err", err)
			}
		})
	})
	// 面板配置（Build3 Step 3）：分区读写 + 死锁防护 + 加密脱敏；调试模式经请求上下文中间件注入
	offClearSvc := xray.NewOffClearService(st, cfg, taskReg, lg)
	offClearSvc.SetAfterAdvancedOff(syncSvc.AfterAdvancedOff)
	adminCfgSvc := config.NewAdminService(cfg, st, oidcOpsAdapter{svc: oidcSvc}, dataDir, mode, lg, rt.Level)
	adminCfgSvc.SetAdvancedModeSwitcher(offClearSvc)
	RegisterSettingsRoutes(engine, &SettingsHandler{adminCfg: adminCfgSvc, oidcSvc: oidcSvc, trustProxy: trust, mailTemplates: mailSvc, mailAvailability: mailDispatcher},
		authSvc.SessionMiddleware(), auth.AdminMiddleware())
	// 运维端点（Build3 Step 4）：一键清空/配置导入导出/备份下载；内存态复位回调（Step 5 追加 SSE 复位）
	clearSvc := dataclear.NewService(st, dataDir, lg)
	clearSvc.SetClearHooks(func(ctx context.Context) error {
		if err := mailDispatcher.PauseAndDrain(); err != nil {
			return err
		}
		return mailResultLog.Flush(ctx)
	}, func(_ context.Context, cleared bool) {
		var err error
		if cleared {
			backupSchedule.NotifyChange()
			err = mailDispatcher.ResumeAfterClear()
		} else {
			err = mailDispatcher.Resume()
		}
		if err != nil {
			lg.Error("清空后恢复邮件派发器失败", "cleared", cleared, "err", err)
		}
	})
	if streamSvc != nil {
		clearSvc.SetResetRuntimeState(func() { limiter.Reset(); streamSvc.Reset() }) // 限流计数 + SSE 连接/短期 Token/日志缓冲同步重置
	} else {
		clearSvc.SetResetRuntimeState(limiter.Reset) // 限流计数同步重置
	}
	exportSvc := config.NewExportService(st, cfg, dataDir, mode, lg)
	exportSvc.SetSeedPresets(setupSvc.SeedPresetsTx)            // Setup 导入分支预置默认组/平台
	exportSvc.SetValidateConfig(mail.ValidateTemplateOverrides) // 邮件模板只读导入校验回调
	exportSvc.SetTaskRegistry(taskReg)
	// v2 导入后处理：旧 Xray 清理、自动检测、显示名/ext 重绑、装配重绑与对账
	exportSvc.SetCleanupXrayTargets(func(ctx context.Context, targets []config.ImportCleanupTarget) {
		for _, t := range targets {
			if t.APIAddr == "" || t.Tag == "" || t.Email == "" {
				continue
			}
			client, err := xray.Dial(t.APIAddr)
			if err != nil {
				lg.Warn("导入后清理旧 Xray 账号失败（拨号）", "email", t.Email, "addr", t.APIAddr, "err", err)
				continue
			}
			rctx, cancel := context.WithTimeout(ctx, xray.RPCTimeout)
			err = client.RemoveUser(rctx, t.Tag, t.Email)
			cancel()
			_ = client.Close()
			if err != nil && !xray.IsNotFound(err) {
				lg.Warn("导入后清理旧 Xray 账号失败", "email", t.Email, "tag", t.Tag, "err", err)
			}
		}
	})
	exportSvc.SetDetectImportedInstances(func(ctx context.Context, payload *config.ExportPayload) []string {
		var hints []string
		instances, err := xraySvc.List(ctx)
		if err != nil {
			return append(hints, "读取导入实例列表失败: "+err.Error())
		}
		bySlug := map[string]xray.Instance{}
		for _, inst := range instances {
			bySlug[inst.Slug] = inst
		}
		for _, exp := range payload.Instances {
			inst, ok := bySlug[exp.Slug]
			if !ok {
				hints = append(hints, "实例 "+exp.Slug+" 未找到，跳过检测")
				continue
			}
			if !inst.Enabled {
				hints = append(hints, "实例 "+exp.Name+" 已停用，跳过自动检测")
				continue
			}
			if _, err := xraySvc.DetectNodes(ctx, inst.ID); err != nil {
				hints = append(hints, "实例 "+exp.Name+" 自动检测失败: "+err.Error())
			}
		}
		return hints
	})
	exportSvc.SetPostImportRebindReconcile(func(ctx context.Context, _ *config.ExportPayload) []string {
		var hints []string
		if refHints, err := assemblySvc.CheckXrayReferences(ctx); err != nil {
			hints = append(hints, "装配快照 Xray 引用核对失败: "+err.Error())
		} else {
			hints = append(hints, refHints...)
		}
		// best-effort 账号对账：遍历启用实例执行 Reconcile + PushOne，失败不阻断导入任务。
		instances, err := xraySvc.List(ctx)
		if err != nil {
			return append(hints, "读取实例列表失败: "+err.Error())
		}
		for _, inst := range instances {
			if !inst.Enabled {
				continue
			}
			res, err := syncSvc.Reconcile(ctx, inst.ID)
			if err != nil {
				hints = append(hints, fmt.Sprintf("实例 %s 对账失败: %v", inst.Name, err))
				continue
			}
			for _, item := range res.ToPush {
				if err := syncSvc.PushOne(ctx, item); err != nil {
					hints = append(hints, fmt.Sprintf("实例 %s 补推 %s/%s 失败: %v", inst.Name, item.Email, item.InboundTag, err))
				}
			}
		}
		return hints
	})
	backupSvc.SetCredentialCheck(providerTrafficCollector.CaptureSnapshotCredentialCheck)
	registerBackup(engine, backupJobs, backupSchedule, authSvc, trust, mode)
	RegisterSettingsOpsRoutes(engine, &SettingsOpsHandler{
		clearSvc: clearSvc, exportSvc: exportSvc, backupSvc: backupSvc, setupSvc: setupSvc, limiter: limiter,
	}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	// 日志查看（Build3 Step 5）：访问日志查询/清空 + 实时日志流 SSE（短期 Token + 8 连接上限）
	accessLogSvc := log.NewAccessServiceFromProvider(st, lg)
	RegisterLogRoutes(engine, &LogHandler{accessSvc: accessLogSvc, streamSvc: streamSvc, users: users,
		mailLog: activityLog, mailResults: mailResultLog},
		authSvc.SessionMiddleware(), auth.AdminMiddleware())
	// 管理概览与版本归属：聚合只读数据，须在全部依赖服务完成装配后注册。
	RegisterOverviewRoutes(engine, &OverviewHandler{
		cfg: cfg, mode: mode, platformSvc: platformSvc, subSvc: subSvc, nodeSvc: nodeSvc,
		ruleSvc: ruleSvc, shareSvc: shareSvc, poolSvc: poolSvc, proxyGroupSvc: proxyGroupSvc,
		approvalSvc: approvalSvc, adminUserSvc: adminUserSvc, accessSvc: accessLogSvc,
		xraySvc: xraySvc, extSvc: extSvc,
	}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	RegisterVersionOwnerRoutes(engine, &VersionOwnerHandler{
		versionSvc: versionSvc, subSvc: subSvc, ruleSvc: ruleSvc, shareSvc: shareSvc, customSvc: customSvc,
	}, authSvc.SessionMiddleware(), auth.AdminMiddleware())
	if err := registerStatic(engine, dataDir, trust); err != nil {
		mailDispatcher.Stop()
		stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if stopErr := mailResultLog.Stop(stopCtx); stopErr != nil {
			lg.Warn("静态路由装配失败后停止邮件结果日志服务失败", "err", stopErr)
		}
		return nil, err
	}
	return s, nil
}

// NewEmergency 应急模式装配（Build3 Step 6）：仅注册 系统状态/站点信息/应急端点/静态资源（/assets、/public、SPA 回退）；
// 业务 API 与下载端点由 emergencyGate 拦截返回 503；/health 返回 503（Build1 预留注释在此接通）。
// 仅在 main 按 emergency.Detect 分支调用，正常运行时不使用
func NewEmergency(st *store.Store, cfg *config.Service, emSvc *emergency.Service, lg *slog.Logger, mode string, trust *proxytrust.Policy, port, dataDir string) (*Server, error) {
	engine := gin.New()
	if err := applyTrustProxy(engine, trust); err != nil {
		return nil, err
	}
	window := restore.NewWindow(st, nil, dataDir, mode, lg)
	engine.Use(requestLogger(lg), panicRecovery(lg), securityHeaders(), restoreNoStore(), bodyLimitMiddleware(cfg),
		loggerContextMiddleware(lg), debugContextMiddleware(cfg), emergencyGate(), setupInitializationGate(window, nil))
	s := &Server{engine: engine, cfg: cfg, store: st, mode: mode, log: lg,
		httpSrv: newHTTPServer(":"+port, engine, cfg)}
	// /health 应急模式返回 503（docker compose 仅状态展示，不触发重启）
	engine.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "emergency"})
	})
	// 系统状态（emergency 标记 + 触发原因 + 可用能力）；站点信息公开端点
	users := user.NewService(st, cfg, lg)
	authSvc := auth.NewService(cfg, users, lg)
	oidcSvc := oidc.NewService(st, cfg, authSvc, users, mode, lg)
	captchaSvc := captcha.NewService(cfg, lg)
	registerStatus(engine, cfg, users, oidcSvc, captchaSvc, mode, emSvc)
	engine.GET("/api/site/info", func(c *gin.Context) {
		ctx := c.Request.Context()
		name := cfg.EffectiveSiteName(ctx)
		icon := cfg.GetOr(ctx, "site_icon_url")
		OK(c, gin.H{"site_name": name, "icon_url": icon})
	})
	// 应急端点（仅应急模式注册）
	RegisterEmergencyRoutes(engine, &EmergencyHandler{emSvc: emSvc})
	if err := registerStatic(engine, dataDir, trust); err != nil {
		return nil, err
	}
	return s, nil
}

// Engine 暴露 gin 引擎（供各业务域注册路由）
func (s *Server) Engine() *gin.Engine { return s.engine }

// applyTrustProxy auto=仅信任回环+私有网段转发头；on=全信任；off=不信任
func applyTrustProxy(engine *gin.Engine, policy *proxytrust.Policy) error {
	return engine.SetTrustedProxies(policy.TrustedProxies())
}

// loggerContextMiddleware 把当前 Server 实例的 Logger 注入请求上下文；
// response.Fail 等接入层助手经 log.FromContext 使用，不依赖包级全局 logger。
func loggerContextMiddleware(lg *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request = c.Request.WithContext(log.WithLogger(c.Request.Context(), lg))
		c.Next()
	}
}

// debugContextMiddleware 每个请求按所属 Server 的 cfg 实时读取 debug_mode，写入请求上下文；
// response.Fail 只读取当前请求上下文，不使用包级可变回调，保证多 Server 实例隔离。
func debugContextMiddleware(cfg *config.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if embeddedPage(c) {
			c.Next()
			return
		}
		enabled := cfg.GetBool(c.Request.Context(), "debug_mode", false)
		c.Request = c.Request.WithContext(response.WithDebug(c.Request.Context(), enabled))
		c.Next()
	}
}

// requestLogger 方法/路径/状态/耗时；?token= 等敏感值由实例 Logger 的脱敏 Handler 统一处理
func requestLogger(lg *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		requestPath := c.Request.URL.RequestURI()
		if c.FullPath() == config.OidcCallbackPath {
			requestPath = config.OidcCallbackPath
		} else if isRestorePath(c.Request.URL.Path) {
			requestPath = c.FullPath()
			if requestPath == "" {
				requestPath = restorePath
			}
		} else if isBackupsPath(c.Request.URL.Path) {
			requestPath = c.FullPath()
			if requestPath == "" {
				requestPath = backupsPath
			}
		}
		lg.Info("http_request",
			"method", c.Request.Method,
			"path", requestPath,
			"ip", c.ClientIP(),
			"status", c.Writer.Status(),
			"latency_ms", time.Since(start).Milliseconds(),
		)
	}
}

// panicRecovery panic 统一转 500 通用信息（详情仅入实例 Logger）
func panicRecovery(lg *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				lg.Error("panic 恢复", "err", fmt.Sprint(r), "path", c.Request.URL.Path)
				Fail(c, http.StatusInternalServerError, "服务器内部错误")
				c.Abort()
			}
		}()
		c.Next()
	}
}

// StartServices 按数据代次启动并拥有后台服务。停止函数等待本代后台写入收尾。
func (s *Server) StartServices(ctx context.Context) (func() error, error) {
	stopBackground := func() {}
	backupCtx, stopBackupMaintenance := context.WithCancel(ctx)
	backupMaintenanceDone := make(chan struct{})
	backupScheduleDone := make(chan struct{})
	go func() {
		defer close(backupScheduleDone)
		if s.backupSchedule != nil {
			s.backupSchedule.Run(backupCtx)
		}
	}()
	go func() {
		defer close(backupMaintenanceDone)
		if s.backupJobs != nil {
			s.backupJobs.Maintain(backupCtx)
		}
	}()
	stop := sync.OnceValue(func() error {
		stopBackupMaintenance()
		done := s.StopBackups()
		<-backupMaintenanceDone
		<-backupScheduleDone
		stopBackground()
		if s.providerTraffic != nil {
			s.providerTraffic.Stop()
		}
		if done != nil {
			<-done
		}
		if s.mailDispatcher != nil {
			s.mailDispatcher.Stop()
		}
		if s.xrayInstances != nil {
			s.xrayInstances.CloseAll()
		}
		return s.mailResultLog.Stop(context.Background())
	})
	if s.providerTraffic != nil {
		if err := s.providerTraffic.Start(ctx); err != nil {
			return stop, fmt.Errorf("启动服务器剩余流量采集失败: %w", err)
		}
	}
	if s.startBackground != nil {
		stopBackground = s.startBackground()
	}
	return stop, nil
}

// StopBackups 取消快照以释放其业务暂停及在途传输。
func (s *Server) StopBackups() <-chan struct{} {
	if s.backups == nil {
		return nil
	}
	return s.backups.Stop()
}

func (s *Server) BindRestoreTarget() {
	s.restoreWindow.BindTarget(s.store, s.backups)
}

// ServeHTTPUntil 保持同一个监听器，路由随数据代次替换。
func (s *Server) ServeHTTPUntil(ctx context.Context, handler http.Handler) error {
	s.httpSrv.Handler = handler
	errCh := make(chan error, 1)
	go func() { errCh <- s.httpSrv.ListenAndServe() }()
	select {
	case err := <-errCh:
		return fmt.Errorf("HTTP 服务异常退出: %w", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.httpSrv.Shutdown(shutdownCtx); err != nil {
			return errors.Join(fmt.Errorf("优雅退出失败: %w", err), s.httpSrv.Close())
		}
		return nil
	}
}

// Run 启动不需要切换生命周期的独立服务。
func (s *Server) Run(ctx context.Context) (retErr error) {
	stop, err := s.StartServices(ctx)
	defer func() { retErr = errors.Join(retErr, stop()) }()
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil
		}
		return err
	}
	if s.restoreWindow != nil {
		closeLocal, err := s.restoreWindow.ListenLocal()
		if err != nil {
			return fmt.Errorf("启动部署者恢复控制失败: %w", err)
		}
		defer func() { retErr = errors.Join(retErr, closeLocal()) }()
	}
	return s.ServeHTTPUntil(ctx, s.engine)
}

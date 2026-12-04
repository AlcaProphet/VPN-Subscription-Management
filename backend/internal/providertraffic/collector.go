package providertraffic

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

// ResultStatus 是最近一次采集尝试的兼容状态；waiting 由读取时生成。
type ResultStatus string

const (
	// ResultWaiting 表示该平台尚未完成首次采集。
	ResultWaiting ResultStatus = "waiting"
	// ResultOK 表示最近一次采集成功。
	ResultOK ResultStatus = "ok"
	// ResultError 表示最近一次采集失败，旧数值不得回填。
	ResultError ResultStatus = "error"
)

// Result 是某平台最近一次采集结果；不包含实例 ID、绑定修订或凭据。
// Hint 仅供管理端展示，首页映射不得输出；revision 只用于与当前绑定比较，不序列化。
type Result struct {
	HostID        string
	Name          string
	HalfRemaining bool
	Provider      Provider
	Status        ResultStatus
	Remaining     float64
	Used          *float64
	Total         *float64
	Unit          string
	SampledAt     time.Time
	Message       string
	Hint          string
	revision      string
}

// 采集与手动请求的受控错误；Step 4 据此映射站内状态码。
var (
	// ErrCollectorBusy 表示同家已有一条在途请求链。
	ErrCollectorBusy = errors.New("正在采集，请稍后再试")
	// ErrCollectorUnavailable 表示采集服务未运行或已开始停止。
	ErrCollectorUnavailable = errors.New("采集服务不可用")
	// ErrCollectorStopped 表示生命周期已结束，不能重新启动。
	ErrCollectorStopped = errors.New("采集服务已停止")
	// ErrNotReady 表示当前绑定未启用或 Setup／总开关不满足条件。
	ErrNotReady = errors.New("当前绑定未启用")
	// ErrModeUnavailable 表示当前模式不允许管理设置或开始采集。
	ErrModeUnavailable = errors.New("当前模式不可用")
	// ErrDiscarded 表示本轮结果因绑定修订变化或关停而被丢弃。
	ErrDiscarded = errors.New("本轮采集结果已丢弃")
)

// triggerSource 只用于安全日志，不改变采集入口。
type triggerSource string

const (
	triggerStartup triggerSource = "startup"
	triggerCycle   triggerSource = "cycle"
	triggerConfig  triggerSource = "config"
	triggerManual  triggerSource = "manual"
)

type collectorProvider struct {
	upstreamAdapter
	slots chan struct{}
}

type providerState struct {
	busy       bool
	pending    bool
	removed    bool
	generation uint64
	task       *manualCollection
}

type chainOutcome struct {
	result Result
	err    error
}

type manualCollection struct {
	requestCtx context.Context
	revision   collectionRevision
	outcome    chan chainOutcome
	task       *CollectionTask
	generation uint64
}

// collectionRevision 固定绑定身份；手动请求还固定发起时看到的编辑修订。
type collectionRevision struct {
	binding   string
	edit      string
	accountID string
	account   string
}

func revisionFor(binding ProviderBinding) collectionRevision {
	return collectionRevision{binding: binding.Revision, accountID: binding.AccountID, account: binding.accountRevision}
}

func (r collectionRevision) matches(binding ProviderBinding) bool {
	return binding.Revision == r.binding && binding.AccountID == r.accountID && binding.accountRevision == r.account &&
		(r.edit == "" || binding.EditRevision == r.edit)
}

// Collector 是基础模式服务器剩余流量的独立采集服务。
// 启动首轮、站点周期、配置提交后触发和手动触发都复用同一条采集入口；
// 每台主机最多一条在途请求链，各平台独立限并发。
type Collector struct {
	svc *Service
	cfg *config.Service
	log *slog.Logger
	now func() time.Time

	providers map[Provider]*collectorProvider

	// settingsMu 串行化本模块设置提交和调度交接。
	settingsMu sync.Mutex
	deadline   time.Time
	wake       chan struct{}
	newTimer   func(time.Duration) (<-chan time.Time, func())

	mu             sync.Mutex
	running        bool
	stopped        bool
	root           context.Context
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	stopOnce       sync.Once
	state          map[hostKey]*providerState
	accounts       map[string]*accountSession
	tasks          map[string]*CollectionTask
	completedTasks []string

	// testCycle/testOnCycle 仅供包内测试注入可控周期与观察点；生产为零值。
	testCycle   chan time.Time
	testOnCycle func()
}

// NewCollector 构造采集服务；不自动启动，由正常服务装配在 Run 生命周期内调用 Start。
func NewCollector(svc *Service, cfg *config.Service, lg *slog.Logger) *Collector {
	providers := make(map[Provider]*collectorProvider, len(svc.catalog))
	for _, definition := range svc.catalog {
		providers[definition.ID] = &collectorProvider{
			upstreamAdapter: definition.newAdapter(lg),
			slots:           make(chan struct{}, definition.parallelism),
		}
	}
	return &Collector{
		svc:       svc,
		cfg:       cfg,
		log:       lg,
		providers: providers,
		now:       time.Now,
		state:     make(map[hostKey]*providerState),
		wake:      make(chan struct{}, 1),
		newTimer:  collectionTimer,
		accounts:  make(map[string]*accountSession),
		tasks:     make(map[string]*CollectionTask),
	}
}

// Start 安排首轮采集和下一次周期后返回；出站请求在后台执行。
// 重复启动为空操作；停止后不可重新启动。
// ctx 应为正常服务的运行上下文，服务停止时应已取消或由 Stop 取消。
func (c *Collector) Start(ctx context.Context) error {
	c.settingsMu.Lock()
	defer c.settingsMu.Unlock()
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return ErrCollectorStopped
	}
	if c.running {
		c.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	c.running = true
	c.root, c.cancel = context.WithCancel(ctx)
	c.wg.Add(1)
	root := c.root
	c.mu.Unlock()
	c.log.Info("服务器剩余流量采集服务已启动")
	c.scheduleCycle(root, triggerStartup)
	go c.loop(root)
	return nil
}

// Stop 取消运行上下文并等待循环与所有在途链结束；重复调用等待首次停止完成。
func (c *Collector) Stop() {
	c.stopOnce.Do(func() {
		c.mu.Lock()
		c.stopped = true
		c.running = false
		cancel := c.cancel
		c.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		c.wg.Wait()
		c.log.Info("服务器剩余流量采集服务已停止")
	})
}

// SetEnabled 保存总开关，提交后安排符合条件的平台采集。
func (c *Collector) SetEnabled(ctx context.Context, enabled bool) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) { return c.svc.setEnabled(ctx, enabled) })
}

// SaveSiteSettings 提交站点开关和周期，并在必要时重新计时。
func (c *Collector) SaveSiteSettings(ctx context.Context, enabled, homeEnabled bool, intervalMinutes int) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) {
		return c.svc.saveSiteSettings(ctx, enabled, homeEnabled, intervalMinutes)
	})
}

// SaveUsageHost 保存正式版主机；新建停用主机，启用时交接首采。
func (c *Collector) SaveUsageHost(ctx context.Context, in SaveHostInput) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) { return c.svc.saveUsageHost(ctx, in) })
}

// CreateVPSAccountWithHost 在同一事务保存 V.PS 账号和首台停用主机。
func (c *Collector) CreateVPSAccountWithHost(ctx context.Context, name, credential string, in SaveHostInput) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) {
		return c.svc.createVPSAccountWithHost(ctx, name, credential, in)
	})
}

// UpdateVPSAccount 保存账号名称或凭据，换证后安排该账号已启用主机的采集。
func (c *Collector) UpdateVPSAccount(ctx context.Context, id, editRevision, name string, credential CredentialInput) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) {
		return c.svc.updateVPSAccount(ctx, id, editRevision, name, credential)
	})
}

// DeleteVPSAccount 按编辑修订删除没有关联主机的账号。
func (c *Collector) DeleteVPSAccount(ctx context.Context, id, editRevision string) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) { return c.svc.deleteVPSAccount(ctx, id, editRevision) })
}

// SaveBinding 保存单家绑定，提交后按本次实际变更安排采集。
func (c *Collector) SaveBinding(ctx context.Context, in SaveBindingInput) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) { return c.svc.saveBinding(ctx, in) })
}

// ClearBinding 解除单家绑定，提交后清理该修订的内存状态。
func (c *Collector) ClearBinding(ctx context.Context, provider Provider, revision string) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) {
		return c.svc.clearHost(ctx, legacyKey(provider), revision, true)
	})
}

// SaveHost 提交独立主机设置，并安排必要的采集。
func (c *Collector) SaveHost(ctx context.Context, in SaveHostInput) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) { return c.svc.saveHost(ctx, in, false) })
}

// ClearHost 解除指定主机；V.PS 的账号凭据由账号设置管理。
func (c *Collector) ClearHost(ctx context.Context, provider Provider, id, revision string) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) {
		return c.svc.clearHost(ctx, hostKey{provider: provider, id: id}, revision, false)
	})
}

// SaveVPSAccount 保存共享凭据。空凭据表示解除已无主机的账号。
func (c *Collector) SaveVPSAccount(ctx context.Context, revision, credential string) (Settings, error) {
	return c.applySettingsChange(func() (settingsChange, error) {
		return c.svc.saveVPSAccount(ctx, revision, credential)
	})
}

func (c *Collector) applySettingsChange(save func() (settingsChange, error)) (Settings, error) {
	c.settingsMu.Lock()
	defer c.settingsMu.Unlock()
	change, err := save()
	if err != nil {
		return Settings{}, err
	}
	if change.before.Enabled != change.after.Enabled ||
		(change.after.Enabled && change.before.IntervalMinutes != change.after.IntervalMinutes) {
		c.setDeadline(change.after)
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
	c.syncStates(change.after)
	if !change.after.Enabled {
		return change.after, nil
	}
	before := hostBindings(change.before)
	for _, current := range change.after.Hosts {
		previous := before[current.key()]
		if current.Enabled && current.CredentialConfigured &&
			(!change.before.Enabled || !previous.Enabled || previous.Revision != current.Revision) {
			c.trigger(current.key(), triggerConfig)
		}
	}
	return change.after, nil
}

func hostBindings(settings Settings) map[hostKey]ProviderBinding {
	bindings := make(map[hostKey]ProviderBinding, len(settings.Hosts))
	for _, binding := range settings.Hosts {
		bindings[binding.key()] = binding
	}
	return bindings
}

func (c *Collector) syncStates(settings Settings) {
	bindings := hostBindings(settings)
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, state := range c.state {
		binding, exists := bindings[key]
		if !exists {
			state.removed = true
			if !state.busy {
				delete(c.state, key)
			}
		} else {
			state.removed = false
		}
		if !settings.Enabled || !binding.Enabled {
			state.pending = false
			state.generation++
		}
	}
	c.syncAccountSessions(settings)
}

// ManualRefresh 对旧版平台绑定按编辑修订同步采集，上游失败仍通过 Result 返回。
func (c *Collector) ManualRefresh(ctx context.Context, provider Provider, revision string) (Result, error) {
	return c.manualRefresh(ctx, legacyKey(provider), revision)
}

// RefreshHost 采集指定主机，并校验页面提交的主机编辑修订。
func (c *Collector) RefreshHost(ctx context.Context, provider Provider, id, revision string) (Result, error) {
	return c.manualRefresh(ctx, hostKey{provider: provider, id: id}, revision)
}

func (c *Collector) manualRefresh(ctx context.Context, key hostKey, revision string) (Result, error) {
	if err := store.CheckTakeover(ctx, c.svc.store.DB()); err != nil {
		return Result{}, err
	}
	binding, err := c.resolveBinding(ctx, key)
	if err != nil {
		return Result{}, err
	}
	if revision == "" || binding.EditRevision != revision {
		return Result{}, ErrRevisionConflict
	}

	c.mu.Lock()
	root := c.root
	running := c.running
	stopped := c.stopped
	c.mu.Unlock()
	if stopped {
		return Result{}, ErrCollectorStopped
	}
	if !running || root == nil {
		return Result{}, ErrCollectorUnavailable
	}

	chainCtx, cancel := context.WithCancel(root)
	defer cancel()
	stopAfter := context.AfterFunc(ctx, cancel)
	defer stopAfter()

	manual := &manualCollection{
		requestCtx: ctx,
		revision:   revisionFor(binding),
		outcome:    make(chan chainOutcome, 1),
	}
	manual.revision.edit = revision
	if err := c.startHostChain(chainCtx, key, triggerManual, manual); err != nil {
		return Result{}, err
	}

	select {
	case out := <-manual.outcome:
		// 工作链已发布的结果优先交付。仅已受理链的服务关停归为丢弃。
		if out.err != nil && ctx.Err() == nil &&
			(errors.Is(out.err, ErrCollectorUnavailable) || errors.Is(out.err, root.Err())) {
			return Result{}, ErrDiscarded
		}
		return out.result, out.err
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

// Results 返回首页可展示的本地结果；按实时基础模式、Setup、总开关与单家开关过滤。
// 无匹配结果的已启用绑定生成 waiting；本方法从不触发上游请求。
func (c *Collector) Results(ctx context.Context) ([]Result, error) {
	settings, err := c.svc.homeSettings(ctx)
	if err != nil {
		return nil, err
	}
	if !settings.Enabled {
		return []Result{}, nil
	}

	results := make([]Result, 0, len(settings.Hosts))
	for _, binding := range settings.Hosts {
		if !binding.Enabled {
			continue
		}
		result := c.ResultForBinding(binding)
		if result == nil {
			results = append(results, projectResult(binding, Result{Status: ResultWaiting}))
			continue
		}
		results = append(results, *result)
	}
	return results, nil
}

// ResultForRevision 返回旧版绑定的最近结果，供兼容调用方读取。
func (c *Collector) ResultForRevision(provider Provider, revision string) *Result {
	if revision == "" {
		return nil
	}
	snapshot, err := c.svc.latestSnapshot(context.Background(), legacyKey(provider).id, revision)
	if err != nil {
		c.log.Warn("读取服务器流量快照失败", "provider", provider, "err", err)
		return nil
	}
	return resultFromSnapshot(ProviderBinding{Provider: provider, Revision: revision, Latest: snapshot})
}

// ResultForBinding 以当前主机设置显示原始样本的余量。
func (c *Collector) ResultForBinding(binding ProviderBinding) *Result {
	return resultFromSnapshot(binding)
}

func resultFromSnapshot(binding ProviderBinding) *Result {
	snapshot := binding.Latest
	if snapshot == nil {
		return nil
	}
	display := resultForAttempt(binding, snapshot.SampledAt, snapshot.Sample, snapshot.ErrorCategory)
	return &display
}

func resultForAttempt(binding ProviderBinding, at time.Time, sample *TrafficSample, category UpstreamErrorCategory) Result {
	result := Result{revision: binding.Revision}
	if category != "" {
		result.Status = ResultError
		result.Message = category.Message()
		result.Hint = hintFor(category)
	} else {
		result.Status = ResultOK
		result.Remaining = sample.Remaining
		result.Used, result.Total = sample.Used, sample.Total
		result.Unit = sample.Unit
		result.SampledAt = at
	}
	return projectResult(binding, result)
}

func projectResult(binding ProviderBinding, result Result) Result {
	result.Provider = binding.Provider
	result.HostID = binding.ID
	result.Name = binding.Name
	result.HalfRemaining = binding.HalfRemaining
	if result.Status == ResultOK && binding.HalfRemaining {
		result.Remaining /= 2
	}
	return result
}

func collectionTimer(delay time.Duration) (<-chan time.Time, func()) {
	timer := time.NewTimer(delay)
	return timer.C, func() { timer.Stop() }
}

// setDeadline 更新已提交的采集计划，调用方持有 settingsMu。
func (c *Collector) setDeadline(settings Settings) {
	c.deadline = time.Time{}
	if settings.Enabled {
		c.deadline = c.now().Add(time.Duration(settings.IntervalMinutes) * time.Minute)
	}
}

func (c *Collector) loop(ctx context.Context) {
	defer c.wg.Done()
	changed := c.svc.store.TakeoverDone()
	for {
		c.settingsMu.Lock()
		deadline := c.deadline
		c.settingsMu.Unlock()
		var next <-chan time.Time = c.testCycle
		stopTimer := func() {}
		if next == nil && !deadline.IsZero() {
			next, stopTimer = c.newTimer(deadline.Sub(c.now()))
		}
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-c.wake:
			stopTimer()
		case <-changed:
			stopTimer()
			changed = nil
			c.settingsMu.Lock()
			c.scheduleCycle(ctx, triggerStartup)
			c.settingsMu.Unlock()
		case <-next:
			stopTimer()
			c.runCycle(ctx)
		}
	}
}

func (c *Collector) runCycle(ctx context.Context) {
	c.settingsMu.Lock()
	defer c.settingsMu.Unlock()
	if c.testCycle == nil && (c.deadline.IsZero() || c.now().Before(c.deadline)) {
		return
	}
	c.scheduleCycle(ctx, triggerCycle)
}

// scheduleCycle 读取设置并安排本轮请求，调用方持有 settingsMu。
func (c *Collector) scheduleCycle(ctx context.Context, source triggerSource) {
	settings, err := c.svc.GetSettings(ctx)
	if err != nil {
		c.log.Warn("读取流量采集设置失败", "err", err)
		c.deadline = c.now().Add(defaultIntervalMinutes * time.Minute)
	} else {
		c.setDeadline(settings)
		c.syncStates(settings)
		if settings.Enabled {
			for _, binding := range settings.Hosts {
				if binding.Enabled && binding.CredentialConfigured {
					c.trigger(binding.key(), source)
				}
			}
		}
	}
	if c.testOnCycle != nil {
		c.testOnCycle()
	}
}

func (c *Collector) trigger(key hostKey, source triggerSource) {
	if err := store.CheckTakeover(context.Background(), c.svc.store.DB()); err != nil {
		if !errors.Is(err, store.ErrTakeoverPending) {
			c.log.Warn("检查流量采集接管状态失败", "err", err)
		}
		return
	}
	if err := c.startHostChain(nil, key, source, nil); err != nil {
		c.log.Debug("服务器剩余流量触发跳过", "provider", key.provider, "trigger", string(source), "reason", err.Error())
	}
}

func (c *Collector) startHostChain(chainCtx context.Context, key hostKey, source triggerSource, manual *manualCollection) error {
	if !c.svc.SupportsProvider(key.provider) {
		return ErrUnknownProvider
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return ErrCollectorStopped
	}
	if !c.running || c.root == nil || c.root.Err() != nil {
		return ErrCollectorUnavailable
	}
	state := c.stateFor(key)
	if state.removed {
		return ErrNotReady
	}
	if state.busy {
		if source == triggerConfig {
			state.pending = true
			return nil
		}
		return ErrCollectorBusy
	}
	if chainCtx == nil {
		chainCtx = c.root
	}
	c.launchChain(chainCtx, key, source, manual, state)
	return nil
}

func (c *Collector) stateFor(key hostKey) *providerState {
	state := c.state[key]
	if state == nil {
		state = &providerState{}
		c.state[key] = state
	}
	return state
}

// launchChain 在持有 mu 时为主机登记工作，再启动采集链。
func (c *Collector) launchChain(ctx context.Context, key hostKey, source triggerSource, manual *manualCollection, state *providerState) {
	state.busy = true
	c.wg.Add(1)
	go c.runChain(ctx, key, source, manual, state.generation)
}

func (c *Collector) runChain(ctx context.Context, key hostKey, source triggerSource, manual *manualCollection, generation uint64) {
	defer c.wg.Done()
	result, err := c.collect(ctx, key, manual, generation)
	if err != nil && (manual == nil || manual.task != nil) && !expectedChainError(err) {
		c.log.Warn("服务器流量采集失败", "provider", key.provider, "trigger", string(source), "err", err)
	}
	c.finishChain(key, manual, result, err)
	if manual != nil && manual.outcome != nil {
		manual.outcome <- chainOutcome{result: result, err: err}
	}
}

func (c *Collector) finishChain(key hostKey, manual *manualCollection, result Result, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.state[key]
	state.busy = false
	if manual != nil && manual.task != nil {
		c.completeTask(manual, result, err)
		state.task = nil
	}
	canRun := !state.removed && c.running && c.root.Err() == nil
	if next := state.task; next != nil {
		if canRun && state.generation == next.generation {
			c.launchChain(c.root, key, triggerManual, next, state)
			return
		}
		c.completeTask(next, Result{}, ErrDiscarded)
		state.task = nil
	}
	if state.pending && canRun {
		state.pending = false
		c.launchChain(c.root, key, triggerConfig, nil, state)
		return
	}
	delete(c.state, key)
}

func (c *Collector) collect(ctx context.Context, key hostKey, manual *manualCollection, generation uint64) (Result, error) {
	ctx, release, err := c.svc.store.Admission().Background(ctx)
	if err != nil {
		return Result{}, err
	}
	defer release()
	binding, err := c.resolveBinding(ctx, key)
	if err != nil {
		if manual != nil {
			return Result{}, discardOnIneligible(err)
		}
		return Result{}, err
	}
	revision := revisionFor(binding)
	var requestCtx context.Context
	if manual != nil {
		requestCtx = manual.requestCtx
		revision = manual.revision
		if !revision.matches(binding) {
			return Result{}, ErrDiscarded
		}
	}
	check := func() error {
		return c.checkOutbound(ctx, requestCtx, key, revision, manual, generation)
	}

	adapter := c.providers[key.provider]
	var credential string
	var resourceSlot func()
	if adapter.refresh == nil {
		credential, err = c.svc.loadCredential(ctx, key, binding.Revision)
	} else {
		credential, resourceSlot, err = c.accountAccess(ctx, binding, adapter, check)
	}

	var sample TrafficSample
	if err == nil {
		sample, err = adapter.fetch(ctx, binding.InstanceID, credential, resourceSlot, check)
		var upstream *UpstreamError
		if adapter.refresh != nil && errors.As(err, &upstream) && upstream.Category == UpstreamAccessTokenRejected {
			c.clearToken(binding.AccountID, binding.accountRevision, credential)
		}
	}
	if ctxErr := chainContextError(ctx, requestCtx); ctxErr != nil {
		return Result{}, ctxErr
	}

	attemptedAt := c.now().UTC()
	if err == nil {
		return c.publishHost(ctx, requestCtx, key, revision, generation, attemptedAt, &sample, "")
	}
	var upstream *UpstreamError
	if errors.As(err, &upstream) {
		return c.publishHost(ctx, requestCtx, key, revision, generation, attemptedAt, nil, upstream.Category)
	}
	return Result{}, discardOnIneligible(err)
}

func (adapter *collectorProvider) fetch(ctx context.Context, instance, credential string, reserved func(), check func() error) (TrafficSample, error) {
	if reserved != nil {
		defer reserved()
		if err := ctx.Err(); err != nil {
			return TrafficSample{}, err
		}
		return adapter.fetcher.FetchRemaining(ctx, instance, credential)
	}
	release, err := adapter.reserve(ctx)
	if err != nil {
		return TrafficSample{}, err
	}
	defer release()
	if err := check(); err != nil {
		return TrafficSample{}, err
	}
	return adapter.fetcher.FetchRemaining(ctx, instance, credential)
}

func (adapter *collectorProvider) reserve(ctx context.Context) (func(), error) {
	select {
	case adapter.slots <- struct{}{}:
		return func() { <-adapter.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// publishHost 将快照提交与服务停止串行化，提交成功后才返回结果。
func (c *Collector) publishHost(ctx, requestCtx context.Context, key hostKey, revision collectionRevision,
	generation uint64, at time.Time, sample *TrafficSample, category UpstreamErrorCategory) (Result, error) {
	locked := false
	defer func() {
		if locked {
			c.mu.Unlock()
		}
	}()
	binding, err := c.svc.commitCollection(ctx, key, revision, at, sample, category, func() error {
		c.mu.Lock()
		locked = true
		return c.checkChain(ctx, requestCtx, key, generation)
	})
	if err != nil {
		return Result{}, err
	}
	return resultForAttempt(binding, at, sample, category), nil
}

func (c *Collector) checkOutbound(ctx, requestCtx context.Context, key hostKey, revision collectionRevision,
	manual *manualCollection, generation uint64) error {
	if err := store.CheckTakeover(ctx, c.svc.store.DB()); err != nil {
		return err
	}
	binding, err := c.resolveBinding(ctx, key)
	if err != nil {
		return discardOnIneligible(err)
	}
	if !revision.matches(binding) {
		return ErrDiscarded
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkChain(ctx, requestCtx, key, generation); err != nil {
		return err
	}
	if manual != nil && manual.task != nil {
		manual.task.Status = TaskRunning
	}
	return nil
}

// checkChain 在持有 mu 时检查生命周期以及采集链是否跨过停用或暂停。
func (c *Collector) checkChain(ctx, requestCtx context.Context, key hostKey, generation uint64) error {
	if err := chainContextError(ctx, requestCtx); err != nil {
		return err
	}
	if !c.running || c.root.Err() != nil {
		return ErrCollectorUnavailable
	}
	if state := c.state[key]; state != nil && state.generation != generation {
		return ErrDiscarded
	}
	return nil
}

func (c *Collector) resolveBinding(ctx context.Context, key hostKey) (ProviderBinding, error) {
	if !c.svc.SupportsProvider(key.provider) {
		return ProviderBinding{}, ErrUnknownProvider
	}
	if !c.isRunning() {
		return ProviderBinding{}, ErrCollectorUnavailable
	}
	configured, err := c.cfg.GetBoolStrict(ctx, config.KeyConfigured, false)
	if err != nil {
		return ProviderBinding{}, err
	}
	if !configured {
		return ProviderBinding{}, ErrNotReady
	}
	advanced, err := c.cfg.GetBoolStrict(ctx, config.KeyAdvancedMode, false)
	if err != nil {
		return ProviderBinding{}, err
	}
	if advanced {
		return ProviderBinding{}, ErrModeUnavailable
	}
	return readCollectionBinding(ctx, c.svc.store.DB(), key)
}

func (c *Collector) isRunning() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.running && !c.stopped
}

func discardOnIneligible(err error) error {
	if errors.Is(err, ErrNotReady) || errors.Is(err, ErrModeUnavailable) || errors.Is(err, ErrNotBound) {
		return ErrDiscarded
	}
	return err
}

func hintFor(category UpstreamErrorCategory) string {
	switch category {
	case UpstreamUnavailable:
		return "请核对部署出网"
	case UpstreamRateLimited:
		return "请等待下次周期或稍后手动采集"
	case UpstreamMultiplierCheck:
		return "请核对面板与官方口径"
	case UpstreamInvalidData:
		return "请核对服务商响应"
	case UpstreamCredentialRejected:
		return "请重新填写对应凭据"
	case UpstreamAccessTokenRejected:
		return "已作废 Access Token，下轮将重新续期"
	case collectionRotationUnsaved:
		return "续期结果未保存，可能需要重新绑定"
	default:
		return "请稍后重试"
	}
}

// chainContextError 同时检查采集链上下文与手动请求上下文。
// 调用方取消是同步可见的，不能只依赖 AfterFunc 对子上下文的异步传播。
func chainContextError(ctx, requestCtx context.Context) error {
	if requestCtx != nil {
		if err := requestCtx.Err(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func expectedChainError(err error) bool {
	return errors.Is(err, ErrNotReady) ||
		errors.Is(err, ErrModeUnavailable) ||
		errors.Is(err, ErrDiscarded) ||
		errors.Is(err, ErrCollectorUnavailable) ||
		errors.Is(err, ErrCollectorStopped) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

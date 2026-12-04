// server/provider_traffic.go：基础模式云服务商流量站内接口。
// 首页只读本地快照；管理端设置读取本地已提交状态，写入与手动采集统一经采集器交接。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/config"
	"vpn-sub/internal/providertraffic"
)

// providerTrafficSettingsReader 提供已提交的本地设置读取；由 providertraffic.Service 实现。
type providerTrafficSettingsReader interface {
	GetSettings(ctx context.Context) (providertraffic.Settings, error)
	SupportsProvider(providertraffic.Provider) bool
	ProviderCatalog() []providertraffic.ProviderMetadata
}

// providerTrafficCollector 是接入层所需的采集器能力；写入由 Collector 统一完成提交与调度交接。
type providerTrafficCollector interface {
	UsageResults(ctx context.Context) ([]providertraffic.UsageResult, error)
	ResultForBinding(binding providertraffic.ProviderBinding) *providertraffic.Result
	SaveSiteSettings(ctx context.Context, enabled, homeEnabled bool, intervalMinutes int) (providertraffic.Settings, error)
	SaveUsageHost(ctx context.Context, in providertraffic.SaveHostInput) (providertraffic.Settings, error)
	ClearHost(ctx context.Context, provider providertraffic.Provider, id, revision string) (providertraffic.Settings, error)
	CreateVPSAccountWithHost(ctx context.Context, name, credential string, in providertraffic.SaveHostInput) (providertraffic.Settings, error)
	UpdateVPSAccount(ctx context.Context, id, revision, name string, credential providertraffic.CredentialInput) (providertraffic.Settings, error)
	DeleteVPSAccount(ctx context.Context, id, revision string) (providertraffic.Settings, error)
	SubmitHostRefresh(ctx context.Context, provider providertraffic.Provider, id, revision string) (providertraffic.CollectionTask, error)
	HostRefreshTask(provider providertraffic.Provider, id, revision, taskID string) (providertraffic.CollectionTask, error)
}

// ProviderTrafficHandler 服务器剩余流量处理器（结构体 Handler + 依赖注入）。
type ProviderTrafficHandler struct {
	settingsSvc providerTrafficSettingsReader
	collector   providerTrafficCollector
	cfg         *config.Service
}

const (
	providerTrafficHomePath  = "/api/home/provider-traffic"
	providerTrafficAdminPath = "/api/admin/settings/provider-traffic"
)

// RegisterProviderTrafficRoutes 注册兼容读取、旧写刷新提示和正式版管理接口。
func RegisterProviderTrafficRoutes(engine *gin.Engine, h *ProviderTrafficHandler, sessionMW, adminMW gin.HandlerFunc) {
	engine.GET(providerTrafficHomePath, sessionMW, h.home)

	admin := engine.Group(providerTrafficAdminPath, sessionMW, adminMW)
	admin.GET("", h.getSettings)
	admin.PUT("", rejectLegacyProviderTrafficWrite)
	admin.PUT("/:provider", rejectLegacyProviderTrafficWrite)
	admin.DELETE("/:provider", rejectLegacyProviderTrafficWrite)
	admin.POST("/:provider/refresh", rejectLegacyProviderTrafficWrite)
	admin.POST("/hosts/:provider", rejectLegacyProviderTrafficWrite)
	admin.PUT("/hosts/:provider/:host", rejectLegacyProviderTrafficWrite)
	admin.DELETE("/hosts/:provider/:host", rejectLegacyProviderTrafficWrite)
	admin.POST("/hosts/:provider/:host/refresh", rejectLegacyProviderTrafficWrite)
	admin.PUT("/accounts/vps", rejectLegacyProviderTrafficWrite)
	admin.DELETE("/accounts/vps", rejectLegacyProviderTrafficWrite)

	current := admin.Group("/v2", h.requireAvailable)
	current.PUT("", h.saveSiteSettings)
	current.POST("/hosts/:provider", h.saveHost)
	current.PUT("/hosts/:provider/:host", h.saveHost)
	current.DELETE("/hosts/:provider/:host", h.deleteHost)
	current.POST("/hosts/:provider/:host/refresh", h.refreshHost)
	current.GET("/hosts/:provider/:host/refresh/:task", h.hostRefreshTask)
	current.POST("/accounts/vps", h.createVPSAccountWithHost)
	current.PUT("/accounts/vps/:account", h.updateVPSAccount)
	current.DELETE("/accounts/vps/:account", h.deleteVPSAccount)
}

func rejectLegacyProviderTrafficWrite(c *gin.Context) {
	Fail(c, http.StatusConflict, "云服务商流量设置已更新，请刷新页面后重试")
}

// home 从同一次本地读取构造兼容列表和正式版用量。
func (h *ProviderTrafficHandler) home(c *gin.Context) {
	results, err := h.collector.UsageResults(c.Request.Context())
	if err != nil {
		failProviderTrafficInternal(c, err)
		return
	}
	view := providerTrafficHomeView{
		List:  make([]providerTrafficPublicResult, 0, len(results)),
		Usage: make([]providerTrafficUsageView, 0, len(results)),
	}
	for _, result := range results {
		if !result.Paused {
			legacy := providertraffic.Result{
				HostID: result.HostID, Provider: result.Provider, Name: result.Name,
				HalfRemaining: result.HalfRemaining, Status: result.Status, Message: result.Message,
			}
			if result.Status == providertraffic.ResultOK {
				legacy.Remaining, legacy.Unit, legacy.SampledAt = result.Sample.Remaining, result.Sample.Unit, result.SampledAt
			}
			view.List = append(view.List, newProviderTrafficPublicResult(legacy))
		}
		view.Usage = append(view.Usage, providerTrafficUsageView{
			HostID: result.HostID, Provider: string(result.Provider), ProviderLabel: result.ProviderLabel, Name: result.Name,
			HalfRemaining: result.HalfRemaining, Status: string(result.Status), Paused: result.Paused,
			LatestSuccess: newProviderTrafficSampleView(result.Sample, result.SampledAt),
		})
	}
	view.Total = len(view.List)
	OK(c, view)
}

// getSettings 返回基础模式下的两家本地设置与各自最近结果；高级模式/Setup 未完成返回不可用结构。
func (h *ProviderTrafficHandler) getSettings(c *gin.Context) {
	ctx := c.Request.Context()
	available, err := h.available(ctx)
	if err != nil {
		failProviderTrafficInternal(c, err)
		return
	}
	if !available {
		OK(c, emptyProviderTrafficSettings())
		return
	}
	settings, err := h.settingsSvc.GetSettings(ctx)
	if err != nil {
		failProviderTrafficInternal(c, err)
		return
	}
	OK(c, h.settingsView(settings))
}

// saveSiteSettings 提交独立的采集及首页开关和整分钟周期。
func (h *ProviderTrafficHandler) saveSiteSettings(c *gin.Context) {
	fields, ok := parseProviderTrafficFields(c)
	if !ok {
		return
	}
	enabled, enabledOK := providerTrafficBoolField(fields, "enabled")
	homeEnabled, homeOK := providerTrafficBoolField(fields, "home_enabled")
	rawInterval, intervalOK := fields["interval_minutes"]
	var interval int
	if !enabledOK || !homeOK || !intervalOK || isProviderTrafficJSONNull(rawInterval) || json.Unmarshal(rawInterval, &interval) != nil {
		Fail(c, http.StatusBadRequest, "参数校验失败")
		return
	}
	settings, err := h.collector.SaveSiteSettings(c.Request.Context(), enabled, homeEnabled, interval)
	h.respondSettings(c, settings, err)
}

func (h *ProviderTrafficHandler) respondSettings(c *gin.Context, settings providertraffic.Settings, err error) {
	if err != nil {
		failProviderTraffic(c, err)
		return
	}
	OK(c, h.settingsView(settings))
}

// provider 按内置目录校验路径中的平台标识。
func (h *ProviderTrafficHandler) provider(c *gin.Context) (providertraffic.Provider, bool) {
	provider := providertraffic.Provider(c.Param("provider"))
	if !h.settingsSvc.SupportsProvider(provider) {
		Fail(c, http.StatusBadRequest, "未知的服务商")
		return "", false
	}
	return provider, true
}

// available 实时判断当前是否允许使用本功能：Setup 已完成且处于基础模式。
func (h *ProviderTrafficHandler) available(ctx context.Context) (bool, error) {
	configured, err := h.cfg.GetBoolStrict(ctx, config.KeyConfigured, false)
	if err != nil {
		return false, err
	}
	if !configured {
		return false, nil
	}
	advanced, err := h.cfg.GetBoolStrict(ctx, config.KeyAdvancedMode, false)
	if err != nil {
		return false, err
	}
	return !advanced, nil
}

// requireAvailable 在鉴权后为正式管理入口执行实时模式校验。
func (h *ProviderTrafficHandler) requireAvailable(c *gin.Context) {
	available, err := h.available(c.Request.Context())
	if err != nil {
		failProviderTrafficInternal(c, err)
		c.Abort()
		return
	}
	if !available {
		Fail(c, http.StatusForbidden, "当前模式不可用")
		c.Abort()
		return
	}
	c.Next()
}

// settingsView 按目录顺序投影已提交设置；结果只在与当前绑定修订匹配时返回。
func (h *ProviderTrafficHandler) settingsView(settings providertraffic.Settings) providerTrafficSettingsView {
	providers := make([]providerTrafficBindingView, 0, len(settings.Providers))
	for _, binding := range settings.Providers {
		item := providerTrafficBindingView{
			Provider:             string(binding.Provider),
			Enabled:              binding.Enabled,
			CredentialConfigured: binding.CredentialConfigured,
		}
		if binding.InstanceID != "" {
			instanceID := binding.InstanceID
			item.InstanceID = &instanceID
		}
		if binding.EditRevision != "" {
			revision := binding.EditRevision
			item.Revision = &revision
		}
		if binding.InstanceID != "" && binding.Revision != "" {
			if result := h.collector.ResultForBinding(binding); result != nil {
				view := newProviderTrafficAdminResult(*result)
				item.Result = &view
			}
		}
		providers = append(providers, item)
	}
	hosts := make([]providerTrafficHostView, 0, len(settings.Hosts))
	for _, binding := range settings.Hosts {
		host := providerTrafficHostView{
			ID: binding.ID, Provider: string(binding.Provider), Name: binding.Name, Enabled: binding.Enabled,
			AccountID: binding.AccountID, Status: string(providertraffic.ResultWaiting),
			InstanceID: binding.InstanceID, Revision: binding.EditRevision, HalfRemaining: binding.HalfRemaining,
			CredentialConfigured: binding.CredentialConfigured,
		}
		if result := h.collector.ResultForBinding(binding); result != nil {
			view := newProviderTrafficAdminResult(*result)
			host.Result = &view
			host.Status = view.Status
		}
		if latest := binding.Latest; latest != nil {
			host.AttemptedAt = latest.AttemptedAt.UTC().Format(time.RFC3339)
			host.ErrorCategory = latest.ErrorCategory
			if latest.Sample != nil {
				sample := *latest.Sample
				if binding.HalfRemaining {
					sample.Remaining /= 2
				}
				host.LatestSuccess = newProviderTrafficSampleView(&sample, latest.SampledAt)
			}
		}
		hosts = append(hosts, host)
	}
	accounts := make([]providerTrafficVPSAccountView, 0, len(settings.Accounts))
	for _, account := range settings.Accounts {
		accounts = append(accounts, providerTrafficVPSAccountView{
			ID: account.ID, Provider: providertraffic.ProviderVPS, Name: account.Name,
			Revision: account.EditRevision, CredentialConfigured: account.CredentialConfigured,
		})
	}
	return providerTrafficSettingsView{
		Available:       true,
		Enabled:         settings.Enabled,
		HomeEnabled:     settings.HomeEnabled,
		IntervalMinutes: settings.IntervalMinutes,
		MinInterval:     providertraffic.MinIntervalMinutes,
		MaxInterval:     providertraffic.MaxIntervalMinutes,
		Catalog:         h.settingsSvc.ProviderCatalog(),
		Accounts:        accounts,
		Providers:       providers,
		Hosts:           hosts,
		VPSAccount:      providerTrafficAccountView{Configured: settings.VPSRevision != "", Revision: settings.VPSRevision},
	}
}

// emptyProviderTrafficSettings 是模式不可用时的固定响应。
func emptyProviderTrafficSettings() providerTrafficSettingsView {
	return providerTrafficSettingsView{
		Providers: []providerTrafficBindingView{}, Hosts: []providerTrafficHostView{},
		Catalog: []providertraffic.ProviderMetadata{}, Accounts: []providerTrafficVPSAccountView{},
	}
}

// providerTrafficSettingsView 是对外 Settings 结构。
type providerTrafficSettingsView struct {
	HomeEnabled     bool                               `json:"home_enabled"`
	IntervalMinutes int                                `json:"interval_minutes"`
	MinInterval     int                                `json:"min_interval_minutes"`
	MaxInterval     int                                `json:"max_interval_minutes"`
	Catalog         []providertraffic.ProviderMetadata `json:"catalog"`
	Accounts        []providerTrafficVPSAccountView    `json:"accounts"`
	Available       bool                               `json:"available"`
	Enabled         bool                               `json:"enabled"`
	Providers       []providerTrafficBindingView       `json:"providers"`
	Hosts           []providerTrafficHostView          `json:"hosts"`
	VPSAccount      providerTrafficAccountView         `json:"vps_account"`
}

type providerTrafficHomeView struct {
	List  []providerTrafficPublicResult `json:"list"`
	Total int                           `json:"total"`
	Usage []providerTrafficUsageView    `json:"usage"`
}

type providerTrafficUsageView struct {
	HostID        string                     `json:"host_id"`
	Name          string                     `json:"name"`
	Provider      string                     `json:"provider"`
	ProviderLabel string                     `json:"provider_label"`
	HalfRemaining bool                       `json:"half_remaining"`
	Status        string                     `json:"status"`
	Paused        bool                       `json:"paused"`
	LatestSuccess *providerTrafficSampleView `json:"latest_success"`
}

type providerTrafficSampleView struct {
	Remaining float64  `json:"remaining"`
	Used      *float64 `json:"used,omitempty"`
	Total     *float64 `json:"total,omitempty"`
	Unit      string   `json:"unit"`
	SampledAt string   `json:"sampled_at"`
}

func newProviderTrafficSampleView(sample *providertraffic.TrafficSample, sampledAt time.Time) *providerTrafficSampleView {
	if sample == nil {
		return nil
	}
	return &providerTrafficSampleView{
		Remaining: sample.Remaining, Used: sample.Used, Total: sample.Total, Unit: sample.Unit,
		SampledAt: sampledAt.UTC().Format(time.RFC3339),
	}
}

// providerTrafficBindingView 是单家对外设置；凭据只以保存标记表示。
type providerTrafficBindingView struct {
	Provider             string                          `json:"provider"`
	Enabled              bool                            `json:"enabled"`
	InstanceID           *string                         `json:"instance_id"`
	Revision             *string                         `json:"revision"`
	CredentialConfigured bool                            `json:"credential_configured"`
	Result               *providerTrafficAdminResultView `json:"result"`
}

// providerTrafficPublicResult 是首页可见的结果字段，不包含 hint、实例、修订或凭据。
type providerTrafficPublicResult struct {
	HostID        string   `json:"host_id,omitempty"`
	Name          string   `json:"name,omitempty"`
	HalfRemaining bool     `json:"half_remaining,omitempty"`
	Provider      string   `json:"provider"`
	Status        string   `json:"status"`
	Remaining     *float64 `json:"remaining,omitempty"`
	Unit          string   `json:"unit,omitempty"`
	SampledAt     string   `json:"sampled_at,omitempty"`
	Message       string   `json:"message,omitempty"`
}

// providerTrafficAdminResultView 是管理端结果，可在错误时附安全操作提示。
type providerTrafficAdminResultView struct {
	HostID        string   `json:"host_id,omitempty"`
	Name          string   `json:"name,omitempty"`
	HalfRemaining bool     `json:"half_remaining,omitempty"`
	Provider      string   `json:"provider"`
	Status        string   `json:"status"`
	Remaining     *float64 `json:"remaining,omitempty"`
	Unit          string   `json:"unit,omitempty"`
	SampledAt     string   `json:"sampled_at,omitempty"`
	Message       string   `json:"message,omitempty"`
	Hint          string   `json:"hint,omitempty"`
}

// newProviderTrafficPublicResult 按状态只输出合同允许的公共字段。
func newProviderTrafficPublicResult(result providertraffic.Result) providerTrafficPublicResult {
	view := providerTrafficPublicResult{Provider: string(result.Provider), Status: string(result.Status),
		HostID: result.HostID, Name: result.Name, HalfRemaining: result.HalfRemaining}
	switch result.Status {
	case providertraffic.ResultOK:
		remaining := result.Remaining
		view.Remaining = &remaining
		view.Unit = result.Unit
		view.SampledAt = result.SampledAt.UTC().Format(time.RFC3339)
	case providertraffic.ResultError:
		view.Message = result.Message
	}
	return view
}

// newProviderTrafficAdminResult 在公共字段基础上仅对错误结果追加 hint。
func newProviderTrafficAdminResult(result providertraffic.Result) providerTrafficAdminResultView {
	public := newProviderTrafficPublicResult(result)
	view := providerTrafficAdminResultView{
		HostID: public.HostID, Name: public.Name, HalfRemaining: public.HalfRemaining,
		Provider:  public.Provider,
		Status:    public.Status,
		Remaining: public.Remaining,
		Unit:      public.Unit,
		SampledAt: public.SampledAt,
		Message:   public.Message,
	}
	if result.Status == providertraffic.ResultError {
		view.Hint = result.Hint
	}
	return view
}

// parseProviderTrafficFields 要求完整请求体只有一个 JSON 对象。
func parseProviderTrafficFields(c *gin.Context) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	decoder := json.NewDecoder(c.Request.Body)
	err := decoder.Decode(&fields)
	var whitespaceOnly bool
	if err == nil {
		whitespaceOnly, err = providerTrafficJSONTail(io.MultiReader(decoder.Buffered(), c.Request.Body))
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		Fail(c, http.StatusRequestEntityTooLarge, "请求体过大")
		return nil, false
	}
	if err != nil || fields == nil || !whitespaceOnly {
		Fail(c, http.StatusBadRequest, "参数校验失败")
		return nil, false
	}
	return fields, true
}

// providerTrafficJSONTail 以固定缓冲区检查 JSON 空白，读到 EOF 或现有请求体上限。
func providerTrafficJSONTail(tail io.Reader) (bool, error) {
	var buffer [4096]byte
	whitespaceOnly := true
	for {
		n, err := tail.Read(buffer[:])
		if whitespaceOnly && len(bytes.Trim(buffer[:n], " \t\r\n")) != 0 {
			whitespaceOnly = false
		}
		if errors.Is(err, io.EOF) {
			return whitespaceOnly, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// providerTrafficBoolField 要求字段存在且为 JSON 布尔值；null 视为无效。
func providerTrafficBoolField(fields map[string]json.RawMessage, key string) (bool, bool) {
	raw, ok := fields[key]
	if !ok || isProviderTrafficJSONNull(raw) {
		return false, false
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, false
	}
	return value, true
}

// providerTrafficStringField 要求字符串字段存在且不是 null；空串交给业务层校验。
func providerTrafficStringField(fields map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := fields[key]
	if !ok || isProviderTrafficJSONNull(raw) {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

// providerTrafficRevisionField 要求 revision 字段显式存在；null 映射为首次绑定。
func providerTrafficRevisionField(fields map[string]json.RawMessage) (*string, bool) {
	raw, ok := fields["revision"]
	if !ok {
		return nil, false
	}
	if isProviderTrafficJSONNull(raw) {
		return nil, true
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, false
	}
	return &value, true
}

// providerTrafficCredentialField 区分省略、null 与字符串；空串/纯空白由业务层拒绝。
func providerTrafficCredentialField(fields map[string]json.RawMessage) (providertraffic.CredentialInput, bool) {
	raw, ok := fields["credential"]
	if !ok {
		return providertraffic.CredentialInput{Omitted: true}, true
	}
	input := providertraffic.CredentialInput{}
	if isProviderTrafficJSONNull(raw) {
		input.Null = true
		return input, true
	}
	if err := json.Unmarshal(raw, &input.Value); err != nil {
		return providertraffic.CredentialInput{}, false
	}
	return input, true
}

func isProviderTrafficJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// failProviderTraffic 将业务错误映射为冻结合同的站内状态码；未知错误按 500 通用正文。
func failProviderTraffic(c *gin.Context, err error) {
	if failTakeover(c, err) {
		return
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		Fail(c, http.StatusRequestEntityTooLarge, "请求体过大")
		return
	}
	switch {
	case errors.Is(err, providertraffic.ErrUnknownProvider):
		Fail(c, http.StatusBadRequest, "未知的服务商")
	case errors.Is(err, providertraffic.ErrInvalidInstanceID),
		errors.Is(err, providertraffic.ErrInvalidCredential),
		errors.Is(err, providertraffic.ErrCredentialRequired),
		errors.Is(err, providertraffic.ErrInvalidHostName), errors.Is(err, providertraffic.ErrInvalidAccountName),
		errors.Is(err, providertraffic.ErrInvalidInterval):
		Fail(c, http.StatusBadRequest, err.Error())
	case errors.Is(err, providertraffic.ErrDuplicateInstance), errors.Is(err, providertraffic.ErrVPSHostsExist),
		errors.Is(err, providertraffic.ErrVPSAccountRequired), errors.Is(err, providertraffic.ErrVPSSharedCredential),
		errors.Is(err, providertraffic.ErrDuplicateVPSToken):
		Fail(c, http.StatusConflict, err.Error())
	case errors.Is(err, providertraffic.ErrRevisionConflict):
		Fail(c, http.StatusConflict, "绑定修订冲突")
	case errors.Is(err, providertraffic.ErrCollectorBusy):
		Fail(c, http.StatusConflict, err.Error())
	case errors.Is(err, providertraffic.ErrNotReady):
		Fail(c, http.StatusConflict, "当前绑定未启用")
	case errors.Is(err, providertraffic.ErrDiscarded):
		Fail(c, http.StatusConflict, "本轮采集结果已丢弃")
	case errors.Is(err, providertraffic.ErrCollectionTaskNotFound):
		Fail(c, http.StatusNotFound, "未找到该采集任务")
	case errors.Is(err, providertraffic.ErrCollectorUnavailable):
		FailSanitized(c, http.StatusServiceUnavailable, "采集服务不可用", nil)
	case errors.Is(err, providertraffic.ErrModeUnavailable):
		Fail(c, http.StatusForbidden, "当前模式不可用")
	default:
		failProviderTrafficInternal(c, err)
	}
}

// failProviderTrafficInternal 对本地读写或生命周期故障返回固定通用正文。
func failProviderTrafficInternal(c *gin.Context, err error) {
	FailSanitized(c, http.StatusInternalServerError, "服务器内部错误", err)
}

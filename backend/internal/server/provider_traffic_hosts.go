package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/providertraffic"
	"vpn-sub/internal/response"
)

type providerTrafficHostView struct {
	ID                   string                                `json:"id"`
	Provider             string                                `json:"provider"`
	Name                 string                                `json:"name"`
	Enabled              bool                                  `json:"enabled"`
	InstanceID           string                                `json:"instance_id"`
	Revision             string                                `json:"revision"`
	HalfRemaining        bool                                  `json:"half_remaining"`
	CredentialConfigured bool                                  `json:"credential_configured"`
	Result               *providerTrafficAdminResultView       `json:"result"`
	AccountID            string                                `json:"account_id,omitempty"`
	Status               string                                `json:"status"`
	AttemptedAt          string                                `json:"attempted_at,omitempty"`
	ErrorCategory        providertraffic.UpstreamErrorCategory `json:"error_category,omitempty"`
	LatestSuccess        *providerTrafficSampleView            `json:"latest_success"`
}

type providerTrafficAccountView struct {
	Configured bool   `json:"configured"`
	Revision   string `json:"revision"`
}

type providerTrafficVPSAccountView struct {
	ID                   string                   `json:"id"`
	Provider             providertraffic.Provider `json:"provider"`
	Name                 string                   `json:"name"`
	Revision             string                   `json:"revision"`
	CredentialConfigured bool                     `json:"credential_configured"`
}

type providerTrafficTaskView struct {
	ID            string                               `json:"id"`
	HostID        string                               `json:"host_id"`
	Provider      providertraffic.Provider             `json:"provider"`
	Revision      string                               `json:"revision"`
	Status        providertraffic.CollectionTaskStatus `json:"status"`
	Result        *providerTrafficAdminResultView      `json:"result,omitempty"`
	LatestSuccess *providerTrafficSampleView           `json:"latest_success,omitempty"`
}

func (h *ProviderTrafficHandler) saveHost(c *gin.Context) {
	provider, ok := h.provider(c)
	if !ok {
		return
	}
	fields, ok := parseProviderTrafficFields(c)
	if !ok {
		return
	}
	in, ok := providerTrafficHostInput(c, fields, provider, c.Param("host"))
	if !ok {
		return
	}
	settings, err := h.collector.SaveUsageHost(c.Request.Context(), in)
	h.respondSettings(c, settings, err)
}

// providerTrafficHostInput 解析主机字段。新建时允许省略 enabled 和 revision。
func providerTrafficHostInput(c *gin.Context, fields map[string]json.RawMessage, provider providertraffic.Provider, id string) (providertraffic.SaveHostInput, bool) {
	name, nameOK := providerTrafficStringField(fields, "name")
	instance, instanceOK := providerTrafficStringField(fields, "instance_id")
	half, halfOK := providerTrafficBoolField(fields, "half_remaining")
	enabled, enabledOK := providerTrafficBoolField(fields, "enabled")
	revision, revisionOK := providerTrafficRevisionField(fields)
	credential, credentialOK := providerTrafficCredentialField(fields)
	accountID, accountOK := providerTrafficStringField(fields, "account_id")
	if _, exists := fields["account_id"]; !exists {
		accountOK = true
	}
	if id == "" {
		if _, exists := fields["enabled"]; !exists {
			enabledOK = true
		}
		if _, exists := fields["revision"]; !exists {
			revisionOK = true
		}
	}
	if !nameOK || !instanceOK || !halfOK || !enabledOK || !revisionOK || !credentialOK || !accountOK {
		Fail(c, http.StatusBadRequest, "参数校验失败")
		return providertraffic.SaveHostInput{}, false
	}
	return providertraffic.SaveHostInput{
		Provider: provider, ID: id, AccountID: accountID, Name: name, InstanceID: instance,
		Enabled: enabled, HalfRemaining: half, Revision: revision, Credential: credential,
	}, true
}

func (h *ProviderTrafficHandler) deleteHost(c *gin.Context) {
	provider, ok := h.provider(c)
	if !ok {
		return
	}
	revision, ok := requireProviderTrafficRevision(c)
	if !ok {
		return
	}
	settings, err := h.collector.ClearHost(c.Request.Context(), provider, c.Param("host"), revision)
	h.respondSettings(c, settings, err)
}

func (h *ProviderTrafficHandler) refreshHost(c *gin.Context) {
	provider, ok := h.provider(c)
	if !ok {
		return
	}
	revision, ok := requireProviderTrafficRevision(c)
	if !ok {
		return
	}
	task, err := h.collector.SubmitHostRefresh(c.Request.Context(), provider, c.Param("host"), revision)
	if err != nil {
		failProviderTraffic(c, err)
		return
	}
	c.JSON(http.StatusAccepted, response.Response{Data: newProviderTrafficTaskView(task)})
}

func (h *ProviderTrafficHandler) hostRefreshTask(c *gin.Context) {
	revision := c.Query("revision")
	if strings.TrimSpace(revision) == "" {
		Fail(c, http.StatusBadRequest, "参数校验失败")
		return
	}
	provider := providertraffic.Provider(c.Param("provider"))
	task, err := h.collector.HostRefreshTask(provider, c.Param("host"), revision, c.Param("task"))
	if err != nil {
		failProviderTraffic(c, err)
		return
	}
	OK(c, newProviderTrafficTaskView(task))
}

func newProviderTrafficTaskView(task providertraffic.CollectionTask) providerTrafficTaskView {
	view := providerTrafficTaskView{
		ID: task.ID, HostID: task.HostID, Provider: task.Provider,
		Revision: task.EditRevision, Status: task.Status,
	}
	switch task.Status {
	case providertraffic.TaskSucceeded:
		result := newProviderTrafficAdminResult(task.Result)
		view.Result = &result
		view.LatestSuccess = newProviderTrafficSampleView(&providertraffic.TrafficSample{
			Remaining: task.Result.Remaining, Used: task.Result.Used, Total: task.Result.Total, Unit: task.Result.Unit,
		}, task.Result.SampledAt)
	case providertraffic.TaskFailed:
		result := newProviderTrafficAdminResult(task.Result)
		if result.Status == "" {
			result.Status = string(providertraffic.ResultError)
			result.Message = "服务器流量采集失败"
		}
		view.Result = &result
	}
	return view
}

func requireProviderTrafficRevision(c *gin.Context) (string, bool) {
	fields, ok := parseProviderTrafficFields(c)
	if !ok {
		return "", false
	}
	revision, ok := providerTrafficStringField(fields, "revision")
	if !ok || len(fields) != 1 || strings.TrimSpace(revision) == "" {
		Fail(c, http.StatusBadRequest, "参数校验失败")
		return "", false
	}
	return revision, true
}

func (h *ProviderTrafficHandler) createVPSAccountWithHost(c *gin.Context) {
	fields, ok := parseProviderTrafficFields(c)
	if !ok {
		return
	}
	name, nameOK := providerTrafficStringField(fields, "name")
	credential, credentialOK := providerTrafficStringField(fields, "credential")
	var host map[string]json.RawMessage
	if !nameOK || !credentialOK || json.Unmarshal(fields["host"], &host) != nil || host == nil {
		Fail(c, http.StatusBadRequest, "参数校验失败")
		return
	}
	in, ok := providerTrafficHostInput(c, host, providertraffic.ProviderVPS, "")
	if !ok {
		return
	}
	if !in.Credential.Omitted {
		failProviderTraffic(c, providertraffic.ErrInvalidCredential)
		return
	}
	settings, err := h.collector.CreateVPSAccountWithHost(c.Request.Context(), name, credential, in)
	h.respondSettings(c, settings, err)
}

func (h *ProviderTrafficHandler) updateVPSAccount(c *gin.Context) {
	fields, ok := parseProviderTrafficFields(c)
	if !ok {
		return
	}
	name, nameOK := providerTrafficStringField(fields, "name")
	revision, revisionOK := providerTrafficStringField(fields, "revision")
	credential, credentialOK := providerTrafficCredentialField(fields)
	if !nameOK || !revisionOK || strings.TrimSpace(revision) == "" || !credentialOK {
		Fail(c, http.StatusBadRequest, "参数校验失败")
		return
	}
	settings, err := h.collector.UpdateVPSAccount(c.Request.Context(), c.Param("account"), revision, name, credential)
	h.respondSettings(c, settings, err)
}

func (h *ProviderTrafficHandler) deleteVPSAccount(c *gin.Context) {
	revision, ok := requireProviderTrafficRevision(c)
	if !ok {
		return
	}
	settings, err := h.collector.DeleteVPSAccount(c.Request.Context(), c.Param("account"), revision)
	h.respondSettings(c, settings, err)
}

package providerquota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

const (
	cpaQuotaReadPath = "/v8/management/extensions/quota-read"

	openRouterOfficialOrigin = "https://openrouter.ai"
	openDesignOfficialOrigin = "https://amr-api.open-design.ai"
	maxQuotaJobPollAttempts  = 8
)

// JSONGetter 抽象受控 HTTP JSON 读取，便于 SSRF 客户端执行与单测桩替换。
type JSONGetter func(ctx context.Context, rawURL string, headers map[string]string) (int, http.Header, map[string]any, error)

// AdapterFetcher 根据来源类型分发至 Manager 独立加密凭据直连、订阅扩展接口或 CPA quota-read。
type AdapterFetcher struct {
	authority    cpaext.GatewayExtensionAuthority
	vault        *SecretVault
	httpClient   *http.Client
	directGetter JSONGetter
	nowFunc      func() time.Time
	pollWait     time.Duration
	sampleSeq    atomic.Uint64

	// Only for package-internal unit tests; never populated from user ExtraConfig.
	testOriginOverrides map[string]string
}

// NewAdapterFetcher 创建多源额度抓取器。
func NewAdapterFetcher(authority cpaext.GatewayExtensionAuthority, vault *SecretVault, httpClient *http.Client) *AdapterFetcher {
	if httpClient == nil {
		httpClient = NewSafeHTTPClient(defaultDirectFetchTimeout)
	}
	f := &AdapterFetcher{
		authority:  authority,
		vault:      vault,
		httpClient: httpClient,
		nowFunc:    func() time.Time { return time.Now().UTC() },
		pollWait:   150 * time.Millisecond,
	}
	f.directGetter = f.doDirectJSONGet
	return f
}

// Fetch executes a single live collection and returns a normalized FetchResult
// distinguishing upstream ObservedAtMS, local CollectedAtMS, CPA JobID, and
// direct single-round-trip SampleID.
func (f *AdapterFetcher) Fetch(ctx context.Context, serverID, bindingRev string, cfg ProviderQuotaConfig) (FetchResult, error) {
	source := strings.ToLower(strings.TrimSpace(cfg.Source))
	nowMS := f.nowFunc().UTC().UnixMilli()

	// 1. Registered Wave 3 coding subscription quota adapters.
	if subProvider, ok := LookupSubscriptionProvider(source); ok {
		res, err := subProvider.FetchSubscriptionQuota(ctx, SubscriptionQuotaRequest{
			ServerID:    serverID,
			TargetKind:  cfg.TargetKind,
			TargetID:    cfg.TargetID,
			BindingRev:  bindingRev,
			ChannelID:   source,
			AccountID:   cfg.AccountID,
			ExtraConfig: cfg.ExtraConfig,
		})
		if res.CollectedAtMS == 0 {
			res.CollectedAtMS = nowMS
		}
		res.Source = source
		res.TargetKind = cfg.TargetKind
		res.TargetID = cfg.TargetID
		res.BindingRev = bindingRev
		res.CanSumKeys = false
		if err == nil {
			NormalizeMetrics(res.Metrics)
		}
		return res, err
	}
	if source == SourceSubscription {
		if ch, ok := cfg.ExtraConfig["channel_id"].(string); ok && strings.TrimSpace(ch) != "" {
			if subProvider, found := LookupSubscriptionProvider(ch); found {
				res, err := subProvider.FetchSubscriptionQuota(ctx, SubscriptionQuotaRequest{
					ServerID:    serverID,
					TargetKind:  cfg.TargetKind,
					TargetID:    cfg.TargetID,
					BindingRev:  bindingRev,
					ChannelID:   strings.TrimSpace(ch),
					AccountID:   cfg.AccountID,
					ExtraConfig: cfg.ExtraConfig,
				})
				if res.CollectedAtMS == 0 {
					res.CollectedAtMS = nowMS
				}
				res.Source = SourceSubscription
				res.TargetKind = cfg.TargetKind
				res.TargetID = cfg.TargetID
				res.BindingRev = bindingRev
				res.CanSumKeys = false
				if err == nil {
					NormalizeMetrics(res.Metrics)
				}
				return res, err
			}
		}
	}

	// 2. Direct Manager-side encrypted credential sources.
	switch source {
	case SourceOpenRouterAccount:
		return f.fetchOpenRouterAccount(ctx, serverID, bindingRev, cfg)
	case SourceOpenDesign:
		return f.fetchOpenDesign(ctx, serverID, bindingRev, cfg)
	case SourceNewAPIUser:
		return f.fetchNewAPIUser(ctx, serverID, bindingRev, cfg)
	}

	// 3. CPA /v8/management/extensions/quota-read sources.
	return f.fetchViaCPAQuotaRead(ctx, serverID, bindingRev, cfg)
}

func (f *AdapterFetcher) nextDirectSampleID(source, targetID string, collectedAtMS int64, hdr http.Header) string {
	reqID := cpaext.ExtractSafeRequestID(hdr, nil)
	if reqID != "" {
		return fmt.Sprintf("direct:%s:%s:%s", source, targetID, reqID)
	}
	seq := f.sampleSeq.Add(1)
	return fmt.Sprintf("direct:%s:%s:%d:%d", source, targetID, collectedAtMS, seq)
}

func (f *AdapterFetcher) fetchOpenRouterAccount(ctx context.Context, serverID, bindingRev string, cfg ProviderQuotaConfig) (FetchResult, error) {
	nowMS := f.nowFunc().UTC().UnixMilli()
	res := FetchResult{
		Source:        SourceOpenRouterAccount,
		TargetKind:    cfg.TargetKind,
		TargetID:      cfg.TargetID,
		BindingRev:    bindingRev,
		CollectedAtMS: nowMS,
		CanSumKeys:    false,
	}
	secret, err := f.resolveConfigSecret(ctx, serverID, cfg)
	if err != nil {
		res.ErrorCode = "secret_unavailable"
		res.ErrorMessage = "未配置或无法解密 OpenRouter Management Key"
		return res, err
	}
	origin := openRouterOfficialOrigin
	if custom := f.testOriginOverrides[SourceOpenRouterAccount]; custom != "" {
		origin = strings.TrimRight(custom, "/")
	}
	status, hdr, body, err := f.directGetter(ctx, origin+"/api/v1/credits", map[string]string{
		"Authorization": "Bearer " + secret,
	})
	res.InnerHTTPStatus = status
	res.RetryAfterSeconds = parseRetryAfterHeader(hdr)
	if err != nil {
		res.ErrorCode = "upstream_request_failed"
		res.ErrorMessage = cpaext.SanitizeLegacyErrorText(RedactSecrets(err.Error(), secret))
		return res, errors.New(res.ErrorMessage)
	}
	if status < 200 || status >= 300 {
		proj := cpaext.ProjectManagementError(status, hdr, nil, "upstream_http_error", nowMS)
		res.ErrorCode = proj.Code
		res.ErrorMessage = proj.Summary()
		return res, errors.New(res.ErrorMessage)
	}
	metrics, parseErr := ParseOpenRouterAccountPayload(body)
	if parseErr != nil {
		res.ErrorCode = "schema_mismatch"
		res.ErrorMessage = parseErr.Error()
		return res, parseErr
	}
	NormalizeMetrics(metrics)
	collectedMS := f.nowFunc().UTC().UnixMilli()
	res.CollectedAtMS = collectedMS
	res.SampleID = f.nextDirectSampleID(SourceOpenRouterAccount, cfg.TargetID, collectedMS, hdr)
	res.Complete = true
	res.Metrics = metrics
	res.WalletID = "openrouter-account:" + cfg.SecretRefID
	return res, nil
}

func (f *AdapterFetcher) fetchOpenDesign(ctx context.Context, serverID, bindingRev string, cfg ProviderQuotaConfig) (FetchResult, error) {
	nowMS := f.nowFunc().UTC().UnixMilli()
	res := FetchResult{
		Source:        SourceOpenDesign,
		TargetKind:    cfg.TargetKind,
		TargetID:      cfg.TargetID,
		BindingRev:    bindingRev,
		CollectedAtMS: nowMS,
		CanSumKeys:    false,
	}
	workspaceID := strings.TrimSpace(cfg.WorkspaceID)
	if !isSafeResourceID(workspaceID) {
		res.ErrorCode = "invalid_workspace_id"
		res.ErrorMessage = "OpenDesign 需要有效的 workspace_id"
		return res, errors.New(res.ErrorMessage)
	}
	cookie, err := f.resolveConfigSecret(ctx, serverID, cfg)
	if err != nil {
		res.ErrorCode = "secret_unavailable"
		res.ErrorMessage = "未配置或无法解密 OpenDesign Cookie"
		return res, err
	}
	origin := openDesignOfficialOrigin
	if custom := f.testOriginOverrides[SourceOpenDesign]; custom != "" {
		origin = strings.TrimRight(custom, "/")
	}
	headers := map[string]string{
		"Cookie":              cookie,
		"x-vela-workspace-id": workspaceID,
	}
	idStatus, idHdr, idBody, err := f.directGetter(ctx, origin+"/api/v1/workspaces/current", headers)
	res.InnerHTTPStatus = idStatus
	res.RetryAfterSeconds = parseRetryAfterHeader(idHdr)
	if err != nil {
		res.ErrorCode = "upstream_request_failed"
		res.ErrorMessage = cpaext.SanitizeLegacyErrorText(RedactSecrets(err.Error(), cookie))
		return res, errors.New(res.ErrorMessage)
	}
	if idStatus < 200 || idStatus >= 300 {
		proj := cpaext.ProjectManagementError(idStatus, idHdr, nil, "upstream_http_error", nowMS)
		res.ErrorCode = proj.Code
		res.ErrorMessage = proj.Summary()
		return res, errors.New(res.ErrorMessage)
	}
	if strVal(idBody["workspaceId"]) != workspaceID || strings.TrimSpace(strVal(idBody["workspaceMemberId"])) == "" {
		res.ErrorCode = "workspace_mismatch"
		res.ErrorMessage = "OpenDesign 工作空间或成员身份不匹配"
		return res, errors.New(res.ErrorMessage)
	}

	usageStatus, usageHdr, usageBody, err := f.directGetter(
		ctx,
		origin+"/api/v1/workspaces/"+url.PathEscape(workspaceID)+"/billing/coding-plan-usage",
		headers,
	)
	res.InnerHTTPStatus = usageStatus
	if ra := parseRetryAfterHeader(usageHdr); ra > res.RetryAfterSeconds {
		res.RetryAfterSeconds = ra
	}
	if err != nil {
		res.ErrorCode = "upstream_request_failed"
		res.ErrorMessage = cpaext.SanitizeLegacyErrorText(RedactSecrets(err.Error(), cookie))
		return res, errors.New(res.ErrorMessage)
	}
	if usageStatus < 200 || usageStatus >= 300 {
		proj := cpaext.ProjectManagementError(usageStatus, usageHdr, nil, "upstream_http_error", nowMS)
		res.ErrorCode = proj.Code
		res.ErrorMessage = proj.Summary()
		return res, errors.New(res.ErrorMessage)
	}
	metrics, parseErr := ParseOpenDesignPayload(workspaceID, strVal(idBody["workspaceMemberId"]), usageBody)
	if parseErr != nil {
		res.ErrorCode = "schema_mismatch"
		res.ErrorMessage = parseErr.Error()
		return res, parseErr
	}
	NormalizeMetrics(metrics)
	collectedMS := f.nowFunc().UTC().UnixMilli()
	res.CollectedAtMS = collectedMS
	res.SampleID = f.nextDirectSampleID(SourceOpenDesign, cfg.TargetID, collectedMS, usageHdr)
	res.Complete = true
	res.Metrics = metrics
	res.WalletID = "opendesign:" + workspaceID
	res.Metadata = map[string]any{
		"workspace_id":        workspaceID,
		"workspace_member_id": strVal(idBody["workspaceMemberId"]),
	}
	return res, nil
}

func (f *AdapterFetcher) fetchNewAPIUser(ctx context.Context, serverID, bindingRev string, cfg ProviderQuotaConfig) (FetchResult, error) {
	nowMS := f.nowFunc().UTC().UnixMilli()
	res := FetchResult{
		Source:        SourceNewAPIUser,
		TargetKind:    cfg.TargetKind,
		TargetID:      cfg.TargetID,
		BindingRev:    bindingRev,
		CollectedAtMS: nowMS,
		CanSumKeys:    false,
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.CustomEndpoint), "/")
	if custom := f.testOriginOverrides[SourceNewAPIUser]; custom != "" {
		endpoint = strings.TrimRight(custom, "/")
	} else {
		var valErr error
		endpoint, valErr = ValidateCustomEndpointURL(endpoint)
		if valErr != nil {
			res.ErrorCode = "invalid_endpoint"
			res.ErrorMessage = valErr.Error()
			return res, valErr
		}
	}
	token, err := f.resolveConfigSecret(ctx, serverID, cfg)
	if err != nil {
		res.ErrorCode = "secret_unavailable"
		res.ErrorMessage = "未配置或无法解密 NewAPI User Access Token"
		return res, err
	}
	headers := map[string]string{
		"Authorization": "Bearer " + token,
	}
	if userID := strings.TrimSpace(cfg.AccountID); userID != "" {
		headers["New-Api-User"] = userID
		headers["Rix-Api-User"] = userID
		headers["Veloera-User"] = userID
	}
	status, hdr, body, err := f.directGetter(ctx, endpoint+"/api/user/self", headers)
	res.InnerHTTPStatus = status
	res.RetryAfterSeconds = parseRetryAfterHeader(hdr)
	if err != nil {
		res.ErrorCode = "upstream_request_failed"
		res.ErrorMessage = cpaext.SanitizeLegacyErrorText(RedactSecrets(err.Error(), token))
		return res, errors.New(res.ErrorMessage)
	}
	if status < 200 || status >= 300 {
		proj := cpaext.ProjectManagementError(status, hdr, nil, "upstream_http_error", nowMS)
		res.ErrorCode = proj.Code
		res.ErrorMessage = proj.Summary()
		return res, errors.New(res.ErrorMessage)
	}
	var quotaPerUnit *big.Rat
	if rateStr, ok := cfg.ExtraConfig["quota_per_unit"].(string); ok && strings.TrimSpace(rateStr) != "" {
		if r, rErr := ParseDecimal(rateStr); rErr == nil && r.Sign() > 0 {
			quotaPerUnit = r
		}
	}
	metrics, parseErr := ParseNewAPIUserPayload(body, quotaPerUnit)
	if parseErr != nil {
		res.ErrorCode = "schema_mismatch"
		res.ErrorMessage = parseErr.Error()
		return res, parseErr
	}
	NormalizeMetrics(metrics)
	collectedMS := f.nowFunc().UTC().UnixMilli()
	res.CollectedAtMS = collectedMS
	res.SampleID = f.nextDirectSampleID(SourceNewAPIUser, cfg.TargetID, collectedMS, hdr)
	res.Complete = true
	res.Metrics = metrics
	res.WalletID = "newapi-user:" + endpoint + ":" + strings.TrimSpace(cfg.AccountID)
	return res, nil
}

func (f *AdapterFetcher) fetchViaCPAQuotaRead(ctx context.Context, serverID, bindingRev string, cfg ProviderQuotaConfig) (FetchResult, error) {
	nowMS := f.nowFunc().UTC().UnixMilli()
	res := FetchResult{
		Source:        strings.ToLower(strings.TrimSpace(cfg.Source)),
		TargetKind:    cfg.TargetKind,
		TargetID:      cfg.TargetID,
		BindingRev:    bindingRev,
		CollectedAtMS: nowMS,
		CanSumKeys:    !IsSharedWalletSource(cfg.Source),
	}
	if f.authority == nil {
		res.ErrorCode = "authority_unavailable"
		res.ErrorMessage = "CPA 网关扩展权威未配置"
		return res, cpaext.ErrAuthorityNotConfigured
	}

	extraParams := map[string]string{}
	for k, v := range cfg.ExtraConfig {
		if s, ok := v.(string); ok {
			extraParams[k] = s
		}
	}
	wireReq := cpaext.QuotaReadRequestDTO{
		Source:        res.Source,
		TargetKind:    cfg.TargetKind,
		TargetID:      cfg.TargetID,
		BindingRev:    bindingRev,
		AccountID:     cfg.AccountID,
		WorkspaceID:   cfg.WorkspaceID,
		CustomBaseURL: cfg.CustomEndpoint,
		ExtraParams:   extraParams,
	}
	if hosts, ok := cfg.ExtraConfig["allowed_hosts"].([]any); ok {
		for _, h := range hosts {
			if hs, ok := h.(string); ok && strings.TrimSpace(hs) != "" {
				wireReq.AllowedHosts = append(wireReq.AllowedHosts, strings.TrimSpace(hs))
			}
		}
	} else if hostsStr, ok := cfg.ExtraConfig["allowed_hosts"].([]string); ok {
		wireReq.AllowedHosts = append(wireReq.AllowedHosts, hostsStr...)
	}

	reqBody, err := json.Marshal(wireReq)
	if err != nil {
		return res, err
	}

	resp, err := f.authority.Do(ctx, cpaext.ManagementRequest{
		Method: http.MethodPost,
		Path:   cpaQuotaReadPath,
		Body:   reqBody,
	})
	if err != nil {
		res.ErrorCode = "cpa_management_error"
		res.ErrorMessage = err.Error()
		return res, err
	}
	if resp.StatusCode == http.StatusNotFound {
		res.ErrorCode = "cpa_quota_read_unsupported"
		res.ErrorMessage = "当前 CPA 实例不支持 /v8/management/extensions/quota-read"
		return res, errors.New(res.ErrorMessage)
	}
	if resp.StatusCode == http.StatusConflict {
		var dto cpaext.QuotaReadResponseDTO
		if errDec := json.Unmarshal(resp.Body, &dto); errDec == nil &&
			(strings.EqualFold(dto.ErrorCode, "binding_rev_mismatch") || strings.EqualFold(dto.Status, "binding_rev_mismatch")) {
			res.BindingRev = strings.TrimSpace(dto.BindingRev)
			res.ErrorCode = "binding_rev_mismatch"
			res.ErrorMessage = cpaext.StaticErrorHint(http.StatusConflict, "binding_rev_mismatch")
			return res, fmt.Errorf("%w: expected=%q got=%q", cpaext.ErrBindingRevMismatch, bindingRev, dto.BindingRev)
		}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		res.ErrorCode = fmt.Sprintf("cpa_http_%d", resp.StatusCode)
		res.ErrorMessage = fmt.Sprintf("CPA quota-read 返回 HTTP %d", resp.StatusCode)
		return res, errors.New(res.ErrorMessage)
	}

	var dto cpaext.QuotaReadResponseDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		res.ErrorCode = "decode_error"
		res.ErrorMessage = "解析 CPA quota-read 响应失败"
		return res, err
	}

	// If CPA returns 202 async job, poll GET /v8/management/extensions/quota-read/:id
	// a bounded number of times and reject mismatched/stale job_id responses (V16).
	if (resp.StatusCode == http.StatusAccepted || dto.Status == "pending" || dto.Status == "running") && dto.JobID != "" {
		expectedJobID := strings.TrimSpace(dto.JobID)
		for i := 0; i < maxQuotaJobPollAttempts; i++ {
			if f.pollWait > 0 {
				timer := time.NewTimer(f.pollWait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return res, ctx.Err()
				case <-timer.C:
				}
			}
			pollResp, pollErr := f.authority.Do(ctx, cpaext.ManagementRequest{
				Method: http.MethodGet,
				Path:   cpaQuotaReadPath + "/" + url.PathEscape(expectedJobID),
			})
			if pollErr != nil {
				res.ErrorCode = "cpa_poll_error"
				res.ErrorMessage = pollErr.Error()
				return res, pollErr
			}
			if pollResp.StatusCode == http.StatusOK || pollResp.StatusCode == http.StatusAccepted {
				var nextDTO cpaext.QuotaReadResponseDTO
				if err := json.Unmarshal(pollResp.Body, &nextDTO); err == nil {
					if gotID := strings.TrimSpace(nextDTO.JobID); gotID != "" && gotID != expectedJobID {
						res.ErrorCode = "stale_async_job_id"
						res.ErrorMessage = fmt.Sprintf("polled job_id %q does not match requested job_id %q", gotID, expectedJobID)
						return res, errors.New(res.ErrorMessage)
					}
					dto = nextDTO
					if dto.Status != "pending" && dto.Status != "running" {
						break
					}
				}
			}
		}
		if dto.Status == "pending" || dto.Status == "running" {
			res.ErrorCode = "async_job_incomplete"
			res.ErrorMessage = "async quota-read job did not reach terminal state within poll budget"
			return res, errors.New(res.ErrorMessage)
		}
	}

	// Verify instance and binding revision, rejecting explicit binding_rev_mismatch or drift.
	if strings.EqualFold(dto.Status, "binding_rev_mismatch") || strings.EqualFold(dto.ErrorCode, "binding_rev_mismatch") {
		res.BindingRev = strings.TrimSpace(dto.BindingRev)
		res.ErrorCode = "binding_rev_mismatch"
		res.ErrorMessage = cpaext.StaticErrorHint(http.StatusConflict, "binding_rev_mismatch")
		return res, fmt.Errorf("%w: expected=%q got=%q", cpaext.ErrBindingRevMismatch, bindingRev, dto.BindingRev)
	}
	if serverID != "" && dto.ServerID != "" && dto.ServerID != serverID {
		return res, fmt.Errorf("%w: expected=%q got=%q", cpaext.ErrServerIDMismatch, serverID, dto.ServerID)
	}
	if bindingRev != "" && dto.BindingRev != "" && dto.BindingRev != bindingRev {
		res.ErrorCode = "binding_rev_mismatch"
		res.ErrorMessage = fmt.Sprintf("binding_rev drifted from %q to %q", bindingRev, dto.BindingRev)
		return res, fmt.Errorf("%w: expected=%q got=%q", cpaext.ErrBindingRevMismatch, bindingRev, dto.BindingRev)
	}
	if dto.BindingRev != "" {
		res.BindingRev = strings.TrimSpace(dto.BindingRev)
	}

	res.JobID = strings.TrimSpace(dto.JobID)
	res.CollectedAtMS = f.nowFunc().UTC().UnixMilli()
	if dto.ObservedAtUnixMS > 0 {
		res.ObservedAtMS = dto.ObservedAtUnixMS
	}
	res.InnerHTTPStatus = dto.InnerHTTPStatus
	res.RetryAfterSeconds = dto.RetryAfterSeconds
	res.Complete = dto.Complete
	res.ErrorCode = dto.ErrorCode
	if res.ErrorCode == "" && dto.InnerHTTPStatus >= 400 {
		res.ErrorCode = fmt.Sprintf("http_%d", dto.InnerHTTPStatus)
	}
	res.ErrorMessage = cpaext.SanitizeLegacyErrorText(dto.ErrorMessage)
	res.Metadata = dto.Metadata

	if dto.Metadata != nil {
		if hb, ok := dto.Metadata["hard_block"].(bool); ok {
			res.HardBlock = hb
		}
		if wid, ok := dto.Metadata["wallet_id"].(string); ok {
			res.WalletID = wid
		}
		if cs, ok := dto.Metadata["can_sum_keys"].(bool); ok {
			res.CanSumKeys = cs
		}
	}

	if dto.Status != "ok" && dto.Status != "completed" && dto.Status != "" {
		if res.ErrorMessage == "" {
			res.ErrorMessage = fmt.Sprintf("上游查账状态异常: %s", dto.Status)
		}
		return res, errors.New(res.ErrorMessage)
	}
	if dto.InnerHTTPStatus >= 400 {
		if res.ErrorMessage == "" {
			res.ErrorMessage = fmt.Sprintf("上游查账返回 HTTP %d", dto.InnerHTTPStatus)
		}
		return res, errors.New(res.ErrorMessage)
	}

	metrics := make([]QuotaMetricItem, 0, len(dto.Metrics))
	for _, m := range dto.Metrics {
		metrics = append(metrics, QuotaMetricItem{
			Key:               m.Key,
			Label:             m.Label,
			Kind:              m.Kind,
			Pool:              m.Pool,
			Currency:          m.Currency,
			Unit:              m.Unit,
			Period:            m.Period,
			Total:             m.Total,
			Used:              m.Used,
			Remaining:         m.Remaining,
			UsedPercent:       m.UsedPercent,
			Unlimited:         m.Unlimited,
			ResetAtMS:         m.ResetAtMS,
			ResetAfterSeconds: m.ResetAfterSeconds,
			ExpiresAtMS:       m.ExpiresAtMS,
			ModelScope:        m.ModelScope,
			Status:            m.Status,
			Note:              m.Note,
		})
	}
	NormalizeMetrics(metrics)
	res.Metrics = metrics
	return res, nil
}

func (f *AdapterFetcher) resolveConfigSecret(ctx context.Context, serverID string, cfg ProviderQuotaConfig) (string, error) {
	if f.vault == nil {
		return "", ErrSecretMasterKeyRequired
	}
	refID := strings.TrimSpace(cfg.SecretRefID)
	if refID == "" {
		refID = CanonicalSecretRefID(serverID, cfg.TargetID, cfg.Source)
	}
	return f.vault.ResolvePlaintext(ctx, refID, serverID, cfg.Source)
}

func (f *AdapterFetcher) doDirectJSONGet(ctx context.Context, rawURL string, headers map[string]string) (int, http.Header, map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := f.httpClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxDirectResponseBytes))
		_ = res.Body.Close()
	}()
	bodyBytes, err := io.ReadAll(io.LimitReader(res.Body, maxDirectResponseBytes+1))
	if err != nil {
		return res.StatusCode, res.Header.Clone(), nil, err
	}
	if len(bodyBytes) > maxDirectResponseBytes {
		return res.StatusCode, res.Header.Clone(), nil, errors.New("upstream quota response exceeds limit")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return res.StatusCode, res.Header.Clone(), nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(string(bodyBytes)))
	dec.UseNumber()
	var parsed map[string]any
	if err := dec.Decode(&parsed); err != nil || parsed == nil {
		return res.StatusCode, res.Header.Clone(), nil, ErrSchemaMismatch
	}
	return res.StatusCode, res.Header.Clone(), parsed, nil
}

// --- 全部 4 大类来源的原生 JSON 解析与定点归一化器 ---

// ParseDeepSeekPayload 解析 DeepSeek /user/balance 响应，保留总余额、赠金(bonus)与充值(paid)分项。
func ParseDeepSeekPayload(b map[string]any) ([]QuotaMetricItem, error) {
	infos := sliceVal(b["balance_infos"])
	if len(infos) == 0 {
		return nil, ErrSchemaMismatch
	}
	out := make([]QuotaMetricItem, 0, len(infos)*3)
	seen := map[string]bool{}
	for _, raw := range infos {
		x := mapVal(raw)
		currency := strings.ToUpper(strings.TrimSpace(strVal(x["currency"])))
		totalRat, ok := ratVal(x["total_balance"])
		if currency == "" || !ok || seen[currency] {
			return nil, ErrSchemaMismatch
		}
		seen[currency] = true
		grantedRat, hasGranted := ratVal(x["granted_balance"])
		toppedRat, hasTopped := ratVal(x["topped_up_balance"])

		// 主可消费余额（充值 + 赠金合计），保留分项明细。
		noteParts := make([]string, 0, 2)
		if hasTopped {
			noteParts = append(noteParts, fmt.Sprintf("充值 %s %s", FormatDecimal(toppedRat), currency))
		}
		if hasGranted {
			noteParts = append(noteParts, fmt.Sprintf("赠金 %s %s", FormatDecimal(grantedRat), currency))
		}
		out = append(out, QuotaMetricItem{
			Key:       "balance." + currency,
			Label:     "可消费余额 · " + currency,
			Kind:      KindBalance,
			Pool:      PoolShared,
			Currency:  currency,
			Unit:      currency,
			Remaining: DecimalPtr(totalRat),
			Note:      strings.Join(noteParts, " / "),
		})
		if hasTopped {
			out = append(out, QuotaMetricItem{
				Key:       "balance." + currency + ".paid",
				Label:     "充值余额 · " + currency,
				Kind:      KindBalance,
				Pool:      PoolPaid,
				Currency:  currency,
				Unit:      currency,
				Remaining: DecimalPtr(toppedRat),
			})
		}
		if hasGranted {
			out = append(out, QuotaMetricItem{
				Key:       "balance." + currency + ".bonus",
				Label:     "赠送余额 · " + currency,
				Kind:      KindBalance,
				Pool:      PoolBonus,
				Currency:  currency,
				Unit:      currency,
				Remaining: DecimalPtr(grantedRat),
			})
		}
	}
	return out, nil
}

// ParseSiliconFlowPayload 解析硅基流动 /v1/user/info 响应，保留总余额、充值与赠金分项。
func ParseSiliconFlowPayload(b map[string]any) ([]QuotaMetricItem, error) {
	data := mapVal(b["data"])
	if data == nil {
		data = b
	}
	totalRat, hasTotal := ratVal(data["totalBalance"])
	chargeRat, hasCharge := ratVal(data["chargeBalance"])
	bonusRat, hasBonus := ratVal(data["balance"])
	if !hasTotal {
		if hasCharge || hasBonus {
			totalRat = DecimalAdd(chargeRat, bonusRat)
			hasTotal = true
		}
	}
	if !hasTotal {
		return nil, ErrSchemaMismatch
	}
	out := []QuotaMetricItem{
		{
			Key:       "balance.CNY",
			Label:     "可消费余额 · CNY",
			Kind:      KindBalance,
			Pool:      PoolShared,
			Currency:  "CNY",
			Unit:      "CNY",
			Remaining: DecimalPtr(totalRat),
		},
	}
	if hasCharge {
		out = append(out, QuotaMetricItem{
			Key:       "balance.CNY.paid",
			Label:     "充值余额 · CNY",
			Kind:      KindBalance,
			Pool:      PoolPaid,
			Currency:  "CNY",
			Unit:      "CNY",
			Remaining: DecimalPtr(chargeRat),
		})
	}
	if hasBonus {
		out = append(out, QuotaMetricItem{
			Key:       "balance.CNY.bonus",
			Label:     "赠金余额 · CNY",
			Kind:      KindBalance,
			Pool:      PoolBonus,
			Currency:  "CNY",
			Unit:      "CNY",
			Remaining: DecimalPtr(bonusRat),
		})
	}
	return out, nil
}

// ParseMoonshotPayload 解析 Moonshot /v1/users/me/balance 响应，保留现金与代金券分项。
func ParseMoonshotPayload(b map[string]any) ([]QuotaMetricItem, error) {
	data := mapVal(b["data"])
	if data == nil {
		data = b
	}
	availRat, hasAvail := ratVal(data["available_balance"])
	cashRat, hasCash := ratVal(data["cash_balance"])
	voucherRat, hasVoucher := ratVal(data["voucher_balance"])
	if !hasAvail {
		if hasCash || hasVoucher {
			availRat = DecimalAdd(cashRat, voucherRat)
			hasAvail = true
		}
	}
	if !hasAvail {
		return nil, ErrSchemaMismatch
	}
	out := []QuotaMetricItem{
		{
			Key:       "balance.CNY",
			Label:     "可用总余额 · CNY",
			Kind:      KindBalance,
			Pool:      PoolShared,
			Currency:  "CNY",
			Unit:      "CNY",
			Remaining: DecimalPtr(availRat),
		},
	}
	if hasCash {
		out = append(out, QuotaMetricItem{
			Key:       "balance.CNY.paid",
			Label:     "现金余额 · CNY",
			Kind:      KindBalance,
			Pool:      PoolPaid,
			Currency:  "CNY",
			Unit:      "CNY",
			Remaining: DecimalPtr(cashRat),
		})
	}
	if hasVoucher {
		out = append(out, QuotaMetricItem{
			Key:       "balance.CNY.bonus",
			Label:     "代金券余额 · CNY",
			Kind:      KindBalance,
			Pool:      PoolBonus,
			Currency:  "CNY",
			Unit:      "CNY",
			Remaining: DecimalPtr(voucherRat),
		})
	}
	return out, nil
}

// ParseOpenRouterKeyPayload 解析 OpenRouter /api/v1/key（单 Key 限额与今日展示费用）。
// 未设限额时保持 Total/Remaining=nil（未知，绝不误判为 0）。
func ParseOpenRouterKeyPayload(b map[string]any) ([]QuotaMetricItem, error) {
	d := mapVal(b["data"])
	if d == nil {
		return nil, ErrSchemaMismatch
	}
	limitRat, hasLimit := ratVal(d["limit"])
	remRat, hasRem := ratVal(d["limit_remaining"])
	if hasLimit && limitRat.Sign() < 0 {
		return nil, ErrSchemaMismatch
	}
	keyMetric := QuotaMetricItem{
		Key:      "key.quota",
		Label:    "当前 Key 周期额度",
		Kind:     KindCredits,
		Pool:     PoolKey,
		Currency: "USD",
		Unit:     "USD",
		Period:   strVal(d["limit_reset"]),
		Note:     "单 Key 限额仅作用于当前 Key；未返回上限时保持未知。",
	}
	if hasLimit {
		keyMetric.Total = DecimalPtr(limitRat)
	}
	if hasRem {
		keyMetric.Remaining = DecimalPtr(remRat)
	}
	out := []QuotaMetricItem{keyMetric}
	if dailyRat, ok := ratVal(d["usage_daily"]); ok && dailyRat.Sign() >= 0 {
		out = append(out, QuotaMetricItem{
			Key:      "cost.today",
			Label:    "今日报告费用",
			Kind:     KindCost,
			Pool:     PoolKey,
			Currency: "USD",
			Unit:     "USD",
			Period:   "UTC 今日",
			Used:     DecimalPtr(dailyRat),
			Note:     "仅展示消费，永不触发熔断。",
		})
	}
	return out, nil
}

// ParseOpenRouterAccountPayload 解析 OpenRouter /api/v1/credits（账户共享 Credits 池）。
func ParseOpenRouterAccountPayload(b map[string]any) ([]QuotaMetricItem, error) {
	d := mapVal(b["data"])
	if d == nil {
		return nil, ErrSchemaMismatch
	}
	totalRat, okTotal := ratVal(d["total_credits"])
	usedRat, okUsed := ratVal(d["total_usage"])
	if !okTotal || !okUsed || totalRat.Sign() < 0 || usedRat.Sign() < 0 {
		return nil, ErrSchemaMismatch
	}
	remRat := DecimalSub(totalRat, usedRat)
	return []QuotaMetricItem{
		{
			Key:       "account.credits",
			Label:     "账户 Credits",
			Kind:      KindCredits,
			Pool:      PoolShared,
			Currency:  "USD",
			Unit:      "USD",
			Total:     DecimalPtr(totalRat),
			Used:      DecimalPtr(usedRat),
			Remaining: DecimalPtr(remRat),
		},
	}, nil
}

// ParseOpenCodePayload 解析 OpenCode /zen/go/v1/usage 窗口指标。
func ParseOpenCodePayload(b map[string]any) ([]QuotaMetricItem, error) {
	usage := mapVal(b["usage"])
	if usage == nil {
		return nil, ErrSchemaMismatch
	}
	out := make([]QuotaMetricItem, 0, 3)
	for _, w := range [][2]string{{"rolling", "5 小时窗口"}, {"weekly", "周窗口"}, {"monthly", "月窗口"}} {
		if usage[w[0]] == nil {
			continue
		}
		x := mapVal(usage[w[0]])
		if x == nil {
			return nil, ErrSchemaMismatch
		}
		pct, okPct := floatVal(x["percent"])
		resetMS, okReset := resetMSVal(x["resetsAt"])
		if !okReset || (okPct && (pct < 0 || pct > 100)) {
			return nil, ErrSchemaMismatch
		}
		item := QuotaMetricItem{
			Key:       "window." + w[0],
			Label:     w[1],
			Kind:      KindWindow,
			Pool:      PoolPrimary,
			Unit:      "%",
			ResetAtMS: &resetMS,
		}
		if okPct {
			item.UsedPercent = &pct
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil, ErrSchemaMismatch
	}
	return out, nil
}

// ParseOpenCodeAllowancePayload 解析 OpenCode /api/go/status 原始 microCents 计量器。
func ParseOpenCodeAllowancePayload(b map[string]any) ([]QuotaMetricItem, error) {
	meters := sliceVal(b["meters"])
	if len(meters) == 0 {
		return nil, ErrSchemaMismatch
	}
	out := make([]QuotaMetricItem, 0, len(meters))
	for i, raw := range meters {
		x := mapVal(raw)
		if x == nil {
			return nil, ErrSchemaMismatch
		}
		limitRat, _ := ratVal(x["limitMicroCents"])
		usedRat, _ := ratVal(x["usedMicroCents"])
		remRat, _ := ratVal(x["remainingMicroCents"])
		item := QuotaMetricItem{
			Key:       fmt.Sprintf("meter.%d", i),
			Label:     "allowance · " + strVal(x["kind"]),
			Kind:      KindCredits,
			Pool:      PoolPrimary,
			Unit:      "microCents",
			Total:     DecimalPtr(limitRat),
			Used:      DecimalPtr(usedRat),
			Remaining: DecimalPtr(remRat),
			Note:      "保留服务方原始单位。",
		}
		if ms, ok := resetMSVal(x["resetsAt"]); ok {
			item.ResetAtMS = &ms
		}
		out = append(out, item)
	}
	return out, nil
}

// ParseCommandCodePayload 解析 CommandCode /alpha/billing/credits 5h/周窗口。
func ParseCommandCodePayload(b map[string]any) ([]QuotaMetricItem, error) {
	if b["success"] == false {
		return nil, ErrSchemaMismatch
	}
	windows := mapVal(b["windowLimits"])
	if windows == nil {
		windows = mapVal(mapVal(b["credits"])["windowLimits"])
	}
	if windows == nil {
		return nil, ErrSchemaMismatch
	}
	out := make([]QuotaMetricItem, 0, 2)
	for _, w := range [][2]string{{"fiveHour", "5 小时窗口"}, {"weekly", "周窗口"}} {
		x := mapVal(windows[w[0]])
		if x == nil {
			continue
		}
		totalRat, hasTotal := ratVal(x["limit"])
		if !hasTotal {
			totalRat, hasTotal = ratVal(x["cap"])
		}
		usedRat, hasUsed := ratVal(x["used"])
		remRat, hasRem := ratVal(x["remaining"])
		if !hasTotal && !hasUsed && !hasRem {
			continue
		}
		item := QuotaMetricItem{
			Key:       "window." + w[0],
			Label:     w[1],
			Kind:      KindWindow,
			Pool:      PoolPrimary,
			Unit:      "credits",
			Total:     DecimalPtr(totalRat),
			Used:      DecimalPtr(usedRat),
			Remaining: DecimalPtr(remRat),
		}
		if ms, ok := resetMSVal(x["reset"]); ok {
			item.ResetAtMS = &ms
		} else if ms, ok := resetMSVal(x["resetAt"]); ok {
			item.ResetAtMS = &ms
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil, ErrSchemaMismatch
	}
	return out, nil
}

// ParseOpenDesignPayload 解析 OpenDesign coding-plan-usage 5h/7d 积分窗口。
func ParseOpenDesignPayload(workspaceID, memberID string, b map[string]any) ([]QuotaMetricItem, error) {
	if b["workspaceId"] != nil && strVal(b["workspaceId"]) != workspaceID {
		return nil, errors.New("额度数据属于其他工作空间")
	}
	if b["eligible"] == false {
		return nil, errors.New("当前工作空间成员无 Design Plan 套餐")
	}
	if b["eligible"] != true {
		return nil, ErrSchemaMismatch
	}
	out := make([]QuotaMetricItem, 0, 2)
	seen := map[string]bool{}
	for _, raw := range sliceVal(b["windows"]) {
		x := mapVal(raw)
		id := strings.TrimSpace(strVal(x["policyId"]))
		dur, okDur := floatVal(x["durationSeconds"])
		limitRat, okLimit := ratVal(x["limitCredits"])
		remRat, okRem := ratVal(x["remainingCredits"])
		if id == "" || seen[id] || !okDur || dur <= 0 || math.Trunc(dur) != dur || !okLimit || limitRat.Sign() <= 0 || !okRem {
			return nil, ErrSchemaMismatch
		}
		seen[id] = true
		label := ""
		switch int64(dur) {
		case 18000:
			label = "5 小时窗口"
		case 604800:
			label = "7 天窗口"
		default:
			continue
		}
		item := QuotaMetricItem{
			Key:       "window." + id,
			Label:     label,
			Kind:      KindWindow,
			Pool:      PoolPrimary,
			Unit:      "credits",
			Total:     DecimalPtr(limitRat),
			Remaining: DecimalPtr(remRat),
			Period:    fmt.Sprintf("工作空间 %s · 成员 %s", workspaceID, memberID),
		}
		if x["resetsAt"] != nil && strVal(x["resetsAt"]) != "" {
			ms, okReset := resetMSVal(x["resetsAt"])
			if !okReset {
				return nil, ErrSchemaMismatch
			}
			item.ResetAtMS = &ms
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil, errors.New("服务方未返回 5 小时或 7 天额度窗口")
	}
	return out, nil
}

// ParseNewAPITokenPayload 解析 NewAPI / OneAPI / Veloera 令牌级 billing/subscription + usage。
func ParseNewAPITokenPayload(subBody, usageBody map[string]any) ([]QuotaMetricItem, error) {
	if subBody == nil {
		return nil, ErrSchemaMismatch
	}
	unlimited, _ := subBody["unlimited_quota"].(bool)
	hardLimit, hasHard := ratVal(subBody["hard_limit_usd"])
	if !hasHard {
		hardLimit, hasHard = ratVal(subBody["system_hard_limit_usd"])
	}
	if unlimited {
		return []QuotaMetricItem{
			{
				Key:       "token.quota",
				Label:     "令牌额度",
				Kind:      KindCredits,
				Pool:      PoolKey,
				Currency:  "USD",
				Unit:      "USD",
				Unlimited: true,
				Status:    MetricStatusUnlimited,
				Note:      "无限令牌仅展示，永不自动冷却。",
			},
		}, nil
	}
	if !hasHard {
		return nil, ErrSchemaMismatch
	}
	var usedRat *big.Rat
	if usageBody != nil {
		if totalUsage, ok := ratVal(usageBody["total_usage"]); ok {
			// NewAPI /v1/dashboard/billing/usage 的 total_usage 单位为美分（1/100 USD）。
			usedRat = new(big.Rat).Quo(totalUsage, big.NewRat(100, 1))
		}
	}
	var remRat *big.Rat
	if usedRat != nil {
		remRat = DecimalSub(hardLimit, usedRat)
	}
	return []QuotaMetricItem{
		{
			Key:       "token.quota",
			Label:     "令牌额度",
			Kind:      KindBalance,
			Pool:      PoolKey,
			Currency:  "USD",
			Unit:      "USD",
			Total:     DecimalPtr(hardLimit),
			Used:      DecimalPtr(usedRat),
			Remaining: DecimalPtr(remRat),
		},
	}, nil
}

// ParseNewAPIUserPayload 解析 NewAPI /api/user/self 用户级积分点数（无确认换算率时保留原始 Quota 点数）。
func ParseNewAPIUserPayload(b map[string]any, quotaPerUnit *big.Rat) ([]QuotaMetricItem, error) {
	data := mapVal(b["data"])
	if data == nil {
		return nil, ErrSchemaMismatch
	}
	unlimited, _ := data["unlimited_quota"].(bool)
	if unlimited {
		return []QuotaMetricItem{
			{
				Key:       "user.quota",
				Label:     "用户积分",
				Kind:      KindCredits,
				Pool:      PoolShared,
				Unit:      "quota",
				Unlimited: true,
				Status:    MetricStatusUnlimited,
				Note:      "无限用户额度仅展示，永不自动冷却。",
			},
		}, nil
	}
	remQuota, okRem := ratVal(data["quota"])
	if !okRem {
		return nil, ErrSchemaMismatch
	}
	usedQuota, hasUsed := ratVal(data["used_quota"])
	var totalQuota *big.Rat
	if hasUsed {
		totalQuota = DecimalAdd(remQuota, usedQuota)
	}

	if quotaPerUnit != nil && quotaPerUnit.Sign() > 0 {
		remUSD := new(big.Rat).Quo(remQuota, quotaPerUnit)
		var usedUSD, totalUSD *big.Rat
		if hasUsed {
			usedUSD = new(big.Rat).Quo(usedQuota, quotaPerUnit)
			totalUSD = new(big.Rat).Quo(totalQuota, quotaPerUnit)
		}
		return []QuotaMetricItem{
			{
				Key:       "user.quota",
				Label:     "用户余额",
				Kind:      KindBalance,
				Pool:      PoolShared,
				Currency:  "USD",
				Unit:      "USD",
				Total:     DecimalPtr(totalUSD),
				Used:      DecimalPtr(usedUSD),
				Remaining: DecimalPtr(remUSD),
			},
		}, nil
	}

	return []QuotaMetricItem{
		{
			Key:       "user.quota",
			Label:     "用户原始积分 (Quota)",
			Kind:      KindCredits,
			Pool:      PoolShared,
			Unit:      "quota",
			Total:     DecimalPtr(totalQuota),
			Used:      DecimalPtr(usedQuota),
			Remaining: DecimalPtr(remQuota),
			Note:      "未配置确认换算率，直接展示原始 Quota 积分点数。",
		},
	}, nil
}

// ParseZhipuPayload 解析智谱开放平台账户余额与活跃资源包/积分包（含到期时间与适用模型范围）。
func ParseZhipuPayload(b map[string]any) ([]QuotaMetricItem, error) {
	if b == nil {
		return nil, ErrSchemaMismatch
	}
	out := make([]QuotaMetricItem, 0, 4)
	if bal, ok := ratVal(b["balance"]); ok {
		out = append(out, QuotaMetricItem{
			Key:       "balance.CNY",
			Label:     "账户余额 · CNY",
			Kind:      KindBalance,
			Pool:      PoolPaid,
			Currency:  "CNY",
			Unit:      "CNY",
			Remaining: DecimalPtr(bal),
		})
	}
	for i, raw := range sliceVal(b["packages"]) {
		p := mapVal(raw)
		if p == nil {
			continue
		}
		rem, hasRem := ratVal(p["remaining"])
		total, _ := ratVal(p["total"])
		if !hasRem {
			continue
		}
		pool := strings.ToLower(strings.TrimSpace(strVal(p["pool"])))
		if pool == "" {
			if i == 0 {
				pool = PoolPrimary
			} else {
				pool = PoolAddon
			}
		}
		modelScope := strings.TrimSpace(strVal(p["model_scope"]))
		if confirmed, hasFlag := p["model_scope_confirmed"].(bool); hasFlag && !confirmed {
			modelScope = "unconfirmed"
		}
		unit := strVal(p["unit"])
		if unit == "" {
			unit = "tokens"
		}
		kind := KindTokens
		if unit == "credits" || unit == "points" {
			kind = KindCredits
		}
		key := strVal(p["id"])
		if key == "" {
			key = fmt.Sprintf("pack.%d", i)
		}
		item := QuotaMetricItem{
			Key:        "package." + key,
			Label:      firstNonEmptyStr(strVal(p["name"]), "资源包 · "+key),
			Kind:       kind,
			Pool:       pool,
			Unit:       unit,
			Total:      DecimalPtr(total),
			Remaining:  DecimalPtr(rem),
			ModelScope: modelScope,
		}
		if exp, ok := resetMSVal(p["expires_at_ms"]); ok {
			item.ExpiresAtMS = &exp
		} else if exp, ok := resetMSVal(p["expiresAt"]); ok {
			item.ExpiresAtMS = &exp
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil, ErrSchemaMismatch
	}
	return out, nil
}

// NormalizeMetrics 在单个指标内补齐定点 Used / Remaining / UsedPercent 与 Status，
// 严格区分 nil（未知）、"0"（实测零值）与 Unlimited=true，绝不跨币种或跨窗口做算术合并。
func NormalizeMetrics(items []QuotaMetricItem) {
	for i := range items {
		m := &items[i]
		if m.Unlimited {
			m.Status = MetricStatusUnlimited
			continue
		}
		var totalRat, usedRat, remRat *big.Rat
		if m.Total != nil {
			totalRat, _ = ParseDecimal(*m.Total)
		}
		if m.Used != nil {
			usedRat, _ = ParseDecimal(*m.Used)
		}
		if m.Remaining != nil {
			remRat, _ = ParseDecimal(*m.Remaining)
		}

		if totalRat != nil && totalRat.Sign() >= 0 {
			if usedRat == nil && remRat != nil {
				diff := DecimalSub(totalRat, remRat)
				if diff.Sign() < 0 {
					diff = DecimalZero()
				}
				usedRat = diff
				m.Used = DecimalPtr(usedRat)
			}
			if remRat == nil && usedRat != nil {
				remRat = DecimalSub(totalRat, usedRat)
				m.Remaining = DecimalPtr(remRat)
			}
			if m.UsedPercent == nil && totalRat.Sign() > 0 && usedRat != nil {
				ratio, _ := new(big.Rat).Quo(usedRat, totalRat).Float64()
				pct := math.Min(100, math.Max(0, ratio*100))
				m.UsedPercent = &pct
			}
		}

		if m.Kind == KindCost {
			if m.Used != nil || m.Total != nil {
				m.Status = MetricStatusNormal
			} else {
				m.Status = MetricStatusUnknown
			}
			continue
		}

		if totalRat == nil && usedRat == nil && remRat == nil && m.UsedPercent == nil {
			m.Status = MetricStatusUnknown
			continue
		}

		m.Status = MetricStatusNormal
		if m.UsedPercent != nil && *m.UsedPercent >= 80 {
			m.Status = MetricStatusWarning
		}
		if (remRat != nil && remRat.Sign() <= 0) || (m.UsedPercent != nil && *m.UsedPercent >= 100) {
			m.Status = MetricStatusExhausted
		}
	}
}

// AggregateProviderKeys 汇总同一提供商下多 Key 独立快照：
//   - 共享钱包来源或共享 wallet_id：CanSumKeys=false，去重展示单一账户余额，严禁重复累加！
//   - 确认互斥的独立 Key 限额来源（如 openrouter 单 Key、newapi-token）：所有 Key 均成功且单位/币种一致时，
//     CanSumKeys=true 并使用十进制定点精确汇总。
func AggregateProviderKeys(source string, keys []ProviderQuotaKeyBreakdown, walletIDs map[string]string) (metrics []QuotaMetricItem, canSum bool) {
	if len(keys) == 0 {
		return []QuotaMetricItem{}, false
	}
	if IsSharedWalletSource(source) {
		// 共享钱包多 Key 去重：仅取首个有效 Key 的账户余额指标，绝不相加。
		for _, k := range keys {
			if len(k.Metrics) > 0 {
				cp := make([]QuotaMetricItem, len(k.Metrics))
				copy(cp, k.Metrics)
				return cp, false
			}
		}
		return []QuotaMetricItem{}, false
	}

	// 检测是否存在重复 wallet_id（表明共享同一钱包）。
	seenWallet := map[string]bool{}
	for _, k := range keys {
		if wid := strings.TrimSpace(walletIDs[k.TargetID]); wid != "" {
			if seenWallet[wid] {
				for _, first := range keys {
					if len(first.Metrics) > 0 {
						cp := make([]QuotaMetricItem, len(first.Metrics))
						copy(cp, first.Metrics)
						return cp, false
					}
				}
				return []QuotaMetricItem{}, false
			}
			seenWallet[wid] = true
		}
	}

	// 仅当全部 Key 均未失败且存在相同 kind/currency/unit 的有限数值指标时才允许求和。
	var sumTotal, sumUsed, sumRem *big.Rat
	var baseKind, baseCurrency, baseUnit string
	allHaveRem := true
	allHaveTotal := true
	allHaveUsed := true
	count := 0

	for _, k := range keys {
		if k.Status != SnapshotStatusOK || k.Stale {
			return keys[0].Metrics, false
		}
		var primary *QuotaMetricItem
		for i := range k.Metrics {
			if k.Metrics[i].Kind != KindCost {
				primary = &k.Metrics[i]
				break
			}
		}
		if primary == nil || primary.Unlimited || primary.Remaining == nil {
			return keys[0].Metrics, false
		}
		if count == 0 {
			baseKind = primary.Kind
			baseCurrency = primary.Currency
			baseUnit = primary.Unit
			sumTotal = DecimalZero()
			sumUsed = DecimalZero()
			sumRem = DecimalZero()
		} else if primary.Kind != baseKind || primary.Currency != baseCurrency || primary.Unit != baseUnit {
			return keys[0].Metrics, false
		}
		remRat, err := ParseDecimal(*primary.Remaining)
		if err != nil {
			allHaveRem = false
			break
		}
		sumRem = DecimalAdd(sumRem, remRat)
		if primary.Total != nil {
			if tr, err := ParseDecimal(*primary.Total); err == nil {
				sumTotal = DecimalAdd(sumTotal, tr)
			} else {
				allHaveTotal = false
			}
		} else {
			allHaveTotal = false
		}
		if primary.Used != nil {
			if ur, err := ParseDecimal(*primary.Used); err == nil {
				sumUsed = DecimalAdd(sumUsed, ur)
			} else {
				allHaveUsed = false
			}
		} else {
			allHaveUsed = false
		}
		count++
	}

	if count == 0 || !allHaveRem {
		return keys[0].Metrics, false
	}
	agg := QuotaMetricItem{
		Key:       "keys.aggregate",
		Label:     "多 Key 合计额度",
		Kind:      baseKind,
		Pool:      PoolKey,
		Currency:  baseCurrency,
		Unit:      baseUnit,
		Remaining: DecimalPtr(sumRem),
	}
	if allHaveTotal {
		agg.Total = DecimalPtr(sumTotal)
	}
	if allHaveUsed {
		agg.Used = DecimalPtr(sumUsed)
	}
	out := []QuotaMetricItem{agg}
	NormalizeMetrics(out)
	return out, true
}

// BuildCompactSummary 生成列表与卡片单列紧凑展示文案（例如 "¥ 128.50"、"1420 积分"、"5h: 72% 剩余"）。
func BuildCompactSummary(metrics []QuotaMetricItem) string {
	for _, m := range metrics {
		if m.Unlimited {
			return "无限制"
		}
		if m.Kind == KindBalance && m.Pool != PoolPaid && m.Pool != PoolBonus && m.Remaining != nil {
			return formatCurrencyShort(m.Currency, *m.Remaining)
		}
	}
	for _, m := range metrics {
		if m.Kind == KindCredits && m.Pool != PoolTool && m.Remaining != nil {
			if m.Currency != "" {
				return formatCurrencyShort(m.Currency, *m.Remaining)
			}
			return fmt.Sprintf("%s %s", *m.Remaining, firstNonEmptyStr(m.Unit, "积分"))
		}
	}
	for _, m := range metrics {
		if m.Kind == KindWindow && m.UsedPercent != nil {
			remPct := math.Max(0, 100-*m.UsedPercent)
			prefix := m.Label
			if strings.Contains(m.Key, "rolling") || strings.Contains(m.Key, "fiveHour") || strings.Contains(m.Label, "5") {
				prefix = "5h"
			} else if strings.Contains(m.Key, "weekly") || strings.Contains(m.Label, "7") || strings.Contains(m.Label, "周") {
				prefix = "7d"
			}
			return fmt.Sprintf("%s: %.0f%% 剩余", prefix, remPct)
		}
	}
	for _, m := range metrics {
		if m.Kind == KindBalance && m.Remaining != nil {
			return formatCurrencyShort(m.Currency, *m.Remaining)
		}
		if m.Kind == KindCredits && m.Pool == PoolTool && m.Remaining != nil {
			return fmt.Sprintf("%s %s", *m.Remaining, firstNonEmptyStr(m.Unit, "calls"))
		}
		if m.Kind == KindCost && m.Used != nil {
			return "已消费 " + formatCurrencyShort(m.Currency, *m.Used)
		}
	}
	return ""
}

func formatCurrencyShort(currency, val string) string {
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case "CNY", "RMB":
		return "¥ " + val
	case "USD":
		return "$ " + val
	case "":
		return val
	default:
		return val + " " + strings.ToUpper(currency)
	}
}

func parseRetryAfterHeader(h http.Header) int {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if sec, err := strconv.Atoi(raw); err == nil && sec > 0 {
		return sec
	}
	if t, err := http.ParseTime(raw); err == nil {
		diff := int(math.Ceil(time.Until(t).Seconds()))
		if diff > 0 {
			return diff
		}
	}
	return 0
}

func mapVal(v any) map[string]any { x, _ := v.(map[string]any); return x }
func sliceVal(v any) []any        { x, _ := v.([]any); return x }
func strVal(v any) string         { x, _ := v.(string); return x }

func ratVal(v any) (*big.Rat, bool) {
	switch x := v.(type) {
	case json.Number:
		r, err := ParseDecimal(x.String())
		return r, err == nil
	case string:
		r, err := ParseDecimal(x)
		return r, err == nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, false
		}
		r, err := ParseDecimal(strconv.FormatFloat(x, 'f', -1, 64))
		return r, err == nil
	case int:
		return big.NewRat(int64(x), 1), true
	case int64:
		return big.NewRat(x, 1), true
	default:
		return nil, false
	}
}

func floatVal(v any) (float64, bool) {
	r, ok := ratVal(v)
	if !ok {
		return 0, false
	}
	f, _ := r.Float64()
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func resetMSVal(v any) (int64, bool) {
	if f, ok := floatVal(v); ok {
		if f >= 1e12 && f <= 8.64e15 {
			return int64(f), true
		}
		if f >= 1e9 && f < 1e12 {
			return int64(f) * 1000, true
		}
		return 0, false
	}
	if s := strings.TrimSpace(strVal(v)); s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil && t.UnixMilli() >= 1e12 {
			return t.UTC().UnixMilli(), true
		}
	}
	return 0, false
}

func isSafeResourceID(v string) bool {
	if len(v) == 0 || len(v) > 256 {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

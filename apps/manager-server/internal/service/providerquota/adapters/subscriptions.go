package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
)

const (
	cpaQuotaReadEndpoint    = "/v8/management/extensions/quota-read"
	maxSubQuotaPollAttempts = 8
	defaultSubQuotaPollWait = 150 * time.Millisecond
)

type subscriptionChannelSpec struct {
	channelID string
	region    string
}

var subscriptionChannelSpecs = []subscriptionChannelSpec{
	{channelID: cpaext.ChannelQoderCN, region: "cn"},
	{channelID: cpaext.ChannelQoderGlobal, region: "global"},
	{channelID: cpaext.ChannelQwenCode, region: "cn"},
	{channelID: cpaext.ChannelGLMCoding, region: "cn"},
	{channelID: cpaext.ChannelWorkBuddyCN, region: "cn"},
	{channelID: cpaext.ChannelWorkBuddyGlobal, region: "global"},
	{channelID: cpaext.ChannelCodeBuddyCN, region: "cn"},
	{channelID: cpaext.ChannelTraeCN, region: "cn"},
}

func init() {
	SetSubscriptionRegistrar(RegisterSubscriptionAdapters)
}

// RegisterSubscriptionAdapters registers all 8 regional coding subscription quota adapters
// into providerquota's SubscriptionQuotaProvider registry backed by GatewayExtensionAuthority.
func RegisterSubscriptionAdapters(authority cpaext.GatewayExtensionAuthority) {
	if authority == nil {
		return
	}
	for _, spec := range subscriptionChannelSpecs {
		providerquota.RegisterSubscriptionProvider(newCPASubscriptionAdapter(spec.channelID, spec.region, authority))
	}
}

// cpaSubscriptionAdapter bridges one regional coding subscription channel to
// CLIProxyAPI /v8/management/extensions/quota-read and normalizes primary monthly Credits,
// independent Add-on Packs, and rolling windows for providerquota & ProviderQuotaOverviewCard.
type cpaSubscriptionAdapter struct {
	channelID string
	region    string
	authority cpaext.GatewayExtensionAuthority
	nowFunc   func() time.Time
	pollWait  time.Duration
}

func newCPASubscriptionAdapter(channelID, region string, authority cpaext.GatewayExtensionAuthority) *cpaSubscriptionAdapter {
	return &cpaSubscriptionAdapter{
		channelID: strings.ToLower(strings.TrimSpace(channelID)),
		region:    strings.ToLower(strings.TrimSpace(region)),
		authority: authority,
		nowFunc:   func() time.Time { return time.Now().UTC() },
		pollWait:  defaultSubQuotaPollWait,
	}
}

func (a *cpaSubscriptionAdapter) ChannelID() string {
	return a.channelID
}

func (a *cpaSubscriptionAdapter) FetchSubscriptionQuota(
	ctx context.Context,
	req providerquota.SubscriptionQuotaRequest,
) (providerquota.FetchResult, error) {
	nowMS := a.nowFunc().UTC().UnixMilli()
	targetKind := strings.TrimSpace(req.TargetKind)
	if targetKind == "" {
		targetKind = "auth"
	}
	res := providerquota.FetchResult{
		Source:        a.channelID,
		TargetKind:    targetKind,
		TargetID:      strings.TrimSpace(req.TargetID),
		BindingRev:    strings.TrimSpace(req.BindingRev),
		CollectedAtMS: nowMS,
		CanSumKeys:    false,
	}
	if a.authority == nil {
		res.ErrorCode = "authority_unavailable"
		res.ErrorMessage = "CPA 网关扩展权威未配置"
		return res, cpaext.ErrAuthorityNotConfigured
	}
	if res.TargetID == "" {
		res.ErrorCode = "invalid_target"
		res.ErrorMessage = "缺少订阅查账目标 ID"
		return res, errors.New(res.ErrorMessage)
	}

	wireReq := cpaext.QuotaReadRequestDTO{
		Source:     a.channelID,
		TargetKind: targetKind,
		TargetID:   res.TargetID,
		BindingRev: res.BindingRev,
		AccountID:  strings.TrimSpace(req.AccountID),
		ExtraParams: map[string]string{
			"region": a.region,
		},
	}
	if len(req.ExtraConfig) > 0 {
		if customURL, ok := req.ExtraConfig["custom_endpoint"].(string); ok && strings.TrimSpace(customURL) != "" {
			wireReq.CustomBaseURL = strings.TrimSpace(customURL)
		} else if customHost, ok := req.ExtraConfig["custom_host"].(string); ok && strings.TrimSpace(customHost) != "" {
			wireReq.CustomBaseURL = strings.TrimSpace(customHost)
		}
		switch rawHosts := req.ExtraConfig["allowed_hosts"].(type) {
		case []string:
			for _, h := range rawHosts {
				if trimmed := strings.TrimSpace(h); trimmed != "" {
					wireReq.AllowedHosts = append(wireReq.AllowedHosts, trimmed)
				}
			}
		case []any:
			for _, raw := range rawHosts {
				if hs, ok := raw.(string); ok && strings.TrimSpace(hs) != "" {
					wireReq.AllowedHosts = append(wireReq.AllowedHosts, strings.TrimSpace(hs))
				}
			}
		}
		for k, v := range req.ExtraConfig {
			if k == "allowed_hosts" || k == "custom_endpoint" || k == "custom_host" {
				continue
			}
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				wireReq.ExtraParams[k] = strings.TrimSpace(s)
			}
		}
	}

	reqBody, errMarshal := json.Marshal(wireReq)
	if errMarshal != nil {
		res.ErrorCode = "encode_error"
		res.ErrorMessage = "序列化订阅查账请求失败"
		return res, errMarshal
	}

	resp, errDo := a.authority.Do(ctx, cpaext.ManagementRequest{
		Method: http.MethodPost,
		Path:   cpaQuotaReadEndpoint,
		Body:   reqBody,
	})
	if errDo != nil {
		res.ErrorCode = "cpa_management_error"
		res.ErrorMessage = errDo.Error()
		return res, errDo
	}
	if resp.StatusCode == http.StatusNotFound {
		res.ErrorCode = "cpa_quota_read_unsupported"
		res.ErrorMessage = "当前 CPA 实例不支持订阅积分查账接口"
		return res, errors.New(res.ErrorMessage)
	}
	if resp.StatusCode == http.StatusConflict {
		var dto cpaext.QuotaReadResponseDTO
		if errDec := json.Unmarshal(resp.Body, &dto); errDec == nil &&
			(strings.EqualFold(dto.ErrorCode, "binding_rev_mismatch") || strings.EqualFold(dto.Status, "binding_rev_mismatch")) {
			res.BindingRev = strings.TrimSpace(dto.BindingRev)
			res.ErrorCode = "binding_rev_mismatch"
			res.ErrorMessage = cpaext.StaticErrorHint(http.StatusConflict, "binding_rev_mismatch")
			return res, fmt.Errorf("%w: expected=%q got=%q", cpaext.ErrBindingRevMismatch, req.BindingRev, dto.BindingRev)
		}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		res.ErrorCode = fmt.Sprintf("cpa_http_%d", resp.StatusCode)
		res.ErrorMessage = fmt.Sprintf("CPA 订阅查账返回 HTTP %d", resp.StatusCode)
		return res, errors.New(res.ErrorMessage)
	}

	var dto cpaext.QuotaReadResponseDTO
	if errUnmarshal := json.Unmarshal(resp.Body, &dto); errUnmarshal != nil {
		res.ErrorCode = "decode_error"
		res.ErrorMessage = "解析 CPA 订阅查账响应失败"
		return res, errUnmarshal
	}

	if (resp.StatusCode == http.StatusAccepted || dto.Status == "pending" || dto.Status == "running") && dto.JobID != "" {
		pollPath := cpaQuotaReadEndpoint + "/" + url.PathEscape(dto.JobID)
		for i := 0; i < maxSubQuotaPollAttempts; i++ {
			if a.pollWait > 0 {
				timer := time.NewTimer(a.pollWait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return res, ctx.Err()
				case <-timer.C:
				}
			}
			pollResp, pollErr := a.authority.Do(ctx, cpaext.ManagementRequest{
				Method: http.MethodGet,
				Path:   pollPath,
			})
			if pollErr != nil {
				res.ErrorCode = "cpa_management_error"
				res.ErrorMessage = pollErr.Error()
				return res, pollErr
			}
			if pollResp.StatusCode != http.StatusOK && pollResp.StatusCode != http.StatusAccepted {
				res.ErrorCode = fmt.Sprintf("cpa_poll_http_%d", pollResp.StatusCode)
				res.ErrorMessage = fmt.Sprintf("CPA 订阅查账轮询返回 HTTP %d", pollResp.StatusCode)
				return res, errors.New(res.ErrorMessage)
			}
			var next cpaext.QuotaReadResponseDTO
			if errDec := json.Unmarshal(pollResp.Body, &next); errDec != nil {
				res.ErrorCode = "decode_error"
				res.ErrorMessage = "解析 CPA 订阅查账轮询结果失败"
				return res, errDec
			}
			dto = next
			if dto.Status != "pending" && dto.Status != "running" {
				break
			}
		}
	}

	if strings.EqualFold(dto.Status, "binding_rev_mismatch") || strings.EqualFold(dto.ErrorCode, "binding_rev_mismatch") {
		res.BindingRev = strings.TrimSpace(dto.BindingRev)
		res.ErrorCode = "binding_rev_mismatch"
		res.ErrorMessage = cpaext.StaticErrorHint(http.StatusConflict, "binding_rev_mismatch")
		return res, fmt.Errorf("%w: expected=%q got=%q", cpaext.ErrBindingRevMismatch, req.BindingRev, dto.BindingRev)
	}
	if strings.TrimSpace(req.BindingRev) != "" && strings.TrimSpace(dto.BindingRev) != "" && strings.TrimSpace(dto.BindingRev) != strings.TrimSpace(req.BindingRev) {
		res.BindingRev = strings.TrimSpace(dto.BindingRev)
		res.ErrorCode = "binding_rev_mismatch"
		res.ErrorMessage = fmt.Sprintf("binding_rev drifted from %q to %q", req.BindingRev, dto.BindingRev)
		return res, fmt.Errorf("%w: expected=%q got=%q", cpaext.ErrBindingRevMismatch, req.BindingRev, dto.BindingRev)
	}
	if strings.TrimSpace(dto.BindingRev) != "" {
		res.BindingRev = strings.TrimSpace(dto.BindingRev)
	}

	res.JobID = strings.TrimSpace(dto.JobID)
	res.CollectedAtMS = a.nowFunc().UTC().UnixMilli()
	if dto.ObservedAtUnixMS > 0 {
		res.ObservedAtMS = dto.ObservedAtUnixMS
	}
	res.InnerHTTPStatus = dto.InnerHTTPStatus
	res.RetryAfterSeconds = dto.RetryAfterSeconds
	res.Complete = dto.Complete
	res.Metadata = cloneMetadataMap(dto.Metadata)
	if res.Metadata == nil {
		res.Metadata = map[string]any{}
	}
	res.Metadata["channel_id"] = a.channelID
	res.Metadata["region"] = a.region
	res.WalletID = fmt.Sprintf("sub:%s:%s:%s", a.channelID, a.region, res.TargetID)

	if dto.Status == "pending" || dto.Status == "running" {
		res.ErrorCode = "quota_read_timeout"
		res.ErrorMessage = "CPA 订阅积分查询仍在后台执行"
		return res, errors.New(res.ErrorMessage)
	}
	if dto.Status == "error" || dto.ErrorCode != "" {
		res.ErrorCode = dto.ErrorCode
		if res.ErrorCode == "" || !cpaext.IsCanonicalErrorCode(res.ErrorCode) {
			res.ErrorCode = "upstream_quota_error"
		}
		res.ErrorMessage = cpaext.SanitizeLegacyErrorText(dto.ErrorMessage)
		if res.ErrorMessage == "" {
			res.ErrorMessage = fmt.Sprintf("订阅渠道 %s 查账失败", a.channelID)
		}
		return res, errors.New(res.ErrorMessage)
	}

	res.Metrics = normalizeSubscriptionMetrics(a.channelID, dto.Metrics)
	providerquota.NormalizeMetrics(res.Metrics)
	return res, nil
}

// normalizeSubscriptionMetrics maps CPA wire metrics into providerquota.QuotaMetricItem,
// keeping primary inference Credits (PoolPrimary), shareable Add-on Packs (PoolAddon + ExpiresAtMS),
// independent tool/MCP call quotas (PoolTool + ModelScope + ResetAtMS), and rolling windows
// (KindWindow + ResetAtMS) strictly separated.
func normalizeSubscriptionMetrics(channelID string, raw []cpaext.QuotaMetricDTO) []providerquota.QuotaMetricItem {
	out := make([]providerquota.QuotaMetricItem, 0, len(raw))
	for _, m := range raw {
		kind := strings.ToLower(strings.TrimSpace(m.Kind))
		pool := strings.ToLower(strings.TrimSpace(m.Pool))
		key := strings.TrimSpace(m.Key)
		unit := strings.TrimSpace(m.Unit)
		modelScope := strings.TrimSpace(m.ModelScope)
		if kind == "" {
			kind = providerquota.KindCredits
		}

		probeMetric := providerquota.QuotaMetricItem{
			Key:        key,
			Kind:       kind,
			Pool:       pool,
			Unit:       unit,
			ModelScope: modelScope,
		}
		isToolQuota := providerquota.IsToolOrMCPQuotaMetric(probeMetric)

		switch {
		case isToolQuota:
			pool = providerquota.PoolTool
			if unit == "" {
				unit = "calls"
			}
		case kind == providerquota.KindCredits && (pool == "" || pool == "coding_plan"):
			lowerKey := strings.ToLower(key)
			if strings.Contains(lowerKey, "addon") || strings.Contains(lowerKey, "add_on") || strings.Contains(lowerKey, "pack") {
				pool = providerquota.PoolAddon
			} else {
				pool = providerquota.PoolPrimary
			}
		}

		if unit == "" && kind == providerquota.KindCredits && !isToolQuota {
			unit = "credits"
		}
		label := strings.TrimSpace(m.Label)
		if label == "" {
			switch {
			case isToolQuota:
				label = "工具/MCP 调用配额"
			case kind == providerquota.KindCredits && pool == providerquota.PoolAddon:
				label = "加油包积分"
			case kind == providerquota.KindCredits && pool == providerquota.PoolPrimary:
				label = "月度主积分池"
			case kind == providerquota.KindWindow:
				label = "滚动周期窗口"
			default:
				label = channelID
			}
		}

		item := providerquota.QuotaMetricItem{
			Key:               key,
			Label:             label,
			Kind:              kind,
			Pool:              pool,
			Currency:          strings.TrimSpace(m.Currency),
			Unit:              unit,
			Period:            strings.TrimSpace(m.Period),
			Total:             cloneStrPtr(m.Total),
			Used:              cloneStrPtr(m.Used),
			Remaining:         cloneStrPtr(m.Remaining),
			UsedPercent:       cloneFloatPtr(m.UsedPercent),
			Unlimited:         m.Unlimited,
			ResetAtMS:         cloneInt64Ptr(m.ResetAtMS),
			ResetAfterSeconds: cloneInt64Ptr(m.ResetAfterSeconds),
			ExpiresAtMS:       cloneInt64Ptr(m.ExpiresAtMS),
			ModelScope:        modelScope,
			Status:            strings.TrimSpace(m.Status),
			Note:              strings.TrimSpace(m.Note),
		}
		out = append(out, item)
	}
	return out
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneMetadataMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

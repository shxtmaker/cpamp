package providerquota

import (
	"context"
	"sort"
	"strings"
	"sync"
)

// SubscriptionQuotaRequest 封装编码订阅渠道（如 qoder-cn、qoder-global、qwencode、glm-coding、
// workbuddy-*、codebuddy-cn、trae-cn 等）的积分查账上下文。
type SubscriptionQuotaRequest struct {
	ServerID    string
	TargetKind  string
	TargetID    string
	BindingRev  string
	ChannelID   string
	Region      string
	AccountID   string
	ExtraConfig map[string]any
}

// SubscriptionQuotaProvider 为 Wave 3 国内外 8 区域订阅渠道预留的积分联动扩展接口。
// 实现方返回的 Metrics 中：
// - 主订阅月度积分池应标记 Pool=PoolPrimary、Kind=KindCredits；
// - 独立加油包 Add-on Packs 应标记 Pool=PoolAddon、Kind=KindCredits 并附 ExpiresAtMS；
// - 可选滚动窗口标记 Kind=KindWindow 并附 ResetAtMS。
type SubscriptionQuotaProvider interface {
	// ChannelID 返回该订阅渠道唯一标识（例如 "qoder-cn"、"qoder-global"、"qwencode"）。
	ChannelID() string
	// FetchSubscriptionQuota 读取该订阅账号的归一化主池积分、独立加油包与窗口指标。
	FetchSubscriptionQuota(ctx context.Context, req SubscriptionQuotaRequest) (FetchResult, error)
}

var (
	subProvidersMu sync.RWMutex
	subProviders   = make(map[string]SubscriptionQuotaProvider)
)

// RegisterSubscriptionProvider 注册订阅渠道积分查账适配器，供 Wave 3 渠道插件无缝点亮。
func RegisterSubscriptionProvider(p SubscriptionQuotaProvider) {
	if p == nil {
		return
	}
	id := strings.ToLower(strings.TrimSpace(p.ChannelID()))
	if id == "" {
		return
	}
	subProvidersMu.Lock()
	subProviders[id] = p
	subProvidersMu.Unlock()
}

// UnregisterSubscriptionProvider 注销订阅渠道适配器（主要用于单测隔离）。
func UnregisterSubscriptionProvider(channelID string) {
	id := strings.ToLower(strings.TrimSpace(channelID))
	subProvidersMu.Lock()
	delete(subProviders, id)
	subProvidersMu.Unlock()
}

// LookupSubscriptionProvider 按渠道 ID 查询已注册的订阅积分适配器。
func LookupSubscriptionProvider(channelID string) (SubscriptionQuotaProvider, bool) {
	id := strings.ToLower(strings.TrimSpace(channelID))
	subProvidersMu.RLock()
	p, ok := subProviders[id]
	subProvidersMu.RUnlock()
	return p, ok
}

// ListSubscriptionProviders 返回全部已注册订阅渠道 ID（已排序）。
func ListSubscriptionProviders() []string {
	subProvidersMu.RLock()
	defer subProvidersMu.RUnlock()
	out := make([]string, 0, len(subProviders))
	for id := range subProviders {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

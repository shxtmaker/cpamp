package providerquota

import (
	"fmt"
	"math/big"
	"strings"
)

const (
	VerdictAvailable   = "available"
	VerdictExhausted   = "exhausted"
	VerdictDisplayOnly = "display_only"
	VerdictUnknown     = "unknown"

	DecisionNone   = "none"
	DecisionLease  = "lease"
	DecisionRevoke = "revoke"
)

// ConstraintVerdict 表示针对单个约束维度（币种余额、积分池、单 Key 限额或 5h/7d 窗口）的真值表评估结果。
type ConstraintVerdict struct {
	ConstraintID     string
	ModelScope       string
	EffectTargetKind string
	EffectTargetID   string
	Verdict          string
	RecoveryReady    bool
	HardBlock        bool
	ResetAtMS        *int64
	Reason           string
}

// TransitionDecision 表示结合滞回防抖与历史状态后的最终控制面决策。
type TransitionDecision struct {
	ConstraintID             string
	ModelScope               string
	EffectTargetKind         string
	EffectTargetID           string
	Decision                 string
	Reason                   string
	ResetAtMS                *int64
	NextConsecutiveExhausted int
}

// EvaluateTruthTable 严格落实实施方案第 4.1 节分来源可用性真值表：
// - cost 指标仅展示，永不触发熔断；
// - unlimited 永不触发熔断；null（未知）与 "0"（实测零值）严格区分；
// - DeepSeek / SiliconFlow / Moonshot：按适用币种可消费总额（充值 + 赠金）判定；
// - OpenRouter：单 Key 限额只冷该 Key，账户总 Credits 冷共享池，今日消费不触发；
// - OpenCode / CommandCode / OpenDesign：各时间窗口独立按 constraint_id 与 model_scope 判定；
// - Zhipu：主包为 0 但存在适用该模型的有效资源包或可消费余额时仍判定可用；适用模型未确认时仅展示不误摘除；
// - Subscription：主订阅积分为 0 但存在未过期有效加油包 Add-on Packs (>0) 时仍判定可用。
func EvaluateTruthTable(
	source string,
	targetKind string,
	targetID string,
	metrics []QuotaMetricItem,
	hardBlock bool,
	threshold *ThresholdConfig,
	nowMS int64,
) []ConstraintVerdict {
	src := strings.ToLower(strings.TrimSpace(source))
	minRem := DecimalZero()
	if threshold != nil && strings.TrimSpace(threshold.MinRemaining) != "" {
		if r, err := ParseDecimal(threshold.MinRemaining); err == nil {
			minRem = r
		}
	}
	var recRem *big.Rat
	if threshold != nil && strings.TrimSpace(threshold.RecoveryRemaining) != "" {
		if r, err := ParseDecimal(threshold.RecoveryRemaining); err == nil {
			recRem = r
		}
	}
	maxUsedPct := 100.0
	if threshold != nil && threshold.MaxUsedPercent != nil {
		maxUsedPct = *threshold.MaxUsedPercent
	}
	var recUsedPct *float64
	if threshold != nil && threshold.RecoveryUsedPercent != nil {
		v := *threshold.RecoveryUsedPercent
		recUsedPct = &v
	}

	switch src {
	case SourceFireworks:
		return []ConstraintVerdict{
			{
				ConstraintID:     "cost.monthly",
				ModelScope:       "*",
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictDisplayOnly,
				Reason:           "fireworks_cost_display_only",
			},
		}

	case SourceDeepSeek, SourceSiliconFlow, SourceMoonshot:
		return evaluateSpendableBalanceSource(src, targetKind, targetID, metrics, hardBlock, minRem, recRem, threshold)

	case SourceOpenRouter:
		return evaluateOpenRouterKey(targetID, metrics, hardBlock, minRem, recRem)

	case SourceOpenRouterAccount:
		return evaluateOpenRouterAccount(targetID, metrics, hardBlock, minRem, recRem)

	case SourceZhipu:
		return evaluateZhipu(targetKind, targetID, metrics, hardBlock, minRem, recRem, nowMS)

	case SourceOpenCode, SourceOpenCodeAllowance, SourceCommandCode, SourceOpenDesign:
		return evaluateWindowOrMeterSource(targetKind, targetID, metrics, hardBlock, minRem, recRem, maxUsedPct, recUsedPct)

	case SourceNewAPIToken:
		return evaluateNewAPI(PoolKey, "key", targetID, metrics, hardBlock, minRem, recRem)

	case SourceNewAPIUser:
		return evaluateNewAPI(PoolShared, targetKind, targetID, metrics, hardBlock, minRem, recRem)

	default:
		if _, isSubProvider := LookupSubscriptionProvider(src); isSubProvider || src == SourceSubscription || isSubscriptionMetrics(metrics) {
			return evaluateSubscription(targetKind, targetID, metrics, hardBlock, minRem, recRem, maxUsedPct, recUsedPct, nowMS)
		}
		return evaluateWindowOrMeterSource(targetKind, targetID, metrics, hardBlock, minRem, recRem, maxUsedPct, recUsedPct)
	}
}

func evaluateSpendableBalanceSource(
	src, targetKind, targetID string,
	metrics []QuotaMetricItem,
	hardBlock bool,
	minRem, recRem *big.Rat,
	threshold *ThresholdConfig,
) []ConstraintVerdict {
	type currencyBucket struct {
		total   *big.Rat
		paid    *big.Rat
		bonus   *big.Rat
		hasData bool
	}
	buckets := map[string]*currencyBucket{}
	order := make([]string, 0, 2)
	for _, m := range metrics {
		if m.Kind == KindCost {
			continue
		}
		if m.Unlimited {
			return []ConstraintVerdict{{
				ConstraintID:     "balance." + firstNonEmptyStr(m.Currency, "default"),
				ModelScope:       "*",
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictAvailable,
				RecoveryReady:    true,
				Reason:           "unlimited",
			}}
		}
		if m.Kind != KindBalance || m.Remaining == nil {
			continue
		}
		r, err := ParseDecimal(*m.Remaining)
		if err != nil {
			continue
		}
		cur := strings.ToUpper(firstNonEmptyStr(m.Currency, m.Unit, "DEFAULT"))
		b, ok := buckets[cur]
		if !ok {
			b = &currencyBucket{}
			buckets[cur] = b
			order = append(order, cur)
		}
		b.hasData = true
		switch m.Pool {
		case PoolPaid:
			b.paid = r
		case PoolBonus:
			b.bonus = r
		default:
			b.total = r
		}
	}

	if len(order) == 0 {
		return []ConstraintVerdict{{
			ConstraintID:     "balance",
			ModelScope:       "*",
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictUnknown,
			Reason:           "balance_unknown",
		}}
	}

	preferredCurrency := ""
	if threshold != nil {
		preferredCurrency = strings.ToUpper(strings.TrimSpace(threshold.Currency))
	}

	// 若未指定适用币种，只要任一适用币种的可消费总额（充值+赠金）高于阈值即认为账户可用。
	spendableByCur := make(map[string]*big.Rat, len(order))
	for _, cur := range order {
		b := buckets[cur]
		if b.total != nil {
			spendableByCur[cur] = b.total
		} else {
			spendableByCur[cur] = DecimalAdd(b.paid, b.bonus)
		}
	}

	if preferredCurrency != "" {
		total, ok := spendableByCur[preferredCurrency]
		if !ok {
			return []ConstraintVerdict{{
				ConstraintID:     "balance." + preferredCurrency,
				ModelScope:       "*",
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictUnknown,
				Reason:           "preferred_currency_missing",
			}}
		}
		return []ConstraintVerdict{makeBalanceVerdict("balance."+preferredCurrency, targetKind, targetID, total, minRem, recRem, hardBlock, src)}
	}

	// 多币种场景：只要任一币种仍可消费（> minRem），整个账户即保持可用；全部币种耗尽才判耗尽。
	var bestCur string
	var bestTotal *big.Rat
	for _, cur := range order {
		tot := spendableByCur[cur]
		if bestTotal == nil || tot.Cmp(bestTotal) > 0 {
			bestTotal = tot
			bestCur = cur
		}
	}
	return []ConstraintVerdict{makeBalanceVerdict("balance."+bestCur, targetKind, targetID, bestTotal, minRem, recRem, hardBlock, src)}
}

func makeBalanceVerdict(constraintID, targetKind, targetID string, total, minRem, recRem *big.Rat, hardBlock bool, src string) ConstraintVerdict {
	if total.Cmp(minRem) <= 0 {
		return ConstraintVerdict{
			ConstraintID:     constraintID,
			ModelScope:       "*",
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictExhausted,
			HardBlock:        hardBlock,
			Reason:           fmt.Sprintf("%s_spendable_balance_exhausted", src),
		}
	}
	return ConstraintVerdict{
		ConstraintID:     constraintID,
		ModelScope:       "*",
		EffectTargetKind: targetKind,
		EffectTargetID:   targetID,
		Verdict:          VerdictAvailable,
		RecoveryReady:    isRemainingRecovered(total, minRem, recRem),
		Reason:           "balance_available",
	}
}

func evaluateOpenRouterKey(targetID string, metrics []QuotaMetricItem, hardBlock bool, minRem, recRem *big.Rat) []ConstraintVerdict {
	// OpenRouter 单 Key 限额永远仅冷却 target_kind="key"，绝不波及共享提供商池；cost.today 仅展示。
	for _, m := range metrics {
		if m.Kind == KindCost {
			continue
		}
		if m.Unlimited {
			return []ConstraintVerdict{{
				ConstraintID:     "key.quota",
				ModelScope:       "*",
				EffectTargetKind: "key",
				EffectTargetID:   targetID,
				Verdict:          VerdictAvailable,
				RecoveryReady:    true,
				Reason:           "key_unlimited",
			}}
		}
		if m.Remaining == nil {
			// 未配置上限（limit=null, limit_remaining=null）属于未知/无限制展示，绝不误冷。
			return []ConstraintVerdict{{
				ConstraintID:     "key.quota",
				ModelScope:       "*",
				EffectTargetKind: "key",
				EffectTargetID:   targetID,
				Verdict:          VerdictUnknown,
				Reason:           "key_limit_unset",
			}}
		}
		rem, err := ParseDecimal(*m.Remaining)
		if err != nil {
			continue
		}
		if rem.Cmp(minRem) <= 0 {
			return []ConstraintVerdict{{
				ConstraintID:     "key.quota",
				ModelScope:       "*",
				EffectTargetKind: "key",
				EffectTargetID:   targetID,
				Verdict:          VerdictExhausted,
				HardBlock:        hardBlock,
				Reason:           "openrouter_key_limit_exhausted",
			}}
		}
		return []ConstraintVerdict{{
			ConstraintID:     "key.quota",
			ModelScope:       "*",
			EffectTargetKind: "key",
			EffectTargetID:   targetID,
			Verdict:          VerdictAvailable,
			RecoveryReady:    isRemainingRecovered(rem, minRem, recRem),
			Reason:           "openrouter_key_available",
		}}
	}
	return []ConstraintVerdict{{
		ConstraintID:     "key.quota",
		ModelScope:       "*",
		EffectTargetKind: "key",
		EffectTargetID:   targetID,
		Verdict:          VerdictDisplayOnly,
		Reason:           "openrouter_cost_only",
	}}
}

func evaluateOpenRouterAccount(targetID string, metrics []QuotaMetricItem, hardBlock bool, minRem, recRem *big.Rat) []ConstraintVerdict {
	// 账户总 Credits 耗尽冷却共享池（provider 级）。
	for _, m := range metrics {
		if m.Kind == KindCost {
			continue
		}
		if m.Remaining == nil {
			continue
		}
		rem, err := ParseDecimal(*m.Remaining)
		if err != nil {
			continue
		}
		if rem.Cmp(minRem) <= 0 {
			return []ConstraintVerdict{{
				ConstraintID:     "account.credits",
				ModelScope:       "*",
				EffectTargetKind: "provider",
				EffectTargetID:   targetID,
				Verdict:          VerdictExhausted,
				HardBlock:        hardBlock,
				Reason:           "openrouter_account_credits_exhausted",
			}}
		}
		return []ConstraintVerdict{{
			ConstraintID:     "account.credits",
			ModelScope:       "*",
			EffectTargetKind: "provider",
			EffectTargetID:   targetID,
			Verdict:          VerdictAvailable,
			RecoveryReady:    isRemainingRecovered(rem, minRem, recRem),
			Reason:           "openrouter_account_credits_available",
		}}
	}
	return []ConstraintVerdict{{
		ConstraintID:     "account.credits",
		ModelScope:       "*",
		EffectTargetKind: "provider",
		EffectTargetID:   targetID,
		Verdict:          VerdictUnknown,
		Reason:           "openrouter_account_unknown",
	}}
}

func evaluateZhipu(targetKind, targetID string, metrics []QuotaMetricItem, hardBlock bool, minRem, recRem *big.Rat, nowMS int64) []ConstraintVerdict {
	// 智谱真值规则：
	// 1. 若存在适用模型未确认（model_scope == "unconfirmed"）的资源包，无法确认替代关系 -> 仅展示，绝不误摘除！
	// 2. 账户可消费余额 > minRem，或任一未过期且适用该模型的资源包/主包剩余 > minRem -> 可用！
	// 3. 仅当全部已确认适用的资源包与账户余额均 <= minRem 时，才按 model_scope 判耗尽。
	var accountBalance *big.Rat
	hasUnconfirmedPack := false
	type scopeAgg struct {
		hasAny    bool
		available bool
		recovered bool
	}
	byScope := map[string]*scopeAgg{}
	scopeOrder := make([]string, 0, 2)

	for _, m := range metrics {
		if m.Kind == KindCost {
			continue
		}
		if m.Unlimited {
			return []ConstraintVerdict{{
				ConstraintID:     "zhipu.pool",
				ModelScope:       "*",
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictAvailable,
				RecoveryReady:    true,
				Reason:           "zhipu_unlimited",
			}}
		}
		if m.Kind == KindBalance && m.Remaining != nil {
			if r, err := ParseDecimal(*m.Remaining); err == nil {
				if accountBalance == nil {
					accountBalance = r
				} else {
					accountBalance = DecimalAdd(accountBalance, r)
				}
			}
			continue
		}
		if strings.EqualFold(strings.TrimSpace(m.ModelScope), "unconfirmed") {
			hasUnconfirmedPack = true
			continue
		}
		// 跳过已过期资源包。
		if m.ExpiresAtMS != nil && *m.ExpiresAtMS > 0 && nowMS > 0 && *m.ExpiresAtMS <= nowMS {
			continue
		}
		if m.Remaining == nil {
			continue
		}
		rem, err := ParseDecimal(*m.Remaining)
		if err != nil {
			continue
		}
		scope := normalizeModelScope(m.ModelScope)
		agg, ok := byScope[scope]
		if !ok {
			agg = &scopeAgg{}
			byScope[scope] = agg
			scopeOrder = append(scopeOrder, scope)
		}
		agg.hasAny = true
		if rem.Cmp(minRem) > 0 {
			agg.available = true
			if isRemainingRecovered(rem, minRem, recRem) {
				agg.recovered = true
			}
		}
	}

	// 若账户本身有可消费余额 > minRem，则全局可替代兜底可用。
	if accountBalance != nil && accountBalance.Cmp(minRem) > 0 {
		return []ConstraintVerdict{{
			ConstraintID:     "zhipu.balance",
			ModelScope:       "*",
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictAvailable,
			RecoveryReady:    isRemainingRecovered(accountBalance, minRem, recRem),
			Reason:           "zhipu_account_balance_available",
		}}
	}

	// 若全局作用域 "*" 有未过期有效资源包（如通用替代资源包），即便其他包为 0 仍可用！
	if globalAgg, ok := byScope["*"]; ok && globalAgg.available {
		return []ConstraintVerdict{{
			ConstraintID:     "zhipu.package",
			ModelScope:       "*",
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictAvailable,
			RecoveryReady:    globalAgg.recovered,
			Reason:           "zhipu_applicable_resource_pack_available",
		}}
	}

	if hasUnconfirmedPack {
		return []ConstraintVerdict{{
			ConstraintID:     "zhipu.package",
			ModelScope:       "*",
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictDisplayOnly,
			Reason:           "zhipu_package_model_scope_unconfirmed",
		}}
	}

	if len(scopeOrder) == 0 {
		if accountBalance != nil {
			return []ConstraintVerdict{makeBalanceVerdict("zhipu.balance", targetKind, targetID, accountBalance, minRem, recRem, hardBlock, SourceZhipu)}
		}
		return []ConstraintVerdict{{
			ConstraintID:     "zhipu.pool",
			ModelScope:       "*",
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictUnknown,
			Reason:           "zhipu_unknown",
		}}
	}

	out := make([]ConstraintVerdict, 0, len(scopeOrder))
	for _, scope := range scopeOrder {
		agg := byScope[scope]
		cid := "zhipu.package"
		if scope != "*" {
			cid = "zhipu.package." + scope
		}
		if agg.available {
			out = append(out, ConstraintVerdict{
				ConstraintID:     cid,
				ModelScope:       scope,
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictAvailable,
				RecoveryReady:    agg.recovered,
				Reason:           "zhipu_resource_pack_available",
			})
		} else {
			out = append(out, ConstraintVerdict{
				ConstraintID:     cid,
				ModelScope:       scope,
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictExhausted,
				HardBlock:        hardBlock,
				Reason:           "zhipu_primary_and_applicable_packs_exhausted",
			})
		}
	}
	return out
}

// IsToolOrMCPQuotaMetric reports whether a quota metric represents an
// independent tool/MCP call quota (such as unit=="calls", coding.tools.*,
// pool=="tool", or non-model tool scopes like search-prime/web-reader) rather
// than a shared primary inference credit pool.
func IsToolOrMCPQuotaMetric(m QuotaMetricItem) bool {
	if strings.EqualFold(strings.TrimSpace(m.Kind), KindWindow) {
		return false
	}
	pool := strings.ToLower(strings.TrimSpace(m.Pool))
	if pool == PoolTool || pool == "tools" || pool == "mcp" {
		return true
	}
	unit := strings.ToLower(strings.TrimSpace(m.Unit))
	if unit == "calls" || unit == "call" || unit == "times" || unit == "invocations" {
		return true
	}
	key := strings.ToLower(strings.TrimSpace(m.Key))
	if key == "coding.tools" ||
		strings.HasPrefix(key, "coding.tools.") ||
		strings.HasPrefix(key, "tools.") ||
		strings.HasPrefix(key, "tool.") ||
		strings.HasPrefix(key, "mcp.") ||
		strings.Contains(key, ".tools.") ||
		strings.Contains(key, ".tool.") ||
		strings.Contains(key, ".mcp.") {
		return true
	}
	return hasNonModelToolScope(m.ModelScope)
}

func hasNonModelToolScope(scope string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(scope))
	if trimmed == "" || trimmed == "*" || trimmed == "__all__" {
		return false
	}
	for _, part := range strings.Split(trimmed, ",") {
		token := strings.TrimSpace(part)
		if token == "" {
			continue
		}
		if token == "search-prime" ||
			token == "web-reader" ||
			token == "web_reader" ||
			token == "web-search" ||
			token == "web_search" ||
			token == "zread" ||
			token == "mcp" ||
			strings.Contains(token, "search") ||
			strings.Contains(token, "reader") ||
			strings.Contains(token, "mcp") ||
			strings.Contains(token, "tool") {
			return true
		}
	}
	return false
}

// ToolConstraintID builds the canonical independent constraint identifier for a
// tool/MCP quota metric without collapsing it into subscription.credits.
func ToolConstraintID(key string) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return "subscription.tool.quota"
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "subscription.tool.") {
		return trimmed
	}
	return "subscription.tool." + trimmed
}

func evaluateSubscription(
	targetKind, targetID string,
	metrics []QuotaMetricItem,
	hardBlock bool,
	minRem, recRem *big.Rat,
	maxUsedPct float64,
	recUsedPct *float64,
	nowMS int64,
) []ConstraintVerdict {
	// Subscription truth table rules:
	// 1. Only merge shareable inference balances that share the same unit and compatible scope.
	//    When primary credits are 0, any unexpired shareable add-on pack (>0) with matching
	//    unit keeps the pool available.
	// 2. Rolling windows (kind="window") are evaluated independently with their own ConstraintID,
	//    ModelScope, and ResetAtMS.
	// 3. Independent tool/MCP call quotas (unit="calls", coding.tools.*, pool="tool", or non-model
	//    tool ModelScope) are NEVER merged into primarySum and NEVER escalated to ModelScope="*"
	//    global leases; they preserve their own ConstraintID, ModelScope, and ResetAtMS as
	//    display-only warnings when exhausted.
	type poolKey struct {
		unit  string
		scope string
	}
	type creditPoolAgg struct {
		primarySum        *big.Rat
		addonSum          *big.Rat
		hasPrimary        bool
		hasAddon          bool
		hasActiveAddon    bool
		unlimited         bool
		earliestResetAtMS *int64
	}
	pools := make(map[poolKey]*creditPoolAgg)
	poolOrder := make([]poolKey, 0, 2)
	globalActiveAddonByUnit := make(map[string]*big.Rat)
	globalUnlimitedByUnit := make(map[string]bool)

	getPool := func(unit, scope string) *creditPoolAgg {
		k := poolKey{unit: unit, scope: scope}
		agg, ok := pools[k]
		if !ok {
			agg = &creditPoolAgg{}
			pools[k] = agg
			poolOrder = append(poolOrder, k)
		}
		return agg
	}

	windowVerdicts := make([]ConstraintVerdict, 0)
	toolVerdicts := make([]ConstraintVerdict, 0)

	for _, m := range metrics {
		if m.Kind == KindCost {
			continue
		}
		if m.Kind == KindWindow {
			windowVerdicts = append(windowVerdicts, evaluateSingleWindowOrCredit(targetKind, targetID, m, hardBlock, minRem, recRem, maxUsedPct, recUsedPct))
			continue
		}
		if IsToolOrMCPQuotaMetric(m) {
			toolVerdicts = append(toolVerdicts, evaluateSubscriptionToolMetric(targetKind, targetID, m, minRem, maxUsedPct))
			continue
		}

		normUnit := strings.ToLower(strings.TrimSpace(m.Unit))
		if normUnit == "" {
			if strings.EqualFold(strings.TrimSpace(m.Kind), KindTokens) {
				normUnit = "tokens"
			} else {
				normUnit = "credits"
			}
		}
		normScope := normalizeModelScope(m.ModelScope)

		if m.Unlimited {
			agg := getPool(normUnit, normScope)
			agg.unlimited = true
			if normScope == "*" {
				globalUnlimitedByUnit[normUnit] = true
			}
			continue
		}
		if m.ExpiresAtMS != nil && *m.ExpiresAtMS > 0 && nowMS > 0 && *m.ExpiresAtMS <= nowMS {
			continue
		}
		if m.Remaining == nil {
			continue
		}
		rem, err := ParseDecimal(*m.Remaining)
		if err != nil {
			continue
		}

		agg := getPool(normUnit, normScope)
		if m.ResetAtMS != nil && *m.ResetAtMS > 0 {
			if agg.earliestResetAtMS == nil || *m.ResetAtMS < *agg.earliestResetAtMS {
				v := *m.ResetAtMS
				agg.earliestResetAtMS = &v
			}
		}
		if strings.EqualFold(strings.TrimSpace(m.Pool), PoolAddon) {
			agg.hasAddon = true
			if agg.addonSum == nil {
				agg.addonSum = DecimalZero()
			}
			agg.addonSum = DecimalAdd(agg.addonSum, rem)
			if rem.Sign() > 0 {
				agg.hasActiveAddon = true
				if normScope == "*" {
					globalActiveAddonByUnit[normUnit] = DecimalAdd(globalActiveAddonByUnit[normUnit], rem)
				}
			}
		} else {
			agg.hasPrimary = true
			if agg.primarySum == nil {
				agg.primarySum = DecimalZero()
			}
			agg.primarySum = DecimalAdd(agg.primarySum, rem)
		}
	}

	out := make([]ConstraintVerdict, 0, len(poolOrder)+len(windowVerdicts)+len(toolVerdicts))
	for _, k := range poolOrder {
		agg := pools[k]
		cid := "subscription." + k.unit
		if k.scope != "*" {
			cid = cid + "." + k.scope
		}
		if agg.unlimited || globalUnlimitedByUnit[k.unit] {
			out = append(out, ConstraintVerdict{
				ConstraintID:     cid,
				ModelScope:       k.scope,
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictAvailable,
				RecoveryReady:    true,
				ResetAtMS:        agg.earliestResetAtMS,
				Reason:           "subscription_unlimited",
			})
			continue
		}
		if !agg.hasPrimary && !agg.hasAddon {
			continue
		}
		combined := DecimalAdd(agg.primarySum, agg.addonSum)
		hasActiveAddon := agg.hasActiveAddon
		if k.scope != "*" && globalActiveAddonByUnit[k.unit] != nil && globalActiveAddonByUnit[k.unit].Sign() > 0 {
			hasActiveAddon = true
			combined = DecimalAdd(combined, globalActiveAddonByUnit[k.unit])
		}
		if hasActiveAddon || combined.Cmp(minRem) > 0 {
			out = append(out, ConstraintVerdict{
				ConstraintID:     cid,
				ModelScope:       k.scope,
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictAvailable,
				RecoveryReady:    isRemainingRecovered(combined, minRem, recRem),
				ResetAtMS:        agg.earliestResetAtMS,
				Reason:           "subscription_credits_or_addon_available",
			})
		} else {
			out = append(out, ConstraintVerdict{
				ConstraintID:     cid,
				ModelScope:       k.scope,
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictExhausted,
				HardBlock:        hardBlock,
				ResetAtMS:        agg.earliestResetAtMS,
				Reason:           "subscription_primary_and_addon_exhausted",
			})
		}
	}
	out = append(out, windowVerdicts...)
	out = append(out, toolVerdicts...)
	if len(out) == 0 {
		out = append(out, ConstraintVerdict{
			ConstraintID:     "subscription.credits",
			ModelScope:       "*",
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictUnknown,
			Reason:           "subscription_unknown",
		})
	}
	return out
}

func evaluateSubscriptionToolMetric(
	targetKind, targetID string,
	m QuotaMetricItem,
	minRem *big.Rat,
	maxUsedPct float64,
) ConstraintVerdict {
	cid := ToolConstraintID(m.Key)
	toolScope := strings.TrimSpace(m.ModelScope)
	if toolScope == "" || toolScope == "*" || toolScope == "__all__" {
		toolScope = firstNonEmptyStr(m.Key, "tool")
	}
	if m.Unlimited {
		return ConstraintVerdict{
			ConstraintID:     cid,
			ModelScope:       toolScope,
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictAvailable,
			RecoveryReady:    true,
			ResetAtMS:        m.ResetAtMS,
			Reason:           "subscription_tool_quota_unlimited",
		}
	}

	exhausted := false
	hasEvidence := false
	if m.Remaining != nil {
		if rem, err := ParseDecimal(*m.Remaining); err == nil {
			hasEvidence = true
			if rem.Cmp(minRem) <= 0 {
				exhausted = true
			}
		}
	}
	if m.UsedPercent != nil {
		hasEvidence = true
		if *m.UsedPercent >= maxUsedPct {
			exhausted = true
		}
	}
	if !hasEvidence && strings.EqualFold(strings.TrimSpace(m.Status), MetricStatusExhausted) {
		hasEvidence = true
		exhausted = true
	}

	if exhausted {
		// Tool/MCP call limits cannot be proven equivalent to inference model routing scopes;
		// report as display-only warning and never escalate to a ModelScope="*" global lease.
		return ConstraintVerdict{
			ConstraintID:     cid,
			ModelScope:       toolScope,
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictDisplayOnly,
			ResetAtMS:        m.ResetAtMS,
			Reason:           "subscription_tool_quota_exhausted_display_only",
		}
	}
	if hasEvidence {
		return ConstraintVerdict{
			ConstraintID:     cid,
			ModelScope:       toolScope,
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictAvailable,
			RecoveryReady:    true,
			ResetAtMS:        m.ResetAtMS,
			Reason:           "subscription_tool_quota_available",
		}
	}
	return ConstraintVerdict{
		ConstraintID:     cid,
		ModelScope:       toolScope,
		EffectTargetKind: targetKind,
		EffectTargetID:   targetID,
		Verdict:          VerdictDisplayOnly,
		ResetAtMS:        m.ResetAtMS,
		Reason:           "subscription_tool_quota_unknown",
	}
}

func evaluateNewAPI(pool, effectKind, targetID string, metrics []QuotaMetricItem, hardBlock bool, minRem, recRem *big.Rat) []ConstraintVerdict {
	for _, m := range metrics {
		if m.Kind == KindCost {
			continue
		}
		if m.Unlimited {
			return []ConstraintVerdict{{
				ConstraintID:     m.Key,
				ModelScope:       "*",
				EffectTargetKind: effectKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictDisplayOnly,
				RecoveryReady:    true,
				Reason:           "newapi_unlimited",
			}}
		}
		if m.Remaining == nil {
			return []ConstraintVerdict{{
				ConstraintID:     m.Key,
				ModelScope:       "*",
				EffectTargetKind: effectKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictUnknown,
				Reason:           "newapi_unknown",
			}}
		}
		rem, err := ParseDecimal(*m.Remaining)
		if err != nil {
			continue
		}
		if rem.Cmp(minRem) <= 0 {
			return []ConstraintVerdict{{
				ConstraintID:     firstNonEmptyStr(m.Key, "newapi."+pool),
				ModelScope:       "*",
				EffectTargetKind: effectKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictExhausted,
				HardBlock:        hardBlock,
				Reason:           "newapi_quota_exhausted",
			}}
		}
		return []ConstraintVerdict{{
			ConstraintID:     firstNonEmptyStr(m.Key, "newapi."+pool),
			ModelScope:       "*",
			EffectTargetKind: effectKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictAvailable,
			RecoveryReady:    isRemainingRecovered(rem, minRem, recRem),
			Reason:           "newapi_quota_available",
		}}
	}
	return []ConstraintVerdict{{
		ConstraintID:     "newapi." + pool,
		ModelScope:       "*",
		EffectTargetKind: effectKind,
		EffectTargetID:   targetID,
		Verdict:          VerdictUnknown,
		Reason:           "newapi_no_metrics",
	}}
}

func evaluateWindowOrMeterSource(
	targetKind, targetID string,
	metrics []QuotaMetricItem,
	hardBlock bool,
	minRem, recRem *big.Rat,
	maxUsedPct float64,
	recUsedPct *float64,
) []ConstraintVerdict {
	out := make([]ConstraintVerdict, 0, len(metrics))
	for _, m := range metrics {
		if m.Kind == KindCost {
			continue
		}
		out = append(out, evaluateSingleWindowOrCredit(targetKind, targetID, m, hardBlock, minRem, recRem, maxUsedPct, recUsedPct))
	}
	if len(out) == 0 {
		out = append(out, ConstraintVerdict{
			ConstraintID:     "quota",
			ModelScope:       "*",
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictUnknown,
			Reason:           "no_actionable_metrics",
		})
	}
	return out
}

func evaluateSingleWindowOrCredit(
	targetKind, targetID string,
	m QuotaMetricItem,
	hardBlock bool,
	minRem, recRem *big.Rat,
	maxUsedPct float64,
	recUsedPct *float64,
) ConstraintVerdict {
	scope := normalizeModelScope(m.ModelScope)
	cid := firstNonEmptyStr(m.Key, "quota")
	if m.Unlimited {
		return ConstraintVerdict{
			ConstraintID:     cid,
			ModelScope:       scope,
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictAvailable,
			RecoveryReady:    true,
			ResetAtMS:        m.ResetAtMS,
			Reason:           "unlimited",
		}
	}
	if m.Remaining != nil {
		if rem, err := ParseDecimal(*m.Remaining); err == nil {
			if rem.Cmp(minRem) <= 0 {
				return ConstraintVerdict{
					ConstraintID:     cid,
					ModelScope:       scope,
					EffectTargetKind: targetKind,
					EffectTargetID:   targetID,
					Verdict:          VerdictExhausted,
					HardBlock:        hardBlock,
					ResetAtMS:        m.ResetAtMS,
					Reason:           "remaining_exhausted",
				}
			}
			// 若同时提供 used_percent 且已达到 maxUsedPct，亦判耗尽。
			if m.UsedPercent != nil && *m.UsedPercent >= maxUsedPct {
				return ConstraintVerdict{
					ConstraintID:     cid,
					ModelScope:       scope,
					EffectTargetKind: targetKind,
					EffectTargetID:   targetID,
					Verdict:          VerdictExhausted,
					HardBlock:        hardBlock,
					ResetAtMS:        m.ResetAtMS,
					Reason:           "window_percent_exhausted",
				}
			}
			recovered := isRemainingRecovered(rem, minRem, recRem)
			if m.UsedPercent != nil && recUsedPct != nil && *m.UsedPercent > *recUsedPct {
				recovered = false
			}
			return ConstraintVerdict{
				ConstraintID:     cid,
				ModelScope:       scope,
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictAvailable,
				RecoveryReady:    recovered,
				ResetAtMS:        m.ResetAtMS,
				Reason:           "available",
			}
		}
	}
	if m.UsedPercent != nil {
		if *m.UsedPercent >= maxUsedPct {
			return ConstraintVerdict{
				ConstraintID:     cid,
				ModelScope:       scope,
				EffectTargetKind: targetKind,
				EffectTargetID:   targetID,
				Verdict:          VerdictExhausted,
				HardBlock:        hardBlock,
				ResetAtMS:        m.ResetAtMS,
				Reason:           "window_percent_exhausted",
			}
		}
		recovered := *m.UsedPercent < maxUsedPct
		if recUsedPct != nil {
			recovered = *m.UsedPercent <= *recUsedPct
		}
		return ConstraintVerdict{
			ConstraintID:     cid,
			ModelScope:       scope,
			EffectTargetKind: targetKind,
			EffectTargetID:   targetID,
			Verdict:          VerdictAvailable,
			RecoveryReady:    recovered,
			ResetAtMS:        m.ResetAtMS,
			Reason:           "window_available",
		}
	}
	return ConstraintVerdict{
		ConstraintID:     cid,
		ModelScope:       scope,
		EffectTargetKind: targetKind,
		EffectTargetID:   targetID,
		Verdict:          VerdictUnknown,
		ResetAtMS:        m.ResetAtMS,
		Reason:           "metric_unknown",
	}
}

// EvaluateSampleTransition 结合连续不同新鲜样本防抖（默认 2 次）与滞回恢复阈值做出租约决策。
// 参数：
// - prevConsecutive: 之前连续耗尽样本计数；
// - hasActiveLease: 该约束当前是否存在活跃租约；
// - isNewDistinctSample: 本次样本是否来自新的实际抓取（observation_seq 严格推进）；
// - threshold: 阈值与防抖配置。
func EvaluateSampleTransition(
	verdict ConstraintVerdict,
	prevConsecutive int,
	hasActiveLease bool,
	isNewDistinctSample bool,
	threshold *ThresholdConfig,
) TransitionDecision {
	out := TransitionDecision{
		ConstraintID:             verdict.ConstraintID,
		ModelScope:               verdict.ModelScope,
		EffectTargetKind:         verdict.EffectTargetKind,
		EffectTargetID:           verdict.EffectTargetID,
		Decision:                 DecisionNone,
		Reason:                   verdict.Reason,
		ResetAtMS:                verdict.ResetAtMS,
		NextConsecutiveExhausted: prevConsecutive,
	}
	if !isNewDistinctSample {
		return out
	}

	required := DefaultConsecutiveSamples
	allowHardSingle := false
	if threshold != nil {
		if threshold.ConsecutiveSamples > 0 {
			required = threshold.ConsecutiveSamples
		}
		allowHardSingle = threshold.AllowSingleSampleHardBlock
	}

	switch verdict.Verdict {
	case VerdictExhausted:
		nextCount := prevConsecutive + 1
		out.NextConsecutiveExhausted = nextCount
		if nextCount >= required || (verdict.HardBlock && allowHardSingle) {
			out.Decision = DecisionLease
		}
		return out

	case VerdictAvailable:
		out.NextConsecutiveExhausted = 0
		if hasActiveLease && verdict.RecoveryReady {
			out.Decision = DecisionRevoke
		}
		return out

	default:
		// VerdictDisplayOnly / VerdictUnknown：绝不触发耗尽动作，也重置连续耗尽计数。
		out.NextConsecutiveExhausted = 0
		return out
	}
}

func isRemainingRecovered(val, minRem, recRem *big.Rat) bool {
	if recRem != nil {
		return val.Cmp(recRem) >= 0
	}
	return val.Cmp(minRem) > 0
}

func isSubscriptionMetrics(metrics []QuotaMetricItem) bool {
	for _, m := range metrics {
		if m.Pool == PoolAddon {
			return true
		}
	}
	return false
}

func normalizeModelScope(scope string) string {
	s := strings.TrimSpace(scope)
	if s == "" || s == "*" || strings.EqualFold(s, "__all__") {
		return "*"
	}
	return s
}

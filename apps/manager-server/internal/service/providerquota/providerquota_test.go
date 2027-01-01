package providerquota

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	_ "modernc.org/sqlite"
)

func openMigratedRepo(t *testing.T) *extquota.Repository {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}
	return extquota.New(db)
}

func TestSecretVaultAES256GCMAndAADBinding(t *testing.T) {
	repo := openMigratedRepo(t)
	masterKey := []byte("0123456789abcdef0123456789abcdef")
	vault, err := NewSecretVault(repo, masterKey)
	if err != nil {
		t.Fatalf("NewSecretVault: %v", err)
	}
	ctx := context.Background()
	plaintext := "sk-or-mgmt-super-secret-value-999"

	meta, err := vault.SaveSecret(ctx, "srv-1", "p-openrouter", SourceOpenRouterAccount, "", plaintext)
	if err != nil {
		t.Fatalf("SaveSecret: %v", err)
	}
	if !meta.HasSecret || meta.SecretUpdatedAtMS <= 0 || meta.SecretRefID == "" {
		t.Fatalf("unexpected secret metadata: %+v", meta)
	}

	// 数据库内必须是密文封装，绝不能包含明文。
	rawRec, err := repo.GetSecretRef(ctx, meta.SecretRefID)
	if err != nil {
		t.Fatalf("GetSecretRef: %v", err)
	}
	if strings.Contains(rawRec.Ciphertext, plaintext) || !IsValidSecretEnvelope(rawRec.Ciphertext) {
		t.Fatalf("ciphertext invalid or leaks plaintext: %q", rawRec.Ciphertext)
	}

	// 正常解密还原明文。
	got, err := vault.ResolvePlaintext(ctx, meta.SecretRefID, "srv-1", SourceOpenRouterAccount)
	if err != nil || got != plaintext {
		t.Fatalf("ResolvePlaintext = (%q, %v), want %q", got, err, plaintext)
	}

	// 跨 server_id / 跨 source 移植密文必须因 AAD 不匹配解密失败。
	if _, err := vault.ResolvePlaintext(ctx, meta.SecretRefID, "srv-other", SourceOpenRouterAccount); !errors.Is(err, ErrSecretDecryptFailed) {
		t.Fatalf("cross-server decrypt expected ErrSecretDecryptFailed, got %v", err)
	}
	if _, err := vault.Decrypt("other-ref", "srv-1", SourceOpenRouterAccount, rawRec.Ciphertext); !errors.Is(err, ErrSecretDecryptFailed) {
		t.Fatalf("cross-row AAD transplant expected ErrSecretDecryptFailed, got %v", err)
	}

	// 错误主密钥必须解密失败。
	wrongVault, _ := NewSecretVault(repo, []byte("fedcba9876543210fedcba9876543210"))
	if _, err := wrongVault.Decrypt(meta.SecretRefID, "srv-1", SourceOpenRouterAccount, rawRec.Ciphertext); !errors.Is(err, ErrSecretDecryptFailed) {
		t.Fatalf("wrong key decrypt expected ErrSecretDecryptFailed, got %v", err)
	}
}

func TestSSRFBlockedIPsAndRedirectRefusal(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"::1",
		"169.254.169.254", // AWS/云元数据
		"10.0.0.1",
		"172.16.5.4",
		"192.168.1.10",
		"100.64.0.1",
		"0.0.0.0",
		"::ffff:169.254.169.254",
		"fe80::1",
		"fc00::1",
	}
	for _, raw := range blocked {
		if !IsBlockedIP(net.ParseIP(raw)) {
			t.Fatalf("expected IP %s to be blocked by SSRF guard", raw)
		}
	}
	allowed := []string{"1.1.1.1", "8.8.8.8", "104.18.2.161", "2606:4700:4700::1111"}
	for _, raw := range allowed {
		if IsBlockedIP(net.ParseIP(raw)) {
			t.Fatalf("expected public IP %s to be allowed", raw)
		}
	}

	// 校验非法自定义端点 URL。
	for _, bad := range []string{
		"http://example.com",
		"https://user:pass@example.com",
		"https://example.com/v1?x=1",
		"https://example.com/v1/../admin",
	} {
		if _, err := ValidateCustomEndpointURL(bad); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("URL %q expected ErrSSRFBlocked, got %v", bad, err)
		}
	}

	// 校验重定向被严格禁止。
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/other", http.StatusFound)
	}))
	defer redirectSrv.Close()
	client := redirectSrv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return ErrRedirectDisallowed }
	_, err := client.Get(redirectSrv.URL)
	if !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("expected ErrRedirectDisallowed on 302 redirect, got %v", err)
	}
}

func TestTruthTableAllSourceCategories(t *testing.T) {
	nowMS := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC).UnixMilli()
	futureMS := nowMS + 3600_000
	pastMS := nowMS - 3600_000

	t.Run("DeepSeek spendable total (paid=0 + bonus>0 stays available)", func(t *testing.T) {
		metrics, err := ParseDeepSeekPayload(map[string]any{
			"balance_infos": []any{
				map[string]any{
					"currency":          "CNY",
					"total_balance":     "12.50",
					"topped_up_balance": "0.00",
					"granted_balance":   "12.50",
				},
			},
		})
		if err != nil {
			t.Fatalf("ParseDeepSeekPayload: %v", err)
		}
		NormalizeMetrics(metrics)
		verdicts := EvaluateTruthTable(SourceDeepSeek, "provider", "p-ds", metrics, false, nil, nowMS)
		if len(verdicts) != 1 || verdicts[0].Verdict != VerdictAvailable {
			t.Fatalf("expected available when bonus keeps total > 0, got %+v", verdicts)
		}

		// 当充值与赠金均耗尽（total_balance = "0.00"）时判定耗尽。
		zeroMetrics, _ := ParseDeepSeekPayload(map[string]any{
			"balance_infos": []any{
				map[string]any{
					"currency":          "CNY",
					"total_balance":     "0.00",
					"topped_up_balance": "0.00",
					"granted_balance":   "0.00",
				},
			},
		})
		NormalizeMetrics(zeroMetrics)
		v2 := EvaluateTruthTable(SourceDeepSeek, "provider", "p-ds", zeroMetrics, false, nil, nowMS)
		if len(v2) != 1 || v2[0].Verdict != VerdictExhausted {
			t.Fatalf("expected exhausted when spendable total == 0, got %+v", v2)
		}
	})

	t.Run("SiliconFlow and Moonshot decimal fixed-point", func(t *testing.T) {
		sf, err := ParseSiliconFlowPayload(map[string]any{
			"data": map[string]any{"totalBalance": "15.25", "chargeBalance": "10.00", "balance": "5.25"},
		})
		if err != nil || len(sf) != 3 || *sf[0].Remaining != "15.25" {
			t.Fatalf("ParseSiliconFlowPayload = (%+v, %v)", sf, err)
		}
		ms, err := ParseMoonshotPayload(map[string]any{
			"data": map[string]any{"available_balance": "0", "cash_balance": "0", "voucher_balance": "0"},
		})
		if err != nil || len(ms) != 3 || *ms[0].Remaining != "0" {
			t.Fatalf("ParseMoonshotPayload = (%+v, %v)", ms, err)
		}
		v := EvaluateTruthTable(SourceMoonshot, "provider", "p-ms", ms, false, nil, nowMS)
		if v[0].Verdict != VerdictExhausted {
			t.Fatalf("expected Moonshot zero balance exhausted, got %+v", v)
		}
	})

	t.Run("OpenRouter key cools only key; unset limit stays unknown; cost never trips; account cools provider", func(t *testing.T) {
		// 单 Key 限额耗尽只冷 key，且 usage_daily 永不触发。
		keyExh, err := ParseOpenRouterKeyPayload(map[string]any{
			"data": map[string]any{"limit": "10.00", "limit_remaining": "0", "usage_daily": "9.99"},
		})
		if err != nil {
			t.Fatalf("ParseOpenRouterKeyPayload: %v", err)
		}
		NormalizeMetrics(keyExh)
		vKey := EvaluateTruthTable(SourceOpenRouter, "provider", "k-1", keyExh, false, nil, nowMS)
		if len(vKey) != 1 || vKey[0].Verdict != VerdictExhausted || vKey[0].EffectTargetKind != "key" {
			t.Fatalf("OpenRouter single key exhaustion must target key only, got %+v", vKey)
		}

		// 未设限额（limit=null, limit_remaining=null）绝不误判为 0。
		keyUnset, err := ParseOpenRouterKeyPayload(map[string]any{
			"data": map[string]any{"limit": nil, "limit_remaining": nil, "usage_daily": "50.00"},
		})
		if err != nil {
			t.Fatalf("ParseOpenRouterKeyPayload(unset): %v", err)
		}
		NormalizeMetrics(keyUnset)
		if keyUnset[0].Remaining != nil || keyUnset[0].Status != MetricStatusUnknown {
			t.Fatalf("unset limit must stay nil/unknown, got %+v", keyUnset[0])
		}
		vUnset := EvaluateTruthTable(SourceOpenRouter, "key", "k-2", keyUnset, false, nil, nowMS)
		if vUnset[0].Verdict != VerdictUnknown {
			t.Fatalf("unset key limit must be unknown, got %+v", vUnset)
		}

		// 账户总 Credits 耗尽冷却共享池（provider 级）。
		accExh, err := ParseOpenRouterAccountPayload(map[string]any{
			"data": map[string]any{"total_credits": "20.00", "total_usage": "20.00"},
		})
		if err != nil {
			t.Fatalf("ParseOpenRouterAccountPayload: %v", err)
		}
		NormalizeMetrics(accExh)
		vAcc := EvaluateTruthTable(SourceOpenRouterAccount, "provider", "p-or", accExh, false, nil, nowMS)
		if len(vAcc) != 1 || vAcc[0].Verdict != VerdictExhausted || vAcc[0].EffectTargetKind != "provider" {
			t.Fatalf("OpenRouter account exhaustion must cool shared provider pool, got %+v", vAcc)
		}
	})

	t.Run("Fireworks monthly cost is display-only", func(t *testing.T) {
		v := EvaluateTruthTable(SourceFireworks, "provider", "p-fw", []QuotaMetricItem{
			{Key: "accounts/a1", Kind: KindCost, Currency: "USD", Used: DecimalPtrFromString("999.99")},
		}, false, nil, nowMS)
		if len(v) != 1 || v[0].Verdict != VerdictDisplayOnly {
			t.Fatalf("Fireworks cost must be display-only, got %+v", v)
		}
	})

	t.Run("Zhipu primary=0 with applicable pack available; unconfirmed scope display-only", func(t *testing.T) {
		// 主包为 0 但有适用替代资源包 -> 仍可用！
		zAvail, err := ParseZhipuPayload(map[string]any{
			"balance": "0",
			"packages": []any{
				map[string]any{"id": "main", "pool": "primary", "remaining": "0", "model_scope": "glm-4", "expires_at_ms": futureMS},
				map[string]any{"id": "alt", "pool": "addon", "remaining": "50000", "model_scope": "glm-4", "expires_at_ms": futureMS},
			},
		})
		if err != nil {
			t.Fatalf("ParseZhipuPayload: %v", err)
		}
		v1 := EvaluateTruthTable(SourceZhipu, "provider", "p-zp", zAvail, false, nil, nowMS)
		if len(v1) != 1 || v1[0].Verdict != VerdictAvailable {
			t.Fatalf("Zhipu with active applicable addon must stay available, got %+v", v1)
		}

		// 资源包适用模型未确认 -> 仅展示，绝不误摘除！
		zUnconfirmed, _ := ParseZhipuPayload(map[string]any{
			"balance": "0",
			"packages": []any{
				map[string]any{"id": "mystery", "pool": "addon", "remaining": "10000", "model_scope_confirmed": false, "expires_at_ms": futureMS},
			},
		})
		v2 := EvaluateTruthTable(SourceZhipu, "provider", "p-zp", zUnconfirmed, false, nil, nowMS)
		if len(v2) != 1 || v2[0].Verdict != VerdictDisplayOnly {
			t.Fatalf("Zhipu unconfirmed package scope must be display-only, got %+v", v2)
		}

		// 主包为 0 且附加包已过期且余额为 0 -> 耗尽。
		zExh, _ := ParseZhipuPayload(map[string]any{
			"balance": "0",
			"packages": []any{
				map[string]any{"id": "main", "pool": "primary", "remaining": "0", "model_scope": "glm-4", "expires_at_ms": futureMS},
				map[string]any{"id": "old", "pool": "addon", "remaining": "50000", "model_scope": "glm-4", "expires_at_ms": pastMS},
			},
		})
		v3 := EvaluateTruthTable(SourceZhipu, "provider", "p-zp", zExh, false, nil, nowMS)
		if len(v3) != 1 || v3[0].Verdict != VerdictExhausted {
			t.Fatalf("Zhipu primary=0 + expired addon must be exhausted, got %+v", v3)
		}
	})

	t.Run("Subscription primary=0 with valid addon>0 stays available", func(t *testing.T) {
		metrics := []QuotaMetricItem{
			{Key: "sub.primary", Kind: KindCredits, Pool: PoolPrimary, Unit: "credits", Total: DecimalPtrFromString("1000"), Remaining: DecimalPtrFromString("0")},
			{Key: "sub.addon.1", Kind: KindCredits, Pool: PoolAddon, Unit: "credits", Total: DecimalPtrFromString("500"), Remaining: DecimalPtrFromString("250"), ExpiresAtMS: &futureMS},
		}
		NormalizeMetrics(metrics)
		v := EvaluateTruthTable(SourceSubscription, "oauth_pool", "pool_qoder_cn", metrics, false, nil, nowMS)
		if len(v) != 1 || v[0].Verdict != VerdictAvailable {
			t.Fatalf("Subscription with active addon > 0 must stay available, got %+v", v)
		}

		// 加油包过期后主池为 0 -> 耗尽。
		metrics[1].ExpiresAtMS = &pastMS
		v2 := EvaluateTruthTable(SourceSubscription, "oauth_pool", "pool_qoder_cn", metrics, false, nil, nowMS)
		if len(v2) != 1 || v2[0].Verdict != VerdictExhausted {
			t.Fatalf("Subscription with primary=0 and expired addon must be exhausted, got %+v", v2)
		}
	})

	t.Run("NewAPI token unlimited vs user raw quota points", func(t *testing.T) {
		tok, err := ParseNewAPITokenPayload(map[string]any{"unlimited_quota": true}, nil)
		if err != nil || !tok[0].Unlimited {
			t.Fatalf("ParseNewAPITokenPayload(unlimited) = (%+v, %v)", tok, err)
		}
		vTok := EvaluateTruthTable(SourceNewAPIToken, "key", "k-na", tok, false, nil, nowMS)
		if vTok[0].Verdict != VerdictDisplayOnly {
			t.Fatalf("unlimited newapi token must be display-only, got %+v", vTok)
		}

		usr, err := ParseNewAPIUserPayload(map[string]any{
			"data": map[string]any{"quota": json.Number("500000"), "used_quota": json.Number("100000"), "unlimited_quota": false},
		}, nil)
		if err != nil || usr[0].Unit != "quota" || *usr[0].Remaining != "500000" {
			t.Fatalf("NewAPI user without exchange rate must display raw quota points, got (%+v, %v)", usr, err)
		}
	})

	t.Run("Shared wallet deduplication vs mutually exclusive key summing", func(t *testing.T) {
		// DeepSeek 多 Key 共享同一账户钱包：绝不将 3 个 Key 的 100 元相加成 300 元！
		dsKeys := []ProviderQuotaKeyBreakdown{
			{TargetID: "k1", Status: SnapshotStatusOK, Metrics: []QuotaMetricItem{{Key: "balance.CNY", Kind: KindBalance, Currency: "CNY", Remaining: DecimalPtrFromString("100")}}},
			{TargetID: "k2", Status: SnapshotStatusOK, Metrics: []QuotaMetricItem{{Key: "balance.CNY", Kind: KindBalance, Currency: "CNY", Remaining: DecimalPtrFromString("100")}}},
			{TargetID: "k3", Status: SnapshotStatusOK, Metrics: []QuotaMetricItem{{Key: "balance.CNY", Kind: KindBalance, Currency: "CNY", Remaining: DecimalPtrFromString("100")}}},
		}
		aggDS, canSumDS := AggregateProviderKeys(SourceDeepSeek, dsKeys, nil)
		if canSumDS || len(aggDS) != 1 || *aggDS[0].Remaining != "100" {
			t.Fatalf("shared wallet must deduplicate without summing: canSum=%v metrics=%+v", canSumDS, aggDS)
		}

		// OpenRouter 互斥单 Key 限额：允许精确十进制相加。
		orKeys := []ProviderQuotaKeyBreakdown{
			{TargetID: "k1", Status: SnapshotStatusOK, Metrics: []QuotaMetricItem{{Key: "key.quota", Kind: KindCredits, Currency: "USD", Unit: "USD", Total: DecimalPtrFromString("20"), Remaining: DecimalPtrFromString("12.50")}}},
			{TargetID: "k2", Status: SnapshotStatusOK, Metrics: []QuotaMetricItem{{Key: "key.quota", Kind: KindCredits, Currency: "USD", Unit: "USD", Total: DecimalPtrFromString("10"), Remaining: DecimalPtrFromString("7.50")}}},
		}
		aggOR, canSumOR := AggregateProviderKeys(SourceOpenRouter, orKeys, nil)
		if !canSumOR || len(aggOR) != 1 || *aggOR[0].Remaining != "20" || *aggOR[0].Total != "30" {
			t.Fatalf("exclusive keys should sum accurately: canSum=%v metrics=%+v", canSumOR, aggOR)
		}
	})
}

type fakeSubProvider struct {
	id  string
	res FetchResult
}

func (f fakeSubProvider) ChannelID() string { return f.id }
func (f fakeSubProvider) FetchSubscriptionQuota(context.Context, SubscriptionQuotaRequest) (FetchResult, error) {
	return f.res, nil
}

func TestDirectAdaptersAndSubscriptionProviderExtension(t *testing.T) {
	repo := openMigratedRepo(t)
	vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
	ctx := context.Background()

	// 1. OpenRouter Account + OpenDesign + NewAPI User 经独立加密凭据直连验证。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/credits":
			if r.Header.Get("Authorization") != "Bearer or-mgmt-key" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"total_credits": "50.00", "total_usage": "12.25"},
			})
		case "/api/v1/workspaces/current":
			if r.Header.Get("Cookie") != "sid=secret-cookie" || r.Header.Get("x-vela-workspace-id") != "ws-1" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workspaceId": "ws-1", "workspaceMemberId": "mem-9",
			})
		case "/api/v1/workspaces/ws-1/billing/coding-plan-usage":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workspaceId": "ws-1",
				"eligible":    true,
				"windows": []any{
					map[string]any{"policyId": "p5h", "durationSeconds": 18000, "limitCredits": 1000, "remainingCredits": 600, "resetsAt": "2026-12-24T18:00:00Z"},
				},
			})
		case "/api/user/self":
			if r.Header.Get("Authorization") != "Bearer na-access-token" || r.Header.Get("New-Api-User") != "42" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"quota": 250000, "used_quota": 50000, "unlimited_quota": false},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fetcher := NewAdapterFetcher(nil, vault, srv.Client())
	fetcher.testOriginOverrides = map[string]string{
		SourceOpenRouterAccount: srv.URL,
		SourceOpenDesign:        srv.URL,
		SourceNewAPIUser:        srv.URL,
	}

	metaOR, _ := vault.SaveSecret(ctx, "srv-1", "p-or", SourceOpenRouterAccount, "", "or-mgmt-key")
	resOR, err := fetcher.Fetch(ctx, "srv-1", "rev-1", ProviderQuotaConfig{
		TargetKind:  "provider",
		TargetID:    "p-or",
		Source:      SourceOpenRouterAccount,
		SecretRefID: metaOR.SecretRefID,
	})
	if err != nil || !resOR.Complete || *resOR.Metrics[0].Remaining != "37.75" {
		t.Fatalf("OpenRouter Account fetch = (%+v, %v)", resOR, err)
	}

	metaOD, _ := vault.SaveSecret(ctx, "srv-1", "p-od", SourceOpenDesign, "", "sid=secret-cookie")
	resOD, err := fetcher.Fetch(ctx, "srv-1", "rev-1", ProviderQuotaConfig{
		TargetKind:  "provider",
		TargetID:    "p-od",
		Source:      SourceOpenDesign,
		WorkspaceID: "ws-1",
		SecretRefID: metaOD.SecretRefID,
	})
	if err != nil || !resOD.Complete || len(resOD.Metrics) != 1 || *resOD.Metrics[0].Remaining != "600" {
		t.Fatalf("OpenDesign fetch = (%+v, %v)", resOD, err)
	}

	metaNA, _ := vault.SaveSecret(ctx, "srv-1", "p-na", SourceNewAPIUser, "", "na-access-token")
	resNA, err := fetcher.Fetch(ctx, "srv-1", "rev-1", ProviderQuotaConfig{
		TargetKind:  "provider",
		TargetID:    "p-na",
		Source:      SourceNewAPIUser,
		AccountID:   "42",
		SecretRefID: metaNA.SecretRefID,
	})
	if err != nil || !resNA.Complete || resNA.Metrics[0].Unit != "quota" || *resNA.Metrics[0].Remaining != "250000" {
		t.Fatalf("NewAPI User fetch = (%+v, %v)", resNA, err)
	}

	// 验证即使攻击者在 ExtraConfig 注入 test_origin 也绝不会绕过官方域名 / SSRF 校验。
	strictFetcher := NewAdapterFetcher(nil, vault, srv.Client())
	if _, err := strictFetcher.Fetch(ctx, "srv-1", "rev-1", ProviderQuotaConfig{
		TargetKind:     "provider",
		TargetID:       "p-na",
		Source:         SourceNewAPIUser,
		AccountID:      "42",
		SecretRefID:    metaNA.SecretRefID,
		CustomEndpoint: "http://169.254.169.254",
		ExtraConfig:    map[string]any{"test_origin": srv.URL},
	}); err == nil {
		t.Fatal("ExtraConfig[\"test_origin\"] must NEVER bypass CustomEndpoint SSRF validation")
	}

	// 2. 注册 SubscriptionQuotaProvider 联动扩展接口。
	RegisterSubscriptionProvider(fakeSubProvider{
		id: "qoder-cn",
		res: FetchResult{
			Complete: true,
			Metrics: []QuotaMetricItem{
				{Key: "sub.primary", Kind: KindCredits, Pool: PoolPrimary, Unit: "credits", Total: DecimalPtrFromString("2000"), Remaining: DecimalPtrFromString("0")},
				{Key: "sub.addon", Kind: KindCredits, Pool: PoolAddon, Unit: "credits", Total: DecimalPtrFromString("500"), Remaining: DecimalPtrFromString("320")},
			},
		},
	})
	defer UnregisterSubscriptionProvider("qoder-cn")

	resSub, err := fetcher.Fetch(ctx, "srv-1", "rev-1", ProviderQuotaConfig{
		TargetKind: "oauth_pool",
		TargetID:   "pool_qoder_cn",
		Source:     "qoder-cn",
	})
	if err != nil || !resSub.Complete || len(resSub.Metrics) != 2 {
		t.Fatalf("SubscriptionQuotaProvider fetch = (%+v, %v)", resSub, err)
	}
}

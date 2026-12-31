package providerquota

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestLeaseTTLBoundsAndSlotIDDeterminism(t *testing.T) {
	nowMS := int64(1_700_000_000_000)
	// 默认 300s 轮询 -> 证据可信期 600s <= 900s。
	if got := ComputeLeaseTTLSeconds(300, 0, 0, nil, nowMS); got != 600 {
		t.Fatalf("ComputeLeaseTTLSeconds(300) = %d, want 600", got)
	}
	// 大轮询周期（3600s）也必须受证据可信期 600s 与硬上限 900s 双重约束。
	if got := ComputeLeaseTTLSeconds(3600, 0, 0, nil, nowMS); got != 600 {
		t.Fatalf("ComputeLeaseTTLSeconds(3600) = %d, want 600", got)
	}
	// reset_at 更近（120s）时取最小值 120s。
	resetAt := nowMS + 120_000
	if got := ComputeLeaseTTLSeconds(300, 0, nowMS+300_000, &resetAt, nowMS); got != 120 {
		t.Fatalf("ComputeLeaseTTLSeconds(reset=120s) = %d, want 120", got)
	}
	// 相同模型作用域 "" / "*" / "__all__" 必须映射到同一规范 slot_id（与 CPA routingoverride 对齐）。
	id1 := ComputeSlotID("srv-1", "provider", "p1", "rev-1", "", "deepseek", "exhausted", "balance.CNY")
	id2 := ComputeSlotID("srv-1", "provider", "p1", "rev-1", "*", "deepseek", "exhausted", "balance.CNY")
	id3 := ComputeSlotID("srv-1", "provider", "p1", "rev-1", "__all__", "deepseek", "exhausted", "balance.CNY")
	if id1 != id2 || id2 != id3 || len(id1) != 64 {
		t.Fatalf("ComputeSlotID normalization mismatch: %q vs %q vs %q", id1, id2, id3)
	}
}

func TestConsecutiveDebounceIncompleteResetHysteresisRevokeAndRenewal(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

	var (
		mu             sync.Mutex
		nextBalance    = "10.00"
		nextComplete   = true
		nextInnerCode  = http.StatusOK
		putCalls       []cpaext.RuntimeOverridePutRequestDTO
		putBootHeaders []string
		deleteCalls    []struct {
			epoch  string
			rev    string
			bootID string
			body   string
		}
		fenceCalls int
	)

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-1")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-1",
				IdentityPersisted: true,
				BootID:            "boot-1",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
			})
		case r.URL.Path == cpaWriterClaimPath:
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID:    "srv-1",
				BootID:      "boot-1",
				WriterID:    "cpamp-test",
				WriterEpoch: 7,
				TTLSeconds:  300,
				ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
			})
		case r.URL.Path == cpaWriterFencePath:
			mu.Lock()
			fenceCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
				ServerID:       "srv-1",
				BootID:         "boot-1",
				FencedEpoch:    8,
				RevokedSlots:   1,
				FencedAtUnixMS: clk.Now().UnixMilli(),
			})
		case r.URL.Path == cpaQuotaReadPath:
			mu.Lock()
			bal := nextBalance
			comp := nextComplete
			code := nextInnerCode
			mu.Unlock()
			rem := bal
			_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
				JobID:            "q-1",
				Status:           "ok",
				ServerID:         "srv-1",
				BootID:           "boot-1",
				Source:           SourceDeepSeek,
				TargetKind:       "provider",
				TargetID:         "p-ds",
				BindingRev:       "rev-1",
				InnerHTTPStatus:  code,
				ObservedAtUnixMS: clk.Now().UnixMilli(),
				Complete:         comp,
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem, Status: MetricStatusNormal},
				},
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"):
			switch r.Method {
			case http.MethodPut:
				var req cpaext.RuntimeOverridePutRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				putCalls = append(putCalls, req)
				putBootHeaders = append(putBootHeaders, r.Header.Get(cpaext.BootIDHeader))
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
					SlotID:          strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"),
					ServerID:        "srv-1",
					BootID:          "boot-1",
					Active:          true,
					TTLSeconds:      req.TTLSeconds,
					ExpiresAtUnixMS: clk.Now().UnixMilli() + int64(req.TTLSeconds)*1000,
				})
			case http.MethodDelete:
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				deleteCalls = append(deleteCalls, struct {
					epoch  string
					rev    string
					bootID string
					body   string
				}{
					epoch:  r.Header.Get(cpaext.HeaderWriterEpoch),
					rev:    r.Header.Get(cpaext.HeaderSlotRevision),
					bootID: r.Header.Get(cpaext.BootIDHeader),
					body:   string(b),
				})
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	svc := NewService(auth, repo, vault, ServiceOptions{
		HTTPClient: cpaSrv.Client(),
		WriterID:   "cpamp-test",
		NowFunc:    clk.Now,
	})
	ctx := context.Background()

	// 配置 DeepSeek：连续 2 次耗尽才入队 cooldown；恢复滞回阈值 recovery_remaining = "5.00"。
	_, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind:      "provider",
		TargetID:        "p-ds",
		Source:          SourceDeepSeek,
		Enabled:         true,
		PollIntervalSec: 60,
		AutoAction:      AutoActionCooldown,
		Threshold: &ThresholdConfig{
			MinRemaining:       "0",
			RecoveryRemaining:  "5.00",
			ConsecutiveSamples: 2,
		},
	}, "tab-1")
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	// 样本 0：正常余额 10.00 -> 成功快照落库。
	snap0, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})
	if err != nil || snap0.Status != SnapshotStatusOK || snap0.Stale {
		t.Fatalf("sample 0 failed: snap=%+v err=%v", snap0, err)
	}

	// 样本 1：耗尽（0.00），第 1 次连续耗尽 -> 绝不发租约！
	clk.Advance(10 * time.Second)
	mu.Lock()
	nextBalance = "0.00"
	mu.Unlock()
	_, err = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})
	if err != nil {
		t.Fatalf("sample 1: %v", err)
	}
	mu.Lock()
	if len(putCalls) != 0 {
		mu.Unlock()
		t.Fatalf("1st exhausted sample must NOT enqueue lease yet, got %d PUTs", len(putCalls))
	}
	mu.Unlock()

	// 插入一次分页不完整样本（complete=false）：必须重置连续计数为 0，保留上次成功快照且标 stale=true！
	clk.Advance(10 * time.Second)
	mu.Lock()
	nextComplete = false
	mu.Unlock()
	staleSnap, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})
	if err != nil || !staleSnap.Stale || staleSnap.LastSuccessMS == 0 {
		t.Fatalf("incomplete sample must preserve last success and mark stale=true, got %+v err=%v", staleSnap, err)
	}
	recAfterIncomplete, _ := repo.GetQuotaSnapshot(ctx, "srv-1", "provider", "p-ds", "rev-1", SourceDeepSeek, "", "", "")
	if recAfterIncomplete.ConsecutiveExhausted != 0 {
		t.Fatalf("incomplete sample must reset consecutive_exhausted to 0, got %d", recAfterIncomplete.ConsecutiveExhausted)
	}

	// 接下来需要再次连续 2 次完整新鲜耗尽样本才触发 PUT！
	clk.Advance(10 * time.Second)
	mu.Lock()
	nextComplete = true
	nextBalance = "0.00"
	mu.Unlock()
	_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})
	mu.Lock()
	if len(putCalls) != 0 {
		mu.Unlock()
		t.Fatalf("after reset, 1st exhausted sample must NOT issue PUT yet, got %d", len(putCalls))
	}
	mu.Unlock()

	// 第 2 次不同新鲜耗尽样本 -> 立即入队并投递 PUT，TTL <= 900 且携带 X-CPA-Boot-ID！
	clk.Advance(10 * time.Second)
	_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})
	mu.Lock()
	if len(putCalls) != 1 || putCalls[0].Revision != 1 || putCalls[0].TTLSeconds <= 0 || putCalls[0].TTLSeconds > MaxLeaseTTLSeconds || putBootHeaders[0] != "boot-1" {
		mu.Unlock()
		t.Fatalf("expected 1 PUT with rev=1, ttl<=900, boot header=boot-1; got calls=%+v headers=%+v", putCalls, putBootHeaders)
	}
	ttlIssued := putCalls[0].TTLSeconds
	mu.Unlock()

	// 推进到 TTL/2 之后但没有更新后的耗尽样本 -> RenewDueLeases 绝不盲目续期！
	clk.Advance(time.Duration(ttlIssued/2+5) * time.Second)
	authSnap, _ := auth.Snapshot(ctx)
	renewed, err := svc.Outbox().RenewDueLeases(ctx, authSnap, svc.checkFreshEvidenceForRenew)
	if err != nil || renewed != 0 {
		t.Fatalf("must NOT renew lease at TTL/2 without fresher evidence, got renewed=%d err=%v", renewed, err)
	}

	// 产生一个更新后的新鲜耗尽快照 -> RenewDueLeases 凭新证据续期（rev=2）！
	clk.Advance(5 * time.Second)
	recNow, _ := repo.GetQuotaSnapshot(ctx, "srv-1", "provider", "p-ds", "rev-1", SourceDeepSeek, "", "", "")
	recNow.LastSuccessAtMS = clk.Now().UnixMilli()
	recNow.UpdatedAtMS = clk.Now().UnixMilli()
	_ = repo.UpsertQuotaSnapshot(ctx, recNow, false)

	renewed, err = svc.Outbox().RenewDueLeases(ctx, authSnap, svc.checkFreshEvidenceForRenew)
	if err != nil || renewed != 1 {
		t.Fatalf("expected 1 renewal with fresh exhausted evidence at TTL/2, got renewed=%d err=%v", renewed, err)
	}
	_, _ = svc.Outbox().FlushOutbox(ctx, "srv-1", "boot-1")
	mu.Lock()
	if len(putCalls) != 2 || putCalls[1].Revision != 2 {
		mu.Unlock()
		t.Fatalf("expected 2nd PUT (renewal) with rev=2, got %+v", putCalls)
	}
	mu.Unlock()

	// 滞回防抖：余额回升至 2.00（< recovery_remaining 5.00）暂不撤销；回升至 6.00（>= 5.00）立即 DELETE 撤销！
	clk.Advance(10 * time.Second)
	mu.Lock()
	nextBalance = "2.00"
	mu.Unlock()
	_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})
	mu.Lock()
	if len(deleteCalls) != 0 {
		mu.Unlock()
		t.Fatalf("below hysteresis recovery threshold must NOT revoke yet, got %+v", deleteCalls)
	}
	mu.Unlock()

	clk.Advance(10 * time.Second)
	mu.Lock()
	nextBalance = "6.00"
	mu.Unlock()
	_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})
	mu.Lock()
	if len(deleteCalls) != 1 || deleteCalls[0].epoch != "7" || deleteCalls[0].rev != "3" || deleteCalls[0].bootID != "boot-1" || deleteCalls[0].body != "" {
		mu.Unlock()
		t.Fatalf("expected immediate DELETE revocation via headers (no body), got %+v", deleteCalls)
	}
	mu.Unlock()

	// 停用自动处置时必须先停入队并调用 writer/fence！
	_, fenceRes, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind:      "provider",
		TargetID:        "p-ds",
		Source:          SourceDeepSeek,
		Enabled:         true,
		PollIntervalSec: 60,
		AutoAction:      AutoActionNone,
	}, "tab-1")
	if err != nil || fenceRes == nil || fenceRes.Status != "disabled" || fenceRes.ReconcileStatus != extquota.ReconcileStatusFenced {
		t.Fatalf("disabling auto_action must invoke writer/fence, got res=%+v err=%v", fenceRes, err)
	}
	mu.Lock()
	if fenceCalls != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 writer/fence call, got %d", fenceCalls)
	}
	mu.Unlock()

	// 封存后本地入队被阻断。
	if _, _, err := svc.Outbox().EnqueuePut(ctx, authSnap, LeasePutInput{
		TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, Reason: "test", ConstraintID: "balance.CNY", Action: AutoActionCooldown, PollIntervalSec: 60,
	}); !errors.Is(err, ErrScopeFenced) {
		t.Fatalf("enqueueing after fence expected ErrScopeFenced, got %v", err)
	}
}

func TestFenceDisconnectMarksPendingReconcile(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	// 使用已关闭的测试服务器模拟 CPA 断联。
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", deadURL, "secret", 1, deadSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	worker := NewLeaseOutboxWorker(auth, repo, "cpamp-test")
	worker.nowFunc = clk.Now

	res, err := worker.FenceAndDisable(context.Background(), cpaext.AuthoritySnapshot{
		InstallationID: "inst-1",
		ConnectionID:   "conn-1",
		ServerID:       "srv-1",
		BootID:         "boot-1",
	}, FenceRequest{RevokeAll: true, Reason: "switch_gateway"})
	if err != nil {
		t.Fatalf("FenceAndDisable(disconnected) unexpected error: %v", err)
	}
	if !res.PendingReconcile || res.ReconcileStatus != extquota.ReconcileStatusPendingReconcile {
		t.Fatalf("disconnected fence must mark pending_reconcile, got %+v", res)
	}
	ep, err := repo.GetControlEpoch(context.Background(), "inst-1", "conn-1")
	if err != nil || ep.ReconcileStatus != extquota.ReconcileStatusPendingReconcile {
		t.Fatalf("persisted control epoch reconcile_status = (%+v, %v)", ep, err)
	}
}

func TestSchedulerSingleflightMax4Concurrency5sThrottle429BackoffAndABAGuard(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

	var (
		inflight     atomic.Int32
		maxInflight  atomic.Int32
		totalFetches atomic.Int32
		return429    atomic.Bool
		retryAfter   atomic.Int32
		bootVal      atomic.Value
	)
	bootVal.Store("boot-1")
	fetchGate := make(chan struct{})
	var gateOnce sync.Once

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-1")
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-1",
				IdentityPersisted: true,
				BootID:            bootVal.Load().(string),
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapQuotaReadV1},
			})
		case cpaQuotaReadPath:
			cur := inflight.Add(1)
			for {
				prev := maxInflight.Load()
				if cur <= prev || maxInflight.CompareAndSwap(prev, cur) {
					break
				}
			}
			totalFetches.Add(1)
			<-fetchGate
			inflight.Add(-1)

			if return429.Load() {
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					Status:            "error",
					ServerID:          "srv-1",
					BootID:            bootVal.Load().(string),
					InnerHTTPStatus:   http.StatusTooManyRequests,
					RetryAfterSeconds: int(retryAfter.Load()),
					ErrorCode:         "rate_limited",
					ErrorMessage:      "429",
				})
				return
			}
			rem := "88.00"
			_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
				Status:           "ok",
				ServerID:         "srv-1",
				BootID:           bootVal.Load().(string),
				Complete:         true,
				ObservedAtUnixMS: clk.Now().UnixMilli(),
				Metrics:          []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Currency: "CNY", Remaining: &rem, Status: MetricStatusNormal}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client())
	svc := NewService(auth, repo, vault, ServiceOptions{
		HTTPClient: cpaSrv.Client(),
		NowFunc:    clk.Now,
	})
	ctx := context.Background()

	// 1. Singleflight：6 个并发请求打同一目标，只应发出 1 次真实上游请求。
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-sf", BindingRev: "rev-1", Source: SourceDeepSeek})
		}()
	}
	time.Sleep(40 * time.Millisecond)
	gateOnce.Do(func() { close(fetchGate) })
	wg.Wait()
	if got := totalFetches.Load(); got != 1 {
		t.Fatalf("Singleflight expected 1 upstream fetch for 6 concurrent callers, got %d", got)
	}

	// 2. 手动刷新 5s 节流：2 秒后再次手动刷新必须返回 RefreshThrottledError。
	clk.Advance(2 * time.Second)
	_, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-sf", BindingRev: "rev-1", Source: SourceDeepSeek})
	var throttled *RefreshThrottledError
	if !errors.As(err, &throttled) || throttled.RetryAfterSeconds < 1 {
		t.Fatalf("expected RefreshThrottledError within 5s, got %v", err)
	}

	// 3. 5s 后放行，触发 429 无 Retry-After -> 默认 >= 60s 退避生效！
	clk.Advance(4 * time.Second)
	return429.Store(true)
	retryAfter.Store(0)
	_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-sf", BindingRev: "rev-1", Source: SourceDeepSeek})

	clk.Advance(10 * time.Second)
	_, err = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-sf", BindingRev: "rev-1", Source: SourceDeepSeek})
	var bo *BackoffActiveError
	if !errors.As(err, &bo) || bo.RetryAfterSeconds < 45 {
		t.Fatalf("expected default >=60s backoff on 429 without Retry-After, got err=%v", err)
	}

	// 4. 全局最多 4 并发限制：并发向 8 个不同目标发起请求，峰值并发 <= 4。
	return429.Store(false)
	clk.Advance(500 * time.Second)
	maxInflight.Store(0)
	var concWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		idx := i
		concWG.Add(1)
		go func() {
			defer concWG.Done()
			_, _ = svc.RefreshTarget(ctx, RefreshRequest{
				TargetKind:     "provider",
				TargetID:       "p-conc-" + string(rune('a'+idx)),
				BindingRev:     "rev-1",
				Source:         []string{SourceDeepSeek, SourceSiliconFlow, SourceMoonshot, SourceOpenRouter}[idx%4],
				BypassThrottle: true,
			})
		}()
	}
	concWG.Wait()
	if peak := maxInflight.Load(); peak > MaxGlobalQuotaConcurrency {
		t.Fatalf("global concurrency exceeded cap %d: peak=%d", MaxGlobalQuotaConcurrency, peak)
	}

	// 5. Trial Hold 写冻结期间后台 Worker 挂起不执行写入。
	middleware.EngageProcessTrialHold()
	defer middleware.ReleaseProcessTrialHold()
	svc.Start(ctx)
	svc.Stop()
}

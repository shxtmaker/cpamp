package extcodex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	_ "modernc.org/sqlite"
)

func openWave2TestDB(t *testing.T, migrate bool) *sql.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)", filepath.Join(t.TempDir(), "wave2.sqlite"))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	db.SetMaxOpenConns(8)
	t.Cleanup(func() { _ = db.Close() })
	if migrate {
		if err := sqlite.MigrateExtCPAWave1(db); err != nil {
			t.Fatalf("migrate wave1: %v", err)
		}
		if err := sqlite.MigrateExtCPAWave2(db); err != nil {
			t.Fatalf("migrate wave2: %v", err)
		}
	}
	return db
}

func TestTrialHoldGracefulEmptyReadsWithoutSQL500(t *testing.T) {
	db := openWave2TestDB(t, false)
	repo := New(db)
	ctx := context.Background()

	// 模拟 60s Trial Hold 启动写冻结：表未创建时所有只读方法必须返回空值 + trialHold=true + nil error。
	middleware.EngageProcessStartupWriteFreeze()
	defer middleware.ReleaseProcessStartupWriteFreeze()

	if ready, err := repo.IsSchemaReady(ctx); err != nil || ready {
		t.Fatalf("IsSchemaReady = (%v, %v), want (false, nil)", ready, err)
	}

	if _, th, err := repo.GetActivationSettings(ctx, "srv-1"); err != nil || !th {
		t.Fatalf("GetActivationSettings = (th=%v, err=%v), want (true, nil)", th, err)
	}
	if _, th, err := repo.GetProbePolicy(ctx, "srv-1"); err != nil || !th {
		t.Fatalf("GetProbePolicy = (th=%v, err=%v), want (true, nil)", th, err)
	}
	if items, th, err := repo.ListAccountPolicies(ctx, "srv-1"); err != nil || !th || len(items) != 0 {
		t.Fatalf("ListAccountPolicies = (len=%d, th=%v, err=%v), want (0, true, nil)", len(items), th, err)
	}
	if _, th, err := repo.GetAccountPolicy(ctx, "srv-1", "acc-1"); err != nil || !th {
		t.Fatalf("GetAccountPolicy = (th=%v, err=%v), want (true, nil)", th, err)
	}
	if items, th, err := repo.ListActivationLogs(ctx, "srv-1", "", 20); err != nil || !th || len(items) != 0 {
		t.Fatalf("ListActivationLogs = (len=%d, th=%v, err=%v), want (0, true, nil)", len(items), th, err)
	}
	if resetAt, th, err := repo.FindLatestConfirmedResetAtMS(ctx, "srv-1", "acc-1"); err != nil || !th || resetAt != 0 {
		t.Fatalf("FindLatestConfirmedResetAtMS = (%d, th=%v, err=%v), want (0, true, nil)", resetAt, th, err)
	}
	if items, th, err := repo.ListUncertainActivationLogs(ctx, "srv-1", 20); err != nil || !th || len(items) != 0 {
		t.Fatalf("ListUncertainActivationLogs = (len=%d, th=%v, err=%v), want (0, true, nil)", len(items), th, err)
	}
	if _, th, err := repo.GetTaskBudget(ctx, "srv-1", "activation", "acc-1", "2026-12-24"); err != nil || !th {
		t.Fatalf("GetTaskBudget = (th=%v, err=%v), want (true, nil)", th, err)
	}
	if _, th, err := repo.GetTaskStep(ctx, "srv-1", "run-1", "step-1"); err != nil || !th {
		t.Fatalf("GetTaskStep = (th=%v, err=%v), want (true, nil)", th, err)
	}
	if _, th, err := repo.GetProbeRun(ctx, "srv-1", "run-1"); err != nil || !th {
		t.Fatalf("GetProbeRun = (th=%v, err=%v), want (true, nil)", th, err)
	}
	if items, th, err := repo.ListProbeRuns(ctx, "srv-1", "", 0, 20); err != nil || !th || len(items) != 0 {
		t.Fatalf("ListProbeRuns = (len=%d, th=%v, err=%v), want (0, true, nil)", len(items), th, err)
	}
	if items, th, err := repo.ListResponseObservations(ctx, "srv-1", "", 0, 20); err != nil || !th || len(items) != 0 {
		t.Fatalf("ListResponseObservations = (len=%d, th=%v, err=%v), want (0, true, nil)", len(items), th, err)
	}
	if items, th, err := repo.ListCoverageWindows(ctx, "srv-1", "", 20); err != nil || !th || len(items) != 0 {
		t.Fatalf("ListCoverageWindows = (len=%d, th=%v, err=%v), want (0, true, nil)", len(items), th, err)
	}

	// 写操作在冻结期间必须返回 ErrWriteFrozen，且携带 trial_hold/write_frozen 与 HTTPStatus()==503。
	writeErr := repo.SaveActivationSettings(ctx, codexcontract.ActivationSettings{ServerID: "srv-1", Enabled: true})
	if !errors.Is(writeErr, ErrWriteFrozen) {
		t.Fatalf("SaveActivationSettings err = %v, want ErrWriteFrozen", writeErr)
	}
	var coded interface{ HTTPStatus() int }
	if !errors.As(writeErr, &coded) || coded.HTTPStatus() != 503 {
		t.Fatalf("ErrWriteFrozen must expose HTTPStatus()==503, got %v", writeErr)
	}
	if !errors.As(ErrTrialHoldUninitialized, &coded) || coded.HTTPStatus() != 503 {
		t.Fatalf("ErrTrialHoldUninitialized must expose HTTPStatus()==503")
	}

	// 释放写冻结并建表后，读查询正常返回 trialHold=false。
	middleware.ReleaseProcessStartupWriteFreeze()
	if err := sqlite.MigrateExtCPAWave2(db); err != nil {
		t.Fatalf("migrate wave2 after freeze release: %v", err)
	}
	if ready, err := repo.IsSchemaReady(ctx); err != nil || !ready {
		t.Fatalf("IsSchemaReady after migrate = (%v, %v), want (true, nil)", ready, err)
	}
	if _, th, err := repo.GetActivationSettings(ctx, "srv-1"); err != nil || th {
		t.Fatalf("GetActivationSettings after migrate = (th=%v, err=%v), want (false, nil)", th, err)
	}
}

func TestClaimActivationDispatchConcurrentDedupeAndDailyBudget(t *testing.T) {
	db := openWave2TestDB(t, true)
	repo := New(db)
	ctx := context.Background()

	// 场景 1：12 个并发协程抢占同一 (server_id, dedupe_key) 周期，仅允许 1 个成功，其余全部 DuplicateCycle 且日预算仅加 1。
	const workers = 12
	var claimedCount, dupCount atomic.Int32
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			res, err := repo.ClaimActivationDispatch(ctx, codexcontract.ClaimActivationDispatchInput{
				Log: codexcontract.ActivationLog{
					LogID:         fmt.Sprintf("log-conc-%d", idx),
					ServerID:      "srv-1",
					BillingDomain: "codex",
					AccountID:     "acc-1",
					WorkspaceID:   "ws-1",
					WindowScope:   "5h",
					CycleBucket:   "5h:100",
					DedupeKey:     "codex|acc-1|ws-1|5h|5h:100",
					RunID:         fmt.Sprintf("run-conc-%d", idx),
					StepID:        "activate",
					TriggerSource: "scheduled",
					WindowState:   codexcontract.WindowStateUnactivatedReady,
					CreatedAtMS:   1_700_000_000_000 + int64(idx),
				},
				DailyBucket: "2026-12-24",
				DailyLimit:  2,
			})
			if err != nil {
				errCh <- err
				return
			}
			if res.Claimed {
				claimedCount.Add(1)
			} else if res.DuplicateCycle {
				dupCount.Add(1)
				if res.ExistingLog == nil || res.ExistingLog.DedupeKey != "codex|acc-1|ws-1|5h|5h:100" {
					errCh <- fmt.Errorf("duplicate result missing ExistingLog: %#v", res)
				}
			} else {
				errCh <- fmt.Errorf("unexpected claim result: %#v", res)
			}
		}(i)
	}
	close(startCh)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent claim error: %v", err)
	}
	if claimedCount.Load() != 1 || dupCount.Load() != workers-1 {
		t.Fatalf("claimed=%d dup=%d, want claimed=1 dup=%d", claimedCount.Load(), dupCount.Load(), workers-1)
	}

	budget, th, err := repo.GetTaskBudget(ctx, "srv-1", "activation", "acc-1", "2026-12-24")
	if err != nil || th {
		t.Fatalf("GetTaskBudget: th=%v err=%v", th, err)
	}
	if budget.UsedCount != 1 {
		t.Fatalf("daily budget used = %d, want 1", budget.UsedCount)
	}

	// 场景 2：先将第 1 个周期标记为 confirmed 后，再申请同一日不同周期（第 2 次）应成功；
	// 确认第 2 次后，第 3 次（超过 DailyLimit=2）应回滚并返回 BudgetExhausted=true。
	firstLogs, _, _ := repo.ListActivationLogs(ctx, "srv-1", "acc-1", 10)
	if len(firstLogs) != 1 {
		t.Fatalf("expected 1 claimed log after concurrent race, got %d", len(firstLogs))
	}
	firstLogs[0].Status = codexcontract.ActivationStatusConfirmed
	firstLogs[0].ConfirmedResetAtMS = 1_700_018_000_000
	if err := repo.UpdateActivationLog(ctx, firstLogs[0]); err != nil {
		t.Fatalf("confirm first cycle log: %v", err)
	}

	res2, err := repo.ClaimActivationDispatch(ctx, codexcontract.ClaimActivationDispatchInput{
		Log: codexcontract.ActivationLog{
			LogID:         "log-cycle-2",
			ServerID:      "srv-1",
			BillingDomain: "codex",
			AccountID:     "acc-1",
			WorkspaceID:   "ws-1",
			WindowScope:   "5h",
			CycleBucket:   "5h:101",
			DedupeKey:     "codex|acc-1|ws-1|5h|5h:101",
			RunID:         "run-cycle-2",
			StepID:        "activate",
			TriggerSource: "scheduled",
			WindowState:   codexcontract.WindowStateUnactivatedReady,
			CreatedAtMS:   1_700_020_000_000,
		},
		DailyBucket: "2026-12-24",
		DailyLimit:  2,
	})
	if err != nil || !res2.Claimed || res2.DailyUsed != 2 {
		t.Fatalf("second cycle claim = (%#v, %v), want Claimed=true DailyUsed=2", res2, err)
	}

	// 场景 2b：当 log-cycle-2 仍处于 dispatching（未收敛）时，即使跨过 5h 墙钟桶边界、dedupe_key 不同，
	// 并发/重复抢占也必须被原子阻断返回 DuplicateCycle=true + ExistingLog，绝不新发第 2 个 run_id！
	crossBoundaryRes, err := repo.ClaimActivationDispatch(ctx, codexcontract.ClaimActivationDispatchInput{
		Log: codexcontract.ActivationLog{
			LogID:         "log-cycle-cross-boundary",
			ServerID:      "srv-1",
			BillingDomain: "codex",
			AccountID:     "acc-1",
			WorkspaceID:   "ws-1",
			WindowScope:   "5h",
			CycleBucket:   "5h:102",
			DedupeKey:     "codex|acc-1|ws-1|5h|5h:102",
			RunID:         "run-cross-boundary",
			StepID:        "activate",
			TriggerSource: "scheduled",
			WindowState:   codexcontract.WindowStateUnactivatedReady,
			CreatedAtMS:   1_700_038_000_000,
		},
		DailyBucket: "2026-12-24",
		DailyLimit:  5,
	})
	if err != nil || crossBoundaryRes.Claimed || !crossBoundaryRes.DuplicateCycle || crossBoundaryRes.ExistingLog == nil || crossBoundaryRes.ExistingLog.RunID != "run-cycle-2" {
		t.Fatalf("cross-boundary claim during dispatching = (%#v, %v), want DuplicateCycle=true ExistingLog.RunID=run-cycle-2", crossBoundaryRes, err)
	}

	// 验证 ListUncertainActivationLogs 同时包含崩溃遗留的 dispatching 记录，以便按原 run_id 对账收敛。
	unresolved, th, err := repo.ListUncertainActivationLogs(ctx, "srv-1", 10)
	if err != nil || th || len(unresolved) != 1 || unresolved[0].RunID != "run-cycle-2" || unresolved[0].Status != codexcontract.ActivationStatusDispatching {
		t.Fatalf("ListUncertainActivationLogs = (%#v, th=%v, err=%v), want 1 dispatching row", unresolved, th, err)
	}

	// 将第 2 次标记为 confirmed 后，第 3 次（超过 DailyLimit=2）应回滚并返回 BudgetExhausted=true。
	if err := repo.UpdateActivationLog(ctx, codexcontract.ActivationLog{
		LogID:              "log-cycle-2",
		Status:             codexcontract.ActivationStatusConfirmed,
		ConfirmedResetAtMS: 1_700_038_000_000,
	}); err != nil {
		t.Fatalf("confirm second cycle log: %v", err)
	}

	res3, err := repo.ClaimActivationDispatch(ctx, codexcontract.ClaimActivationDispatchInput{
		Log: codexcontract.ActivationLog{
			LogID:         "log-cycle-3",
			ServerID:      "srv-1",
			BillingDomain: "codex",
			AccountID:     "acc-1",
			WorkspaceID:   "ws-1",
			WindowScope:   "5h",
			CycleBucket:   "5h:102",
			DedupeKey:     "codex|acc-1|ws-1|5h|5h:102",
			RunID:         "run-cycle-3",
			StepID:        "activate",
			TriggerSource: "scheduled",
			WindowState:   codexcontract.WindowStateUnactivatedReady,
			CreatedAtMS:   1_700_040_000_000,
		},
		DailyBucket: "2026-12-24",
		DailyLimit:  2,
	})
	if err != nil || res3.Claimed || !res3.BudgetExhausted || res3.DailyUsed != 2 {
		t.Fatalf("third cycle claim = (%#v, %v), want BudgetExhausted=true DailyUsed=2", res3, err)
	}

	// 验证第 3 次被预算回滚，未残留日志。
	logs, th, err := repo.ListActivationLogs(ctx, "srv-1", "acc-1", 10)
	if err != nil || th || len(logs) != 2 {
		t.Fatalf("ListActivationLogs len=%d th=%v err=%v, want 2", len(logs), th, err)
	}
}

func TestSettingsAndProbePolicyCoexistOnSameRow(t *testing.T) {
	db := openWave2TestDB(t, true)
	repo := New(db)
	ctx := context.Background()

	// 先保存激活配置，再保存探针策略，再更新激活配置，两者必须互不覆盖。
	act := codexcontract.ActivationSettings{
		ServerID:                  "srv-1",
		Enabled:                   true,
		AllowedPlanTypes:          []string{"plus", "team"},
		DefaultScheduleMode:       codexcontract.ScheduleModeTimePoints,
		DefaultScheduleConfig:     codexcontract.ScheduleConfig{Timezone: "Asia/Shanghai", TimePoints: []string{"06:30", "11:35"}},
		DefaultDailyBudget:        3,
		WeeklyUsageCeilingPercent: 90,
		QuietHours:                codexcontract.QuietHoursConfig{Enabled: true, Start: "23:00", End: "06:00", Timezone: "Asia/Shanghai"},
		Model:                     "gpt-6.3-astra",
		ReasoningEffort:           "low",
		PostResetDelaySec:         45,
		PolicyRev:                 1,
		UpdatedAtMS:               1000,
	}
	if err := repo.SaveActivationSettings(ctx, act); err != nil {
		t.Fatalf("SaveActivationSettings: %v", err)
	}

	probe := codexcontract.ProbePolicyConfig{
		ServerID:              "srv-1",
		Action:                codexcontract.ProbeActionDeprioritize,
		AutoRecheckOnPassive:  true,
		HourlyBudgetPerTarget: 2,
		DefaultModel:          "gpt-6.3-astra",
		AudioCapableModels:    []string{"gpt-6.3-astra"},
		LeaseDurationSec:      600,
		PolicyRev:             4,
		UpdatedAtMS:           2000,
	}
	if err := repo.SaveProbePolicy(ctx, probe); err != nil {
		t.Fatalf("SaveProbePolicy: %v", err)
	}

	act.Enabled = false
	act.PolicyRev = 2
	if err := repo.SaveActivationSettings(ctx, act); err != nil {
		t.Fatalf("second SaveActivationSettings: %v", err)
	}

	gotAct, th, err := repo.GetActivationSettings(ctx, "srv-1")
	if err != nil || th {
		t.Fatalf("GetActivationSettings: th=%v err=%v", th, err)
	}
	if gotAct.Enabled || gotAct.DefaultDailyBudget != 3 || len(gotAct.AllowedPlanTypes) != 2 {
		t.Fatalf("gotAct = %#v", gotAct)
	}

	gotProbe, th, err := repo.GetProbePolicy(ctx, "srv-1")
	if err != nil || th {
		t.Fatalf("GetProbePolicy: th=%v err=%v", th, err)
	}
	if gotProbe.Action != codexcontract.ProbeActionDeprioritize || !gotProbe.AutoRecheckOnPassive || gotProbe.LeaseDurationSec != 600 {
		t.Fatalf("gotProbe = %#v, probe_policy_json was unexpectedly lost", gotProbe)
	}
}

func TestRepositoryCRUDProbeRunsObservationsCoverageAndBudgets(t *testing.T) {
	db := openWave2TestDB(t, true)
	repo := New(db)
	ctx := context.Background()

	// ReserveTaskBudget 并发限流
	const conc = 8
	var okCnt atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < conc; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			claimed, _, err := repo.ReserveTaskBudget(ctx, "srv-1", "probe", "auth-1", "2026-12-24T12", 2, 1000)
			if err != nil {
				t.Errorf("ReserveTaskBudget: %v", err)
				return
			}
			if claimed {
				okCnt.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCnt.Load() != 2 {
		t.Fatalf("ReserveTaskBudget claimed=%d, want 2", okCnt.Load())
	}

	// ProbeRun + SuppressedReason round-trip
	topP := 0.98
	topPOk := false
	safeBuf := true
	run := codexcontract.ProbeRunRecord{
		RunID:                    "run-probe-1",
		ServerID:                 "srv-1",
		BootID:                   "boot-1",
		TargetKind:               "auth",
		TargetID:                 "auth-1",
		Model:                    "gpt-6.3-astra",
		Status:                   "completed",
		Verdict:                  codexcontract.ProbeVerdictConfirmedDegraded,
		TextStepStatus:           "anomalous",
		TextTopP:                 &topP,
		TextTopPOk:               &topPOk,
		AudioCapable:             true,
		AudioStepStatus:          codexcontract.AudioStatusDegraded,
		ActionTaken:              "suppressed_no_alternative",
		SuppressedReason:         "no_healthy_alternative_in_group",
		SafetyBufferingEnabled:   &safeBuf,
		SafetyBufferingFastModel: "gpt-fast",
		CFRay:                    "abc-SJC",
		CFRayPop:                 "SJC",
		StartedAtMS:              5000,
	}
	if err := repo.UpsertProbeRun(ctx, run); err != nil {
		t.Fatalf("UpsertProbeRun: %v", err)
	}
	gotRun, th, err := repo.GetProbeRun(ctx, "srv-1", "run-probe-1")
	if err != nil || th {
		t.Fatalf("GetProbeRun: th=%v err=%v", th, err)
	}
	if gotRun.SuppressedReason != "no_healthy_alternative_in_group" || gotRun.TextTopP == nil || *gotRun.TextTopP != 0.98 {
		t.Fatalf("gotRun = %#v", gotRun)
	}

	// ResponseObservation deduplication by (server_id, boot_id, attempt_id)
	obs := codexcontract.ResponseObservationRecord{
		ServerID:          "srv-1",
		BootID:            "boot-1",
		AttemptID:         "att-1",
		LogicalRequestID:  "req-1",
		TrafficKind:       "business",
		TargetKind:        "auth",
		TargetID:          "auth-1",
		AuthID:            "auth-1",
		Model:             "gpt-6.3-astra",
		RequestTopPSource: "default",
		ResponseTopP:      &topP,
		TopPComparable:    true,
		TopPAnomalous:     true,
		HTTPStatus:        200,
		ObservedAtMS:      6000,
	}
	if err := repo.RecordResponseObservation(ctx, obs); err != nil {
		t.Fatalf("RecordResponseObservation 1: %v", err)
	}
	if err := repo.RecordResponseObservation(ctx, obs); err != nil {
		t.Fatalf("RecordResponseObservation duplicate should ignore cleanly: %v", err)
	}
	obsList, th, err := repo.ListResponseObservations(ctx, "srv-1", "auth-1", 5000, 10)
	if err != nil || th || len(obsList) != 1 || !obsList[0].TopPAnomalous {
		t.Fatalf("ListResponseObservations = (len=%d, th=%v, err=%v)", len(obsList), th, err)
	}

	// CoverageWindow & TaskStep & TaskCostItem & AuditEvent
	if err := repo.UpsertCoverageWindow(ctx, codexcontract.CoverageWindowRecord{
		ServerID: "srv-1", BootID: "boot-1", WindowStartMS: 1000, WindowEndMS: 2000,
		FirstSeq: 1, LastSeq: 10, ExpectedCount: 10, ObservedCount: 10, Complete: true,
	}); err != nil {
		t.Fatalf("UpsertCoverageWindow: %v", err)
	}
	wins, th, err := repo.ListCoverageWindows(ctx, "srv-1", "boot-1", 10)
	if err != nil || th || len(wins) != 1 || !wins[0].Complete {
		t.Fatalf("ListCoverageWindows = (%#v, %v, %v)", wins, th, err)
	}

	if err := repo.UpsertTaskStep(ctx, codexcontract.TaskStepRecord{
		ServerID: "srv-1", RunID: "run-1", StepID: "step-1", TaskKind: "activation",
		TargetKind: "auth", TargetID: "auth-1", Status: "succeeded", InnerHTTPStatus: 200, StartedAtMS: 7000,
	}); err != nil {
		t.Fatalf("UpsertTaskStep: %v", err)
	}
	step, th, err := repo.GetTaskStep(ctx, "srv-1", "run-1", "step-1")
	if err != nil || th || step.Status != "succeeded" {
		t.Fatalf("GetTaskStep = (%#v, %v, %v)", step, th, err)
	}

	if err := repo.RecordTaskCostItem(ctx, codexcontract.TaskCostItemRecord{
		ItemID: "cost-1", ServerID: "srv-1", TrafficKind: "activation", RunID: "run-1",
		InputTokens: 15, OutputTokens: 6, TotalTokens: 21, HTTPStatus: 200,
	}); err != nil {
		t.Fatalf("RecordTaskCostItem: %v", err)
	}
	if err := repo.RecordTaskCostItem(ctx, codexcontract.TaskCostItemRecord{
		ItemID: "cost-1", ServerID: "srv-1", TrafficKind: "activation", RunID: "run-1",
		InputTokens: 15, OutputTokens: 6, TotalTokens: 21, HTTPStatus: 200,
	}); err != nil {
		t.Fatalf("RecordTaskCostItem duplicate should ignore cleanly: %v", err)
	}

	if err := repo.InsertAuditEvent(ctx, codexcontract.AuditEventRecord{
		EventID: "aud-1", ServerID: "srv-1", Category: "codex_activation", Action: "save_settings", ActorSession: "sess-1",
	}); err != nil {
		t.Fatalf("InsertAuditEvent: %v", err)
	}
}

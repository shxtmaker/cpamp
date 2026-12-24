package codexactivation

import (
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
)

func TestScheduleTimePointsWeekdaysAndDST(t *testing.T) {
	// 1. 仅工作日：周五 12:00 之后跳过周六、周日，直达周一 06:30。
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	fridayNoon := time.Date(2026, 12, 25, 12, 0, 0, 0, shanghai) // Friday
	fires, _, errs, _ := ValidateAndPreviewSchedule(
		codexcontract.ScheduleModeTimePoints,
		codexcontract.ScheduleConfig{
			Timezone:     "Asia/Shanghai",
			TimePoints:   []string{"11:35", "06:30", "06:30"}, // 含乱序与重复去重
			WeekdaysOnly: true,
		},
		codexcontract.QuietHoursConfig{},
		0,
		fridayNoon,
		3,
	)
	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if len(fires) != 3 {
		t.Fatalf("len(fires) = %d, want 3", len(fires))
	}
	if fires[0].Weekday() != time.Monday || fires[0].Day() != 28 || fires[0].Hour() != 6 || fires[0].Minute() != 30 {
		t.Fatalf("first fire = %s, want Monday 2026-12-28 06:30", fires[0].Format(time.RFC3339))
	}
	if fires[1].Day() != 28 || fires[1].Hour() != 11 || fires[1].Minute() != 35 {
		t.Fatalf("second fire = %s, want Monday 2026-12-28 11:35", fires[1].Format(time.RFC3339))
	}

	// 2. DST 春跳缺失时刻：America/New_York 2026-03-08 02:30 不存在（02:00 直跳 03:00），必须跳过 3 月 8 日。
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}
	beforeSpringForward := time.Date(2026, 3, 8, 1, 0, 0, 0, ny)
	springFires, _, errs, _ := ValidateAndPreviewSchedule(
		codexcontract.ScheduleModeTimePoints,
		codexcontract.ScheduleConfig{
			Timezone:   "America/New_York",
			TimePoints: []string{"02:30"},
		},
		codexcontract.QuietHoursConfig{},
		0,
		beforeSpringForward,
		2,
	)
	if len(errs) > 0 || len(springFires) != 2 {
		t.Fatalf("spring forward fires=(%v, %v)", springFires, errs)
	}
	if springFires[0].Month() != time.March || springFires[0].Day() != 9 || springFires[0].Hour() != 2 || springFires[0].Minute() != 30 {
		t.Fatalf("DST missing 2026-03-08 02:30 must be skipped; got %s", springFires[0].Format(time.RFC3339))
	}

	// 3. DST 秋回重复时刻：America/New_York 2026-11-01 01:30 出现两次（EDT 与 EST），必须仅触发 1 次！
	beforeFallBack := time.Date(2026, 11, 1, 0, 0, 0, 0, ny)
	fallFires, _, errs, _ := ValidateAndPreviewSchedule(
		codexcontract.ScheduleModeTimePoints,
		codexcontract.ScheduleConfig{
			Timezone:   "America/New_York",
			TimePoints: []string{"01:30"},
		},
		codexcontract.QuietHoursConfig{},
		0,
		beforeFallBack,
		2,
	)
	if len(errs) > 0 || len(fallFires) != 2 {
		t.Fatalf("fall back fires=(%v, %v)", fallFires, errs)
	}
	if fallFires[0].Day() != 1 || fallFires[1].Day() != 2 {
		t.Fatalf("DST duplicate 2026-11-01 01:30 must fire once then move to Nov 2; got [%s, %s]",
			fallFires[0].Format(time.RFC3339), fallFires[1].Format(time.RFC3339))
	}
	// 验证第二次 01:30 EST 到来时 IsAccountScheduleDue 不会再次触发。
	second0130EST := fallFires[0].Add(time.Hour)
	due, _ := IsAccountScheduleDue(
		codexcontract.ScheduleModeTimePoints,
		codexcontract.ScheduleConfig{Timezone: "America/New_York", TimePoints: []string{"01:30"}},
		codexcontract.QuietHoursConfig{},
		0,
		fallFires[0].UnixMilli(),
		second0130EST,
	)
	if due {
		t.Fatalf("DST fall-back second 01:30 EST (%s) must NOT double-fire after first 01:30 EDT (%s)",
			second0130EST.Format(time.RFC3339), fallFires[0].Format(time.RFC3339))
	}
}

func TestScheduleIntervalNoBurstCatchUpAfterDowntime(t *testing.T) {
	cfg := codexcontract.ScheduleConfig{
		Timezone:        "UTC",
		IntervalMinutes: 30,
		AnchorTime:      "00:00",
	}
	// 拒绝 < 15 分钟的高频间隔。
	_, _, errs, _ := ValidateAndPreviewSchedule(
		codexcontract.ScheduleModeInterval,
		codexcontract.ScheduleConfig{Timezone: "UTC", IntervalMinutes: 10},
		codexcontract.QuietHoursConfig{},
		0,
		time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		5,
	)
	if len(errs) == 0 {
		t.Fatal("expected interval < 15m to be rejected")
	}

	// 停机 6 小时（06:00 -> 12:10，漏掉 12 个槽位）：仅触发 1 次，记录 lastCheckedAt 后绝不连发补跑。
	lastChecked := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC).UnixMilli()
	now := time.Date(2026, 12, 24, 12, 10, 0, 0, time.UTC)

	due1, slot1 := IsAccountScheduleDue(codexcontract.ScheduleModeInterval, cfg, codexcontract.QuietHoursConfig{}, 0, lastChecked, now)
	if !due1 || slot1 == "" {
		t.Fatalf("expected single due trigger after downtime, got due=%v slot=%q", due1, slot1)
	}
	// 执行完成后更新 lastChecked = now：同一时刻再次检测必须返回 false（无爆发补发）。
	due2, _ := IsAccountScheduleDue(codexcontract.ScheduleModeInterval, cfg, codexcontract.QuietHoursConfig{}, 0, now.UnixMilli(), now.Add(time.Minute))
	if due2 {
		t.Fatal("interval mode must NOT burst catch-up missed slots after downtime")
	}
}

func TestScheduleCronValidationDensityAndPreview(t *testing.T) {
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)

	// 1. 合法 5 段 Cron（每 30 分钟）：返回精确 5 个后续触发点。
	fires, _, errs, _ := ValidateAndPreviewSchedule(
		codexcontract.ScheduleModeCron,
		codexcontract.ScheduleConfig{Timezone: "UTC", CronExpression: "*/30 * * * *"},
		codexcontract.QuietHoursConfig{},
		0,
		now,
		5,
	)
	if len(errs) > 0 || len(fires) != 5 {
		t.Fatalf("valid cron failed: errs=%v len=%d", errs, len(fires))
	}
	for i := 1; i < len(fires); i++ {
		if gap := fires[i].Sub(fires[i-1]); gap != 30*time.Minute {
			t.Fatalf("gap[%d] = %s, want 30m", i, gap)
		}
	}

	// 2. 拒绝高频 < 15m Cron 与语法错误。
	invalidCases := []string{
		"* * * * *",
		"*/5 * * * *",
		"*/10 * * * *",
		"0,10 12 25 12 *",
		"55,5 * * * *",
		"0 8 * *",          // 仅 4 段
		"61 8 * * *",       // 分钟越界
		"0 25 * * *",       // 小时越界
		"0/0 * * * *",      // 步长 0
		"invalid cron str", // 非法字符
	}
	for _, expr := range invalidCases {
		_, _, cErrs, _ := ValidateAndPreviewSchedule(
			codexcontract.ScheduleModeCron,
			codexcontract.ScheduleConfig{Timezone: "UTC", CronExpression: expr},
			codexcontract.QuietHoursConfig{},
			0,
			now,
			5,
		)
		if len(cErrs) == 0 {
			t.Fatalf("cron %q should be rejected, but validated cleanly", expr)
		}
	}
}

func TestScheduleResetFollowAndQuietHoursDeferral(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	quiet := codexcontract.QuietHoursConfig{
		Enabled:  true,
		Start:    "23:00",
		End:      "06:00",
		Timezone: "Asia/Shanghai",
	}

	// 1. 落入夜间静默前段（23:15 + 30s）-> 顺延至次日 06:00。
	resetLateNight := time.Date(2026, 12, 24, 23, 15, 0, 0, shanghai)
	fire1 := ComputeResetFollowFireTime(resetLateNight.UnixMilli(), 30, quiet, "Asia/Shanghai").In(shanghai)
	want1 := time.Date(2026, 12, 25, 6, 0, 0, 0, shanghai)
	if !fire1.Equal(want1) {
		t.Fatalf("late night deferral = %s, want %s", fire1.Format(time.RFC3339), want1.Format(time.RFC3339))
	}

	// 2. 落入凌晨静默后段（03:45 + 30s）-> 顺延至当日 06:00。
	resetEarlyMorning := time.Date(2026, 12, 25, 3, 45, 0, 0, shanghai)
	fire2 := ComputeResetFollowFireTime(resetEarlyMorning.UnixMilli(), 30, quiet, "Asia/Shanghai").In(shanghai)
	want2 := time.Date(2026, 12, 25, 6, 0, 0, 0, shanghai)
	if !fire2.Equal(want2) {
		t.Fatalf("early morning deferral = %s, want %s", fire2.Format(time.RFC3339), want2.Format(time.RFC3339))
	}

	// 3. 活跃时段（10:00 + 30s）-> 精确在 10:00:30 触发，不顺延。
	resetDaytime := time.Date(2026, 12, 25, 10, 0, 0, 0, shanghai)
	fire3 := ComputeResetFollowFireTime(resetDaytime.UnixMilli(), 30, quiet, "Asia/Shanghai").In(shanghai)
	want3 := time.Date(2026, 12, 25, 10, 0, 30, 0, shanghai)
	if !fire3.Equal(want3) {
		t.Fatalf("daytime reset_follow = %s, want %s", fire3.Format(time.RFC3339), want3.Format(time.RFC3339))
	}

	// 4. 验证在顺延前（05:59）不到期，到达 06:00 到期。
	cfg := codexcontract.ScheduleConfig{Timezone: "Asia/Shanghai", PostResetDelayS: 30}
	if due, _ := IsAccountScheduleDue(codexcontract.ScheduleModeResetFollow, cfg, quiet, resetLateNight.UnixMilli(), 0, want1.Add(-time.Minute)); due {
		t.Fatal("reset_follow should stay deferred inside quiet hours at 05:59")
	}
	if due, _ := IsAccountScheduleDue(codexcontract.ScheduleModeResetFollow, cfg, quiet, resetLateNight.UnixMilli(), 0, want1); !due {
		t.Fatal("reset_follow should fire at active window start 06:00")
	}
}

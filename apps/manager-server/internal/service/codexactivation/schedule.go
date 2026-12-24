// Package codexactivation 实现 Codex Plus 5h 智能窗口激活服务，支持四种定时模式、
// v2.2 §5.2 未激活 0% 窗口漂移状态机、SQLite IMMEDIATE 原子去重预占、uncertain 安全对账
// 与 quotasnapshot.Service.Write 观测回写。
package codexactivation

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
)

const (
	// MinScheduleIntervalMinutes 拒绝过密调度的最小间隔（15 分钟）。
	MinScheduleIntervalMinutes = 15
	// MaxScheduleIntervalMinutes 允许的最大固定间隔（7 天）。
	MaxScheduleIntervalMinutes = 7 * 24 * 60
	// DefaultPostResetDelaySec reset_follow 重置后的默认延迟复查秒数。
	DefaultPostResetDelaySec = 30
	// codexFiveHourDuration 表示 Codex 5 小时主窗口时长。
	codexFiveHourDuration = 5 * time.Hour
	// defaultPreviewCount 默认预览触发时刻数。
	defaultPreviewCount = 5
	// maxPreviewCount 单次预览最大触发时刻数。
	maxPreviewCount = 20
)

// ValidateAndPreviewSchedule 校验四种定时模式与静默时段配置，并计算未来 N 次触发时刻。
func ValidateAndPreviewSchedule(
	mode string,
	cfg codexcontract.ScheduleConfig,
	quiet codexcontract.QuietHoursConfig,
	confirmedResetAtMS int64,
	now time.Time,
	count int,
) (fireTimes []time.Time, loc *time.Location, errs []string, warnings []string) {
	if count <= 0 {
		count = defaultPreviewCount
	}
	if count > maxPreviewCount {
		count = maxPreviewCount
	}

	tzName := strings.TrimSpace(cfg.Timezone)
	if tzName == "" {
		tzName = "UTC"
	}
	var err error
	loc, err = time.LoadLocation(tzName)
	if err != nil {
		errs = append(errs, fmt.Sprintf("invalid timezone %q: %v", tzName, err))
		return nil, time.UTC, errs, warnings
	}

	if quiet.Enabled {
		if qErrs := validateQuietHours(quiet, tzName); len(qErrs) > 0 {
			errs = append(errs, qErrs...)
		} else {
			warnings = append(warnings, fmt.Sprintf("quiet hours enabled (%s-%s %s): reset_follow triggers inside quiet hours will defer to %s",
				quiet.Start, quiet.End, effectiveQuietTZ(quiet, tzName), quiet.End))
		}
	}

	switch strings.TrimSpace(mode) {
	case codexcontract.ScheduleModeTimePoints:
		points, pErr := parseTimePoints(cfg.TimePoints)
		if pErr != nil {
			errs = append(errs, pErr.Error())
		}
		if len(errs) > 0 {
			return nil, loc, errs, warnings
		}
		fireTimes = nextTimePointsFires(now, points, loc, cfg.WeekdaysOnly, count)
		return fireTimes, loc, nil, warnings

	case codexcontract.ScheduleModeInterval:
		if cfg.IntervalMinutes < MinScheduleIntervalMinutes {
			errs = append(errs, fmt.Sprintf("interval_minutes must be >= %d", MinScheduleIntervalMinutes))
		}
		if cfg.IntervalMinutes > MaxScheduleIntervalMinutes {
			errs = append(errs, fmt.Sprintf("interval_minutes must be <= %d", MaxScheduleIntervalMinutes))
		}
		anchor, aErr := parseIntervalAnchor(cfg.AnchorTime, now, loc)
		if aErr != nil {
			errs = append(errs, aErr.Error())
		}
		if len(errs) > 0 {
			return nil, loc, errs, warnings
		}
		fireTimes = nextIntervalFires(now, time.Duration(cfg.IntervalMinutes)*time.Minute, anchor, count)
		return fireTimes, loc, nil, warnings

	case codexcontract.ScheduleModeCron:
		spec, cErr := parseCronExpression(cfg.CronExpression)
		if cErr != nil {
			errs = append(errs, cErr.Error())
			return nil, loc, errs, warnings
		}
		if dErr := validateCronMinInterval(spec, loc, now); dErr != nil {
			errs = append(errs, dErr.Error())
			return nil, loc, errs, warnings
		}
		if len(errs) > 0 {
			return nil, loc, errs, warnings
		}
		fireTimes = spec.nextN(now, loc, count)
		if len(fireTimes) == 0 {
			errs = append(errs, "cron expression produces no upcoming fire times")
			return nil, loc, errs, warnings
		}
		return fireTimes, loc, nil, warnings

	case codexcontract.ScheduleModeResetFollow:
		delaySec := cfg.PostResetDelayS
		if delaySec < 0 {
			errs = append(errs, "post_reset_delay_sec must be >= 0")
		}
		if delaySec == 0 {
			delaySec = DefaultPostResetDelaySec
		}
		if len(errs) > 0 {
			return nil, loc, errs, warnings
		}
		fireTimes = nextResetFollowFires(now, confirmedResetAtMS, delaySec, quiet, tzName, loc, count)
		return fireTimes, loc, nil, warnings

	default:
		errs = append(errs, fmt.Sprintf("unsupported schedule_mode %q", mode))
		return nil, loc, errs, warnings
	}
}

// IsAccountScheduleDue 判断单个账号在 now 时刻是否到达调度触发点。
//   - time_points：检查 <= now 的最近有效触发点（DST 缺失跳过、DST 重复单次触发），若 > lastCheckedAt 则到期；
//   - interval：按锚点对齐最近槽位 <= now，若 > lastCheckedAt 则仅触发单次（停机漏跑绝不补发爆发）；
//   - cron：检查 <= now 的最近匹配分钟，若 > lastCheckedAt 则到期；
//   - reset_follow：若存在已确认锚点则检查 deferQuietHours(anchor + delay) <= now 且 > lastCheckedAt；
//     若尚无锚点且不在静默时段且距上次检查超过 5 分钟则允许首次只读预检发现窗口。
func IsAccountScheduleDue(
	mode string,
	cfg codexcontract.ScheduleConfig,
	quiet codexcontract.QuietHoursConfig,
	confirmedResetAtMS int64,
	lastCheckedAtMS int64,
	now time.Time,
) (due bool, slotKey string) {
	tzName := strings.TrimSpace(cfg.Timezone)
	if tzName == "" {
		tzName = "UTC"
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		loc = time.UTC
	}

	switch strings.TrimSpace(mode) {
	case codexcontract.ScheduleModeTimePoints:
		points, err := parseTimePoints(cfg.TimePoints)
		if err != nil || len(points) == 0 {
			return false, ""
		}
		latest, ok := latestTimePointAtOrBefore(now, points, loc, cfg.WeekdaysOnly)
		if !ok {
			return false, ""
		}
		if lastCheckedAtMS > 0 && latest.UnixMilli() <= lastCheckedAtMS {
			return false, ""
		}
		return true, fmt.Sprintf("tp:%d", latest.Unix())

	case codexcontract.ScheduleModeInterval:
		if cfg.IntervalMinutes < MinScheduleIntervalMinutes {
			return false, ""
		}
		anchor, err := parseIntervalAnchor(cfg.AnchorTime, now, loc)
		if err != nil {
			return false, ""
		}
		latest := latestIntervalSlotAtOrBefore(now, time.Duration(cfg.IntervalMinutes)*time.Minute, anchor)
		// 仅看最近单个槽位：若停机跳过多个周期，也只触发 1 次，杜绝补发风暴。
		if lastCheckedAtMS > 0 && latest.UnixMilli() <= lastCheckedAtMS {
			return false, ""
		}
		return true, fmt.Sprintf("int:%d", latest.Unix())

	case codexcontract.ScheduleModeCron:
		spec, err := parseCronExpression(cfg.CronExpression)
		if err != nil {
			return false, ""
		}
		if err := validateCronMinInterval(spec, loc, now); err != nil {
			return false, ""
		}
		latest, ok := spec.latestAtOrBefore(now, loc)
		if !ok {
			return false, ""
		}
		if lastCheckedAtMS > 0 && latest.UnixMilli() <= lastCheckedAtMS {
			return false, ""
		}
		return true, fmt.Sprintf("cron:%d", latest.Unix())

	case codexcontract.ScheduleModeResetFollow:
		delaySec := cfg.PostResetDelayS
		if delaySec <= 0 {
			delaySec = DefaultPostResetDelaySec
		}
		if confirmedResetAtMS <= 0 {
			// 新账号尚无已确认锚点：在活跃时段（非静默期）且距上次检查 >= 5m 时执行首次发现。
			if quiet.Enabled {
				if deferred, shifted := ApplyQuietHoursDeferral(now, quiet, tzName); shifted && deferred.After(now) {
					return false, ""
				}
			}
			if lastCheckedAtMS > 0 && now.UnixMilli()-lastCheckedAtMS < int64(5*time.Minute/time.Millisecond) {
				return false, ""
			}
			return true, fmt.Sprintf("rf-init:%d", now.Unix()/300)
		}
		target := ComputeResetFollowFireTime(confirmedResetAtMS, delaySec, quiet, tzName)
		if now.Before(target) {
			return false, ""
		}
		if lastCheckedAtMS >= target.UnixMilli() {
			return false, ""
		}
		return true, fmt.Sprintf("rf:%d", target.Unix())

	default:
		return false, ""
	}
}

// ComputeResetFollowFireTime 计算 reset_follow 模式在已确认重置时刻 + 延迟秒数后的实际触发时刻，
// 若落入免打扰静默时段（quiet_hours），自动顺延至活跃窗口起点（End）。
func ComputeResetFollowFireTime(confirmedResetAtMS int64, delaySec int, quiet codexcontract.QuietHoursConfig, fallbackTZ string) time.Time {
	if delaySec <= 0 {
		delaySec = DefaultPostResetDelaySec
	}
	base := time.UnixMilli(confirmedResetAtMS).UTC().Add(time.Duration(delaySec) * time.Second)
	deferred, _ := ApplyQuietHoursDeferral(base, quiet, fallbackTZ)
	return deferred
}

// ApplyQuietHoursDeferral 若 target 落入 quiet_hours 静默时段，顺延至下一个活跃窗口起点（End）。
func ApplyQuietHoursDeferral(target time.Time, quiet codexcontract.QuietHoursConfig, fallbackTZ string) (time.Time, bool) {
	if !quiet.Enabled {
		return target, false
	}
	startH, startM, err1 := parseHHMM(quiet.Start)
	endH, endM, err2 := parseHHMM(quiet.End)
	if err1 != nil || err2 != nil {
		return target, false
	}
	startMin := startH*60 + startM
	endMin := endH*60 + endM
	if startMin == endMin {
		return target, false
	}

	loc, err := time.LoadLocation(effectiveQuietTZ(quiet, fallbackTZ))
	if err != nil {
		loc = time.UTC
	}
	local := target.In(loc)
	curMin := local.Hour()*60 + local.Minute()

	var inQuiet bool
	var endDate time.Time
	if startMin > endMin {
		// 跨午夜静默窗口（例如 23:00 - 06:00）
		if curMin >= startMin {
			inQuiet = true
			endDate = local.AddDate(0, 0, 1)
		} else if curMin < endMin {
			inQuiet = true
			endDate = local
		}
	} else {
		// 同日静默窗口（例如 01:00 - 06:00）
		if curMin >= startMin && curMin < endMin {
			inQuiet = true
			endDate = local
		}
	}
	if !inQuiet {
		return target, false
	}

	deferred := resolveLocalWallClockOrAfterGap(endDate.Year(), endDate.Month(), endDate.Day(), endH, endM, loc)
	return deferred, true
}

func resolveLocalWallClockOrAfterGap(y int, m time.Month, d, hour, min int, loc *time.Location) time.Time {
	cand := time.Date(y, m, d, hour, min, 0, 0, loc)
	if cand.Year() == y && cand.Month() == m && cand.Day() == d && cand.Hour() == hour && cand.Minute() == min {
		return cand
	}
	// 若活跃起点恰逢 DST 春跳缺失时刻，顺延至跳过缺失区间的首个有效时刻。
	for step := 1; step <= 180; step++ {
		next := time.Date(y, m, d, hour, min+step, 0, 0, loc)
		if next.After(cand) || (next.Hour()*60+next.Minute() >= hour*60+min) {
			return next
		}
	}
	return cand
}

func validateQuietHours(quiet codexcontract.QuietHoursConfig, fallbackTZ string) []string {
	var errs []string
	startH, startM, err1 := parseHHMM(quiet.Start)
	if err1 != nil {
		errs = append(errs, fmt.Sprintf("invalid quiet_hours.start %q: expected HH:MM", quiet.Start))
	}
	endH, endM, err2 := parseHHMM(quiet.End)
	if err2 != nil {
		errs = append(errs, fmt.Sprintf("invalid quiet_hours.end %q: expected HH:MM", quiet.End))
	}
	if err1 == nil && err2 == nil && startH == endH && startM == endM {
		errs = append(errs, "quiet_hours.start and quiet_hours.end must differ when enabled")
	}
	tz := effectiveQuietTZ(quiet, fallbackTZ)
	if _, err := time.LoadLocation(tz); err != nil {
		errs = append(errs, fmt.Sprintf("invalid quiet_hours.timezone %q: %v", tz, err))
	}
	return errs
}

func effectiveQuietTZ(quiet codexcontract.QuietHoursConfig, fallbackTZ string) string {
	if tz := strings.TrimSpace(quiet.Timezone); tz != "" {
		return tz
	}
	if tz := strings.TrimSpace(fallbackTZ); tz != "" {
		return tz
	}
	return "UTC"
}

// --- 1. time_points ---

type hhmm struct {
	hour int
	min  int
}

func parseHHMM(raw string) (int, int, error) {
	trimmed := strings.TrimSpace(raw)
	parts := strings.Split(trimmed, ":")
	if len(parts) != 2 || len(parts[0]) < 1 || len(parts[0]) > 2 || len(parts[1]) != 2 {
		return 0, 0, fmt.Errorf("invalid HH:MM %q", raw)
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("invalid HH:MM %q", raw)
	}
	return h, m, nil
}

func parseTimePoints(raw []string) ([]hhmm, error) {
	if len(raw) == 0 {
		return nil, errors.New("time_points must contain at least one HH:MM entry")
	}
	seen := make(map[int]struct{}, len(raw))
	out := make([]hhmm, 0, len(raw))
	for _, s := range raw {
		h, m, err := parseHHMM(s)
		if err != nil {
			return nil, fmt.Errorf("time_points contains %w", err)
		}
		key := h*60 + m
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, hhmm{hour: h, min: m})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].hour != out[j].hour {
			return out[i].hour < out[j].hour
		}
		return out[i].min < out[j].min
	})
	return out, nil
}

// resolveExactLocalWallTime 返回指定公历日期与本地墙钟时间对应的唯一时间点：
//   - 若因 DST 春跳（如 02:30）导致该本地时刻不存在，返回 (zero, false) 跳过；
//   - 若因 DST 秋回（如 01:30）出现重复本地时刻，按公历日+时分仅生成唯一 1 个触发时刻（首次出现）。
func resolveExactLocalWallTime(y int, m time.Month, d, hour, min int, loc *time.Location) (time.Time, bool) {
	cand := time.Date(y, m, d, hour, min, 0, 0, loc)
	if cand.Year() != y || cand.Month() != m || cand.Day() != d || cand.Hour() != hour || cand.Minute() != min {
		return time.Time{}, false
	}
	// Go time.Date 对 DST 秋回重叠时刻可能返回后一次偏移；向前探查 1 小时确认是否存在更早的同名墙钟时刻，
	// 从而确定性地始终落在首次出现时刻且每日仅触发 1 次。
	earlier := cand.Add(-time.Hour)
	if earlier.Year() == y && earlier.Month() == m && earlier.Day() == d && earlier.Hour() == hour && earlier.Minute() == min {
		return earlier, true
	}
	return cand, true
}

func nextTimePointsFires(after time.Time, points []hhmm, loc *time.Location, weekdaysOnly bool, count int) []time.Time {
	out := make([]time.Time, 0, count)
	start := after.In(loc)
	// 从前一天开始扫描以防跨时区或 DST 偏移边界漏掉当天触发点。
	baseDay := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -1)
	for dayOffset := 0; dayOffset < 366*2 && len(out) < count; dayOffset++ {
		day := baseDay.AddDate(0, 0, dayOffset)
		if weekdaysOnly && (day.Weekday() == time.Saturday || day.Weekday() == time.Sunday) {
			continue
		}
		for _, pt := range points {
			cand, valid := resolveExactLocalWallTime(day.Year(), day.Month(), day.Day(), pt.hour, pt.min, loc)
			if !valid {
				continue
			}
			if !cand.After(after) {
				continue
			}
			out = append(out, cand)
			if len(out) >= count {
				break
			}
		}
	}
	return out
}

func latestTimePointAtOrBefore(now time.Time, points []hhmm, loc *time.Location, weekdaysOnly bool) (time.Time, bool) {
	cur := now.In(loc)
	baseDay := time.Date(cur.Year(), cur.Month(), cur.Day(), 0, 0, 0, 0, loc)
	for dayOffset := 0; dayOffset <= 14; dayOffset++ {
		day := baseDay.AddDate(0, 0, -dayOffset)
		if weekdaysOnly && (day.Weekday() == time.Saturday || day.Weekday() == time.Sunday) {
			continue
		}
		for i := len(points) - 1; i >= 0; i-- {
			pt := points[i]
			cand, valid := resolveExactLocalWallTime(day.Year(), day.Month(), day.Day(), pt.hour, pt.min, loc)
			if !valid {
				continue
			}
			if !cand.After(now) {
				return cand, true
			}
		}
	}
	return time.Time{}, false
}

// --- 2. interval ---

func parseIntervalAnchor(raw string, now time.Time, loc *time.Location) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		localNow := now.In(loc)
		return time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc), nil
	}
	if h, m, err := parseHHMM(trimmed); err == nil {
		localNow := now.In(loc)
		return time.Date(localNow.Year(), localNow.Month(), localNow.Day(), h, m, 0, 0, loc), nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.In(loc), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid anchor_time %q: expected HH:MM or RFC3339", raw)
}

func latestIntervalSlotAtOrBefore(now time.Time, step time.Duration, anchor time.Time) time.Time {
	diff := now.Sub(anchor)
	if diff >= 0 {
		k := diff / step
		return anchor.Add(k * step)
	}
	// now < anchor：向下取整到 <= now 的最近槽位。
	k := (-diff + step - 1) / step
	return anchor.Add(-k * step)
}

func nextIntervalFires(after time.Time, step time.Duration, anchor time.Time, count int) []time.Time {
	latest := latestIntervalSlotAtOrBefore(after, step, anchor)
	first := latest.Add(step)
	out := make([]time.Time, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, first.Add(time.Duration(i)*step))
	}
	return out
}

// --- 3. standard 5-field cron ---

type cronSpec struct {
	minutes    [60]bool
	hours      [24]bool
	dom        [32]bool // 1..31
	months     [13]bool // 1..12
	dow        [7]bool  // 0=Sun..6=Sat
	domWild    bool
	dowWild    bool
	hourList   []int
	minuteList []int
}

func parseCronExpression(expr string) (*cronSpec, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron_expression must have exactly 5 fields (min hour dom month dow), got %d", len(fields))
	}
	spec := &cronSpec{
		domWild: fields[2] == "*",
		dowWild: fields[4] == "*",
	}
	if err := parseCronField(fields[0], 0, 59, false, func(v int) { spec.minutes[v] = true }); err != nil {
		return nil, fmt.Errorf("cron minute field: %w", err)
	}
	if err := parseCronField(fields[1], 0, 23, false, func(v int) { spec.hours[v] = true }); err != nil {
		return nil, fmt.Errorf("cron hour field: %w", err)
	}
	if err := parseCronField(fields[2], 1, 31, false, func(v int) { spec.dom[v] = true }); err != nil {
		return nil, fmt.Errorf("cron day-of-month field: %w", err)
	}
	if err := parseCronField(fields[3], 1, 12, false, func(v int) { spec.months[v] = true }); err != nil {
		return nil, fmt.Errorf("cron month field: %w", err)
	}
	if err := parseCronField(fields[4], 0, 7, true, func(v int) { spec.dow[v%7] = true }); err != nil {
		return nil, fmt.Errorf("cron day-of-week field: %w", err)
	}

	for h := 0; h < 24; h++ {
		if spec.hours[h] {
			spec.hourList = append(spec.hourList, h)
		}
	}
	for m := 0; m < 60; m++ {
		if spec.minutes[m] {
			spec.minuteList = append(spec.minuteList, m)
		}
	}
	if len(spec.hourList) == 0 || len(spec.minuteList) == 0 {
		return nil, errors.New("cron expression matches no times")
	}
	return spec, nil
}

func parseCronField(field string, minVal, maxVal int, isDOW bool, mark func(int)) error {
	parts := strings.Split(field, ",")
	matchedAny := false
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("empty token in %q", field)
		}
		step := 1
		rangePart := part
		if strings.Contains(part, "/") {
			seg := strings.Split(part, "/")
			if len(seg) != 2 {
				return fmt.Errorf("invalid step syntax %q", part)
			}
			rangePart = seg[0]
			parsedStep, err := strconv.Atoi(seg[1])
			if err != nil || parsedStep <= 0 {
				return fmt.Errorf("invalid step value in %q", part)
			}
			step = parsedStep
		}

		var start, end int
		switch {
		case rangePart == "*":
			start = minVal
			end = maxVal
			if isDOW && end == 7 {
				end = 6
			}
		case strings.Contains(rangePart, "-"):
			bounds := strings.Split(rangePart, "-")
			if len(bounds) != 2 {
				return fmt.Errorf("invalid range %q", part)
			}
			s, err1 := strconv.Atoi(bounds[0])
			e, err2 := strconv.Atoi(bounds[1])
			if err1 != nil || err2 != nil || s < minVal || e > maxVal || s > e {
				return fmt.Errorf("range out of bounds [%d,%d]: %q", minVal, maxVal, part)
			}
			start, end = s, e
		default:
			val, err := strconv.Atoi(rangePart)
			if err != nil || val < minVal || val > maxVal {
				return fmt.Errorf("value out of bounds [%d,%d]: %q", minVal, maxVal, part)
			}
			start = val
			if strings.Contains(part, "/") {
				end = maxVal
				if isDOW && end == 7 {
					end = 6
				}
			} else {
				end = val
			}
		}

		for v := start; v <= end; v += step {
			mark(v)
			matchedAny = true
		}
	}
	if !matchedAny {
		return fmt.Errorf("field %q matches no values", field)
	}
	return nil
}

func (s *cronSpec) matchesDay(day time.Time) bool {
	if !s.months[int(day.Month())] {
		return false
	}
	domMatch := s.dom[day.Day()]
	dowMatch := s.dow[int(day.Weekday())]
	switch {
	case s.domWild && s.dowWild:
		return true
	case s.domWild:
		return dowMatch
	case s.dowWild:
		return domMatch
	default:
		// 标准 Vixie Cron 语义：同时指定 DOM 与 DOW 时取并集。
		return domMatch || dowMatch
	}
}

func (s *cronSpec) nextN(after time.Time, loc *time.Location, count int) []time.Time {
	out := make([]time.Time, 0, count)
	start := after.In(loc)
	// 从前一天开始按公历日遍历，规避 DST 与跨时区偏移遗漏，同时天然保证 DST 秋回只触发一次、春跳跳过。
	baseDay := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -1)
	maxDays := 366 * 5
	for d := 0; d < maxDays && len(out) < count; d++ {
		day := baseDay.AddDate(0, 0, d)
		if !s.matchesDay(day) {
			continue
		}
		for _, h := range s.hourList {
			for _, m := range s.minuteList {
				cand, valid := resolveExactLocalWallTime(day.Year(), day.Month(), day.Day(), h, m, loc)
				if !valid || !cand.After(after) {
					continue
				}
				out = append(out, cand)
				if len(out) >= count {
					return out
				}
			}
		}
	}
	return out
}

func (s *cronSpec) latestAtOrBefore(now time.Time, loc *time.Location) (time.Time, bool) {
	cur := now.In(loc)
	baseDay := time.Date(cur.Year(), cur.Month(), cur.Day(), 0, 0, 0, 0, loc)
	for d := 0; d <= 366; d++ {
		day := baseDay.AddDate(0, 0, -d)
		if !s.matchesDay(day) {
			continue
		}
		for hi := len(s.hourList) - 1; hi >= 0; hi-- {
			h := s.hourList[hi]
			for mi := len(s.minuteList) - 1; mi >= 0; mi-- {
				m := s.minuteList[mi]
				cand, valid := resolveExactLocalWallTime(day.Year(), day.Month(), day.Day(), h, m, loc)
				if !valid || cand.After(now) {
					continue
				}
				return cand, true
			}
		}
	}
	return time.Time{}, false
}

func validateCronMinInterval(spec *cronSpec, loc *time.Location, now time.Time) error {
	// 取未来连续 32 次触发样本，若任意相邻两次触发间隔 < 15 分钟则拒绝。
	sample := spec.nextN(now, loc, 32)
	minGap := time.Duration(MinScheduleIntervalMinutes) * time.Minute
	for i := 1; i < len(sample); i++ {
		gap := sample[i].Sub(sample[i-1])
		if gap < minGap {
			return fmt.Errorf("cron_expression fires too frequently (%s < minimum %dm interval)", gap, MinScheduleIntervalMinutes)
		}
	}
	return nil
}

// --- 4. reset_follow ---

func nextResetFollowFires(
	now time.Time,
	confirmedResetAtMS int64,
	delaySec int,
	quiet codexcontract.QuietHoursConfig,
	fallbackTZ string,
	loc *time.Location,
	count int,
) []time.Time {
	out := make([]time.Time, 0, count)
	var anchorMS int64
	if confirmedResetAtMS > 0 {
		anchorMS = confirmedResetAtMS
	} else {
		anchorMS = now.UTC().UnixMilli()
	}
	for i := 0; i < count; i++ {
		fire := ComputeResetFollowFireTime(anchorMS, delaySec, quiet, fallbackTZ).In(loc)
		if i == 0 && !fire.After(now) {
			// 若锚点已过，首次触发即当前立即检查（仍受静默时段约束）。
			deferred, _ := ApplyQuietHoursDeferral(now, quiet, fallbackTZ)
			fire = deferred.In(loc)
		}
		out = append(out, fire)
		// 预测下一个 5h 周期的重置时刻。
		anchorMS = fire.UTC().Add(codexFiveHourDuration).UnixMilli()
	}
	return out
}

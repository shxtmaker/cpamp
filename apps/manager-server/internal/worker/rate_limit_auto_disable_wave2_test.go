package worker

import (
	"context"
	"net/http"
	"testing"
	"time"

	collectorpkg "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/collector"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

func TestHandleUsageEventsIgnoresActivationAndProbe429ZeroAutoDisable(t *testing.T) {
	w := NewRateLimitAutoDisableWorker(nil)
	cfg := collectorpkg.RuntimeConfig{
		CPAUpstreamURL: "http://127.0.0.1:8317",
		ManagementKey:  "mgmt-key",
	}

	make429Event := func(hash, rawJSON string) usage.Event {
		return usage.Event{
			EventHash:        hash,
			Failed:           true,
			FailStatusCode:   http.StatusTooManyRequests,
			FailBody:         `{"error":{"type":"usage_limit_reached","resets_in_seconds":120}}`,
			AuthFileSnapshot: "codex-plus.json",
			AuthIndex:        "auth-codex-1",
			AccountSnapshot:  "plus@example.com",
			Provider:         "codex",
			RawJSON:          rawJSON,
		}
	}

	activeEvents := []usage.Event{
		make429Event("evt-act-lower", `{"traffic_kind":"activation","model":"gpt-6.3-astra"}`),
		make429Event("evt-act-upper", `{"traffic_kind":"ACTIVATION","model":"gpt-6.3-astra"}`),
		make429Event("evt-probe-lower", `{"traffic_kind":"probe","model":"gpt-6.3-astra"}`),
		make429Event("evt-probe-mixed", `{"traffic_kind":"Probe","model":"gpt-6.3-astra"}`),
		make429Event("evt-probe-nested", `{"detail":{"traffic_kind":"probe"}}`),
	}

	// 1. 直接验证 quotaAutoDisableCandidateFromEvent 与 HandleUsageEvents 均 100% 过滤主动流量。
	now := time.Unix(1_700_000_000, 0)
	for _, ev := range activeEvents {
		if _, ok := quotaAutoDisableCandidateFromEvent(ev, cfg.CPAUpstreamURL, cfg.ManagementKey, now); ok {
			t.Fatalf("active task event %q unexpectedly produced auto-disable candidate", ev.EventHash)
		}
	}

	w.HandleUsageEvents(context.Background(), cfg, activeEvents)
	if got := len(w.jobs); got != 0 {
		t.Fatalf("HandleUsageEvents queued %d disable jobs for activation/probe 429 events, want 0", got)
	}

	// 2. 对照组：普通 business 429 usage_limit_reached 事件仍正常入队。
	businessEvent := make429Event("evt-biz-429", `{"traffic_kind":"business","model":"gpt-6.3-astra"}`)
	w.HandleUsageEvents(context.Background(), cfg, []usage.Event{businessEvent})
	if got := len(w.jobs); got != 1 {
		t.Fatalf("HandleUsageEvents queued %d disable jobs for business 429 event, want 1", got)
	}
}

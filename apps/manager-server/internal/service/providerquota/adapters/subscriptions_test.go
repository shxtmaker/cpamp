package adapters

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
)

type stubSubQuotaAuthority struct {
	handler func(req cpaext.ManagementRequest) (cpaext.ManagementResponse, error)
}

func (s *stubSubQuotaAuthority) Snapshot(context.Context) (cpaext.AuthoritySnapshot, error) {
	return cpaext.AuthoritySnapshot{Supported: true, Writable: true}, nil
}
func (s *stubSubQuotaAuthority) Capabilities(context.Context) (cpaext.CapabilitiesDTO, bool, error) {
	return cpaext.CapabilitiesDTO{Capabilities: []string{cpaext.CapQuotaReadV1}}, true, nil
}
func (s *stubSubQuotaAuthority) Do(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
	return s.handler(req)
}
func (s *stubSubQuotaAuthority) WriteAllowed(context.Context) (bool, string) {
	return true, ""
}

func strPtr(v string) *string { return &v }
func i64Ptr(v int64) *int64   { return &v }

func TestRegisterAll_MountsAll8SubscriptionChannels(t *testing.T) {
	auth := &stubSubQuotaAuthority{
		handler: func(cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			return cpaext.ManagementResponse{StatusCode: http.StatusOK, Body: []byte(`{"status":"completed","complete":true}`)}, nil
		},
	}
	RegisterAll(auth)
	defer func() {
		for _, id := range cpaext.SubscriptionChannelIDs {
			providerquota.UnregisterSubscriptionProvider(id)
		}
	}()

	for _, id := range cpaext.SubscriptionChannelIDs {
		if !providerquota.IsKnownSource(id) {
			t.Fatalf("expected subscription source %q to be known", id)
		}
		if _, ok := providerquota.LookupSubscriptionProvider(id); !ok {
			t.Fatalf("expected subscription provider %q to be registered", id)
		}
	}
}

func TestSubscriptionAdapter_PrimaryZeroWithActiveAddonRemainsAvailable(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	futureExp := now.Add(15 * 24 * time.Hour).UnixMilli()
	pastExp := now.Add(-1 * time.Hour).UnixMilli()

	var calls atomic.Int32
	auth := &stubSubQuotaAuthority{
		handler: func(req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			n := calls.Add(1)
			if req.Method == http.MethodPost && n == 1 {
				// Return 202 async job to exercise bounded polling.
				body, _ := json.Marshal(cpaext.QuotaReadResponseDTO{
					JobID:  "job-qoder-1",
					Status: "pending",
					Source: cpaext.ChannelQoderCN,
				})
				return cpaext.ManagementResponse{StatusCode: http.StatusAccepted, Body: body}, nil
			}
			body, _ := json.Marshal(cpaext.QuotaReadResponseDTO{
				JobID:           "job-qoder-1",
				Status:          "completed",
				Source:          cpaext.ChannelQoderCN,
				InnerHTTPStatus: http.StatusOK,
				Complete:        true,
				Metrics: []cpaext.QuotaMetricDTO{
					{
						Key:       "monthly_credits",
						Kind:      providerquota.KindCredits,
						Pool:      providerquota.PoolPrimary,
						Total:     strPtr("2000"),
						Used:      strPtr("2000"),
						Remaining: strPtr("0"),
						Status:    providerquota.MetricStatusExhausted,
					},
					{
						Key:         "addon_pack_1",
						Kind:        providerquota.KindCredits,
						Pool:        providerquota.PoolAddon,
						Total:       strPtr("1000"),
						Remaining:   strPtr("450"),
						ExpiresAtMS: i64Ptr(futureExp),
						Status:      providerquota.MetricStatusNormal,
					},
				},
			})
			return cpaext.ManagementResponse{StatusCode: http.StatusOK, Body: body}, nil
		},
	}

	adapter := newCPASubscriptionAdapter(cpaext.ChannelQoderCN, "cn", auth)
	adapter.nowFunc = func() time.Time { return now }
	adapter.pollWait = 0

	res, err := adapter.FetchSubscriptionQuota(context.Background(), providerquota.SubscriptionQuotaRequest{
		ServerID:   "srv-1",
		TargetKind: "auth",
		TargetID:   "qoder-cn-user.json",
		ChannelID:  cpaext.ChannelQoderCN,
	})
	if err != nil {
		t.Fatalf("FetchSubscriptionQuota failed: %v", err)
	}
	if !res.Complete || len(res.Metrics) != 2 {
		t.Fatalf("unexpected fetch result: %+v", res)
	}

	// Primary=0 + unexpired Addon=450 => MUST evaluate as VerdictAvailable.
	verdicts := providerquota.EvaluateTruthTable(cpaext.ChannelQoderCN, "auth", "qoder-cn-user.json", res.Metrics, false, nil, now.UnixMilli())
	if len(verdicts) == 0 || verdicts[0].Verdict != providerquota.VerdictAvailable {
		t.Fatalf("expected VerdictAvailable when active add-on pack > 0, got %+v", verdicts)
	}

	// If add-on pack is expired, primary=0 => MUST evaluate as VerdictExhausted.
	res.Metrics[1].ExpiresAtMS = i64Ptr(pastExp)
	verdictsExpired := providerquota.EvaluateTruthTable(cpaext.ChannelQoderCN, "auth", "qoder-cn-user.json", res.Metrics, false, nil, now.UnixMilli())
	if len(verdictsExpired) == 0 || verdictsExpired[0].Verdict != providerquota.VerdictExhausted {
		t.Fatalf("expected VerdictExhausted when add-on pack expired, got %+v", verdictsExpired)
	}
}

func TestSubscriptionAdapter_InnerUpstream401DoesNotTripManagementGate(t *testing.T) {
	auth := &stubSubQuotaAuthority{
		handler: func(cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			body, _ := json.Marshal(cpaext.QuotaReadResponseDTO{
				JobID:           "job-err-401",
				Status:          "error",
				Source:          cpaext.ChannelTraeCN,
				InnerHTTPStatus: http.StatusUnauthorized,
				ErrorCode:       "upstream_unauthorized",
				ErrorMessage:    "upstream subscription token expired",
			})
			return cpaext.ManagementResponse{StatusCode: http.StatusOK, Body: body}, nil
		},
	}

	adapter := newCPASubscriptionAdapter(cpaext.ChannelTraeCN, "cn", auth)
	res, err := adapter.FetchSubscriptionQuota(context.Background(), providerquota.SubscriptionQuotaRequest{
		TargetKind: "auth",
		TargetID:   "trae-cn-1.json",
	})
	if err == nil {
		t.Fatal("expected error for upstream_unauthorized")
	}
	if res.InnerHTTPStatus != http.StatusUnauthorized || res.ErrorCode != "upstream_unauthorized" {
		t.Fatalf("expected inner 401 classification, got status=%d code=%q", res.InnerHTTPStatus, res.ErrorCode)
	}
}

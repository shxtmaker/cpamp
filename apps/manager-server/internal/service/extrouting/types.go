// Package extrouting implements the CPAMP Manager proxy service for CPA v8
// provider-group routing targets, group-policy CRUD, A->B->A generation
// anchoring, Trial Hold safe read/write gating, static policy validation,
// impact preview, and short-lived preview_id confirmation.
package extrouting

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

const (
	// StatusOK indicates a normal live extension response.
	StatusOK = "ok"
	// StatusTrialHoldUninitialized indicates HTTP 200 read-only empty state
	// during the 60s Trial Hold write-freeze window before ext_cpa_* tables exist.
	StatusTrialHoldUninitialized = cpaext.TrialHoldUninitializedStatus
	// StatusUnsupported indicates the connected CPA instance does not advertise
	// or implement v8 group routing extensions (never falls back to /v0).
	StatusUnsupported = "unsupported"

	headerCPAServerID = "X-CPA-SERVER-ID"
	headerCPABootID   = "X-CPA-Boot-ID"

	cpaPathRoutingTargets     = "/v8/management/routing/targets"
	cpaPathRoutingGroupPolicy = "/v8/management/routing/group-policy"

	defaultPreviewTTL = 5 * time.Minute
	maxPreviewTTL     = 15 * time.Minute
	defaultMaxPreview = 512

	maxReachableGroups = 32
	maxGroupAttempts   = 16
	maxWildcardsPerPat = 4
	maxPatternLength   = 128
	maxGroupIDLength   = 64
)

// Sentinel errors mapped by the HTTP controller to stable status codes.
var (
	ErrTrialHold              = errors.New("writes are paused during trial hold verification")
	ErrUnsupported            = errors.New("gateway does not support v8 group routing extension")
	ErrReadOnly               = errors.New("gateway extension writes are currently read-only")
	ErrIdentityNotPersisted   = errors.New("gateway server_id is not persisted; group policy writes are disabled")
	ErrGenerationMismatch     = errors.New("gateway instance or connection generation mismatch")
	ErrPreconditionRequired   = errors.New("strong If-Match precondition is required")
	ErrPreconditionFailed     = errors.New("group policy ETag or applied_rev precondition failed")
	ErrValidationFailed       = errors.New("group policy validation failed")
	ErrPreviewRequired        = errors.New("high-risk routing transition requires a confirmed preview_id")
	ErrPreviewInvalid         = errors.New("routing preview_id is invalid or unknown")
	ErrPreviewExpired         = errors.New("routing preview_id has expired")
	ErrPreviewSessionMismatch = errors.New("routing preview_id does not match caller session")
	ErrPreviewDigestMismatch  = errors.New("routing policy changed since preview_id was issued")
	ErrClientSessionRequired  = errors.New("X-CPAMP-Client-Session header is required for high-risk confirmation")
	ErrInvalidRequest         = errors.New("invalid routing extension request")
	ErrGatewayAuthFailed      = errors.New("gateway rejected management credentials")
	ErrUpstreamUnavailable    = errors.New("gateway routing extension endpoint unavailable")
	ErrConflict               = errors.New("gateway routing policy conflict")
)

// ServiceError carries a machine-readable code, HTTP status, user message, and
// optional validation error list or preview requirement flag.
type ServiceError struct {
	Cause           error
	HTTPStatus      int
	Code            string
	Message         string
	Errors          []string
	PreviewRequired bool
}

func (e *ServiceError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return e.Code
}

func (e *ServiceError) Unwrap() error {
	return e.Cause
}

// Options configures optional dependencies of Service.
type Options struct {
	// DB is the optional Manager SQLite database used for IsExtCPASchemaReady
	// checks, control-epoch drift verification, and best-effort audit events.
	DB *sql.DB
	// SchemaReady optionally overrides sqlite.IsExtCPASchemaReady for tests.
	SchemaReady func(ctx context.Context) (bool, error)
	// TrialHoldActive optionally overrides middleware trial-hold/write-freeze checks.
	TrialHoldActive func() bool
	// Clock optionally overrides time.Now for deterministic TTL tests.
	Clock func() time.Time
	// PreviewTTL sets how long an issued preview_id stays valid (default 5m, max 15m).
	PreviewTTL time.Duration
	// MaxPreviews caps the in-memory preview store size (default 512).
	MaxPreviews int
}

// RoutingTargetsResponse matches apps/web/src/types/extensions.ts RoutingTargetsResponse.
type RoutingTargetsResponse struct {
	Status     string                    `json:"status,omitempty"`
	ServerID   string                    `json:"server_id"`
	BootID     string                    `json:"boot_id,omitempty"`
	AppliedRev uint64                    `json:"applied_rev"`
	Targets    []cpaext.RoutingTargetDTO `json:"targets"`
}

// GroupPolicyResponse matches apps/web/src/types/extensions.ts GroupPolicyResponse.
type GroupPolicyResponse struct {
	Status         string                    `json:"status,omitempty"`
	ServerID       string                    `json:"server_id"`
	BootID         string                    `json:"boot_id,omitempty"`
	AppliedRev     uint64                    `json:"applied_rev"`
	ETag           string                    `json:"etag"`
	ProviderGroups []cpaext.ProviderGroupDTO `json:"provider-groups"`
	GroupRouting   cpaext.GroupRoutingDTO    `json:"group-routing"`
}

// GroupPolicySaveRequest matches apps/web/src/types/extensions.ts GroupPolicySaveRequest
// with optional generation assertion fields for callers that pin server/boot/epoch.
type GroupPolicySaveRequest struct {
	ETag                    string                            `json:"etag"`
	ExpectedAppliedRev      *uint64                           `json:"expected_applied_rev,omitempty"`
	PreviewID               string                            `json:"preview_id,omitempty"`
	ProviderGroups          []cpaext.ProviderGroupDTO         `json:"provider-groups"`
	GroupRouting            cpaext.GroupRoutingDTO            `json:"group-routing"`
	ProviderBindings        []cpaext.ProviderBindingUpsertDTO `json:"provider_bindings,omitempty"`
	ExpectedServerID        string                            `json:"expected_server_id,omitempty"`
	ExpectedBootID          string                            `json:"expected_boot_id,omitempty"`
	ExpectedConnectionEpoch *uint64                           `json:"expected_connection_epoch,omitempty"`
}

// RoutingPreviewRequest matches apps/web/src/types/extensions.ts RoutingPreviewRequest.
type RoutingPreviewRequest struct {
	ProviderGroups   []cpaext.ProviderGroupDTO         `json:"provider-groups"`
	GroupRouting     cpaext.GroupRoutingDTO            `json:"group-routing"`
	ProviderBindings []cpaext.ProviderBindingUpsertDTO `json:"provider_bindings,omitempty"`
	SampleModel      string                            `json:"sample_model,omitempty"`
	SampleClientID   string                            `json:"sample_client_id,omitempty"`
}

// RoutingPreviewResponse matches apps/web/src/types/extensions.ts RoutingPreviewResponse.
type RoutingPreviewResponse struct {
	Status          string   `json:"status,omitempty"`
	PreviewID       string   `json:"preview_id"`
	Valid           bool     `json:"valid"`
	PreviewRequired bool     `json:"preview_required"`
	Warnings        []string `json:"warnings"`
	Errors          []string `json:"errors"`
	AffectedClients []string `json:"affected_clients,omitempty"`
	ResolvedChain   []string `json:"resolved_chain,omitempty"`
}

func newServiceError(cause error, status int, code, message string, details ...string) *ServiceError {
	return &ServiceError{
		Cause:      cause,
		HTTPStatus: status,
		Code:       code,
		Message:    message,
		Errors:     details,
	}
}

func newPreviewServiceError(cause error, status int, code, message string, previewRequired bool) *ServiceError {
	return &ServiceError{
		Cause:           cause,
		HTTPStatus:      status,
		Code:            code,
		Message:         message,
		PreviewRequired: previewRequired,
	}
}

// HTTPStatusOf extracts the mapped HTTP status code from err, defaulting to 500.
func HTTPStatusOf(err error) int {
	var se *ServiceError
	if errors.As(err, &se) && se.HTTPStatus > 0 {
		return se.HTTPStatus
	}
	return http.StatusInternalServerError
}

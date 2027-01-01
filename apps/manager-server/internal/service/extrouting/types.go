// Package extrouting implements the CPAMP Manager proxy service for CPA v8
// provider-group routing targets, group-policy CRUD, A->B->A generation
// anchoring, Trial Hold safe read/write gating, static policy validation,
// impact preview, and short-lived preview_id confirmation.
package extrouting

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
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
	ErrTrialHold                  = errors.New("writes are paused during trial hold verification")
	ErrUnsupported                = errors.New("gateway does not support v8 group routing extension")
	ErrReadOnly                   = errors.New("gateway extension writes are currently read-only")
	ErrIdentityNotPersisted       = errors.New("gateway server_id is not persisted; group policy writes are disabled")
	ErrGenerationMismatch         = errors.New("gateway instance or connection generation mismatch")
	ErrPreconditionRequired       = errors.New("strong If-Match precondition is required")
	ErrClientPreconditionRequired = errors.New("required client preconditions are missing; refresh and upgrade client")
	ErrPreconditionFailed         = errors.New("group policy ETag or applied_rev precondition failed")
	ErrUnsafeIntegerPrecondition  = errors.New("numeric precondition exceeds JS Number.MAX_SAFE_INTEGER; transmit as a decimal string")
	ErrInvalidPrecondition        = errors.New("invalid precondition value")
	ErrBindingRevMismatch         = errors.New("provider binding_rev mismatch or target not found")
	ErrAmbiguousTarget            = errors.New("ambiguous provider or key target")
	ErrValidationFailed           = errors.New("group policy validation failed")
	ErrPreviewRequired            = errors.New("high-risk routing transition requires a confirmed preview_id")
	ErrPreviewInvalid             = errors.New("routing preview_id is invalid or unknown")
	ErrPreviewExpired             = errors.New("routing preview_id has expired")
	ErrPreviewSessionMismatch     = errors.New("routing preview_id does not match caller session")
	ErrPreviewDigestMismatch      = errors.New("routing policy or bindings changed since preview_id was issued")
	ErrClientSessionRequired      = errors.New("X-CPAMP-Client-Session header is required for high-risk confirmation")
	ErrInvalidRequest             = errors.New("invalid routing extension request")
	ErrGatewayAuthFailed          = errors.New("gateway rejected management credentials")
	ErrUpstreamUnavailable        = errors.New("gateway routing extension endpoint unavailable")
	ErrConflict                   = errors.New("gateway routing policy conflict")
)

// SafeUint64 decodes either a JS-safe non-negative JSON integer (0..2^53-1) or
// a lossless canonical base-10 JSON string ("0".."18446744073709551615").
// Raw JSON integers exceeding Number.MAX_SAFE_INTEGER are rejected with
// ErrUnsafeIntegerPrecondition so JavaScript precision loss is never accepted.
type SafeUint64 uint64

// SafeUint64Ptr returns a pointer to SafeUint64(v).
func SafeUint64Ptr(v uint64) *SafeUint64 {
	sv := SafeUint64(v)
	return &sv
}

// Uint64 returns the underlying uint64 value (0 if nil).
func (s *SafeUint64) Uint64() uint64 {
	if s == nil {
		return 0
	}
	return uint64(*s)
}

// MarshalJSON encodes JS-safe values as JSON numbers and larger uint64 values as
// lossless decimal strings.
func (s SafeUint64) MarshalJSON() ([]byte, error) {
	v := uint64(s)
	if v > cpaext.MaxJSSafeInteger {
		return []byte(strconv.Quote(strconv.FormatUint(v, 10))), nil
	}
	return []byte(strconv.FormatUint(v, 10)), nil
}

// UnmarshalJSON parses a JS-safe JSON integer or canonical base-10 string.
func (s *SafeUint64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: empty integer precondition", ErrInvalidPrecondition)
	}
	if trimmed[0] == '"' {
		var raw string
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return fmt.Errorf("%w: malformed string precondition", ErrInvalidPrecondition)
		}
		if !isCanonicalUnsignedDecimal(raw) {
			return fmt.Errorf("%w: decimal string precondition must contain canonical base-10 digits only", ErrInvalidPrecondition)
		}
		v, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return fmt.Errorf("%w: decimal string precondition out of uint64 range", ErrInvalidPrecondition)
		}
		*s = SafeUint64(v)
		return nil
	}
	raw := string(trimmed)
	if !isCanonicalUnsignedDecimal(raw) {
		return fmt.Errorf("%w: numeric precondition must be a non-negative integer", ErrInvalidPrecondition)
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return fmt.Errorf("%w: %s exceeds %d", ErrUnsafeIntegerPrecondition, raw, cpaext.MaxJSSafeInteger)
		}
		return fmt.Errorf("%w: invalid integer precondition", ErrInvalidPrecondition)
	}
	if v > cpaext.MaxJSSafeInteger {
		return fmt.Errorf("%w: %d exceeds %d", ErrUnsafeIntegerPrecondition, v, cpaext.MaxJSSafeInteger)
	}
	*s = SafeUint64(v)
	return nil
}

func isCanonicalUnsignedDecimal(raw string) bool {
	if len(raw) == 0 {
		return false
	}
	if len(raw) > 1 && raw[0] == '0' {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	return true
}

// ServiceError carries a machine-readable code, HTTP status, user message, and
// optional structured metadata for Web precondition/conflict handling.
type ServiceError struct {
	Cause                error
	HTTPStatus           int
	Code                 string
	Message              string
	Errors               []string
	PreviewRequired      bool
	RefreshRequired      bool
	MissingPreconditions []string
	Reason               string
	CurrentAppliedRev    *uint64
	CurrentBindingRev    string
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
	Status             string                    `json:"status,omitempty"`
	ServerID           string                    `json:"server_id"`
	BootID             string                    `json:"boot_id,omitempty"`
	ConnectionEpoch    *uint64                   `json:"connection_epoch,omitempty"`
	ConnectionEpochStr string                    `json:"connection_epoch_str,omitempty"`
	AppliedRev         uint64                    `json:"applied_rev"`
	AppliedRevStr      string                    `json:"applied_rev_str,omitempty"`
	Targets            []cpaext.RoutingTargetDTO `json:"targets"`
}

// GroupPolicyResponse matches apps/web/src/types/extensions.ts GroupPolicyResponse.
type GroupPolicyResponse struct {
	Status             string                    `json:"status,omitempty"`
	ServerID           string                    `json:"server_id"`
	BootID             string                    `json:"boot_id,omitempty"`
	ConnectionEpoch    *uint64                   `json:"connection_epoch,omitempty"`
	ConnectionEpochStr string                    `json:"connection_epoch_str,omitempty"`
	AppliedRev         uint64                    `json:"applied_rev"`
	AppliedRevStr      string                    `json:"applied_rev_str,omitempty"`
	ETag               string                    `json:"etag"`
	ProviderGroups     []cpaext.ProviderGroupDTO `json:"provider-groups"`
	GroupRouting       cpaext.GroupRoutingDTO    `json:"group-routing"`
}

// GroupPolicySaveRequest matches apps/web/src/types/extensions.ts GroupPolicySaveRequest
// with strict generation, applied_rev, ETag, and binding preconditions.
type GroupPolicySaveRequest struct {
	ETag                    string                            `json:"etag"`
	ExpectedAppliedRev      *SafeUint64                       `json:"expected_applied_rev,omitempty"`
	PreviewID               string                            `json:"preview_id,omitempty"`
	ProviderGroups          []cpaext.ProviderGroupDTO         `json:"provider-groups"`
	GroupRouting            cpaext.GroupRoutingDTO            `json:"group-routing"`
	ProviderBindings        []cpaext.ProviderBindingUpsertDTO `json:"provider_bindings,omitempty"`
	ExpectedServerID        string                            `json:"expected_server_id,omitempty"`
	ExpectedBootID          string                            `json:"expected_boot_id,omitempty"`
	ExpectedConnectionEpoch *SafeUint64                       `json:"expected_connection_epoch,omitempty"`
}

// RoutingPreviewRequest matches apps/web/src/types/extensions.ts RoutingPreviewRequest.
type RoutingPreviewRequest struct {
	ETag                    string                            `json:"etag,omitempty"`
	ExpectedAppliedRev      *SafeUint64                       `json:"expected_applied_rev,omitempty"`
	ExpectedServerID        string                            `json:"expected_server_id,omitempty"`
	ExpectedBootID          string                            `json:"expected_boot_id,omitempty"`
	ExpectedConnectionEpoch *SafeUint64                       `json:"expected_connection_epoch,omitempty"`
	ProviderGroups          []cpaext.ProviderGroupDTO         `json:"provider-groups"`
	GroupRouting            cpaext.GroupRoutingDTO            `json:"group-routing"`
	ProviderBindings        []cpaext.ProviderBindingUpsertDTO `json:"provider_bindings,omitempty"`
	SampleModel             string                            `json:"sample_model,omitempty"`
	SampleClientID          string                            `json:"sample_client_id,omitempty"`
}

// PreviewMemberRef identifies one normalized group member and its live binding_rev.
type PreviewMemberRef struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	BindingRev string `json:"binding_rev,omitempty"`
}

// PreviewGroupMemberDiff summarizes normalized added/removed members for one group.
type PreviewGroupMemberDiff struct {
	GroupID string             `json:"group_id"`
	Added   []PreviewMemberRef `json:"added,omitempty"`
	Removed []PreviewMemberRef `json:"removed,omitempty"`
}

// PreviewResolvedBinding summarizes one uniquely resolved provider_bindings entry.
type PreviewResolvedBinding struct {
	Kind       string `json:"kind"`
	StaticID   string `json:"static_id"`
	TargetID   string `json:"target_id"`
	BindingRev string `json:"binding_rev"`
	AuthIndex  string `json:"auth_index,omitempty"`
	Name       string `json:"name,omitempty"`
}

// RoutingPreviewResponse matches apps/web/src/types/extensions.ts RoutingPreviewResponse.
type RoutingPreviewResponse struct {
	Status             string                   `json:"status,omitempty"`
	PreviewID          string                   `json:"preview_id"`
	Valid              bool                     `json:"valid"`
	PreviewRequired    bool                     `json:"preview_required"`
	Warnings           []string                 `json:"warnings"`
	Errors             []string                 `json:"errors"`
	AffectedClients    []string                 `json:"affected_clients,omitempty"`
	ResolvedChain      []string                 `json:"resolved_chain,omitempty"`
	ServerID           string                   `json:"server_id,omitempty"`
	BootID             string                   `json:"boot_id,omitempty"`
	ConnectionEpoch    *uint64                  `json:"connection_epoch,omitempty"`
	ConnectionEpochStr string                   `json:"connection_epoch_str,omitempty"`
	AppliedRev         *uint64                  `json:"applied_rev,omitempty"`
	AppliedRevStr      string                   `json:"applied_rev_str,omitempty"`
	ETag               string                   `json:"etag,omitempty"`
	MemberDiff         []PreviewGroupMemberDiff `json:"member_diff,omitempty"`
	ResolvedBindings   []PreviewResolvedBinding `json:"resolved_bindings,omitempty"`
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

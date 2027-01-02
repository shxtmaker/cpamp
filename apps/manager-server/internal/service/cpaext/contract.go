// Package cpaext defines the dual-posture GatewayExtensionAuthority contract
// (compatible with both ModeManaged and ModeExternal ExternalSavedCredentialGate)
// and frozen Wave 1 wire DTOs shared between Manager extension services.
package cpaext

import (
	"context"
	"net/http"
	"strconv"
)

// GatewayMode identifies the active Manager-to-CPA topology posture.
type GatewayMode string

const (
	ModeUnknown  GatewayMode = "unknown"
	ModeManaged  GatewayMode = "managed"
	ModeExternal GatewayMode = "external"
)

const (
	// HeaderClientSession isolates per-browser-tab OAuth and long-running task ownership.
	HeaderClientSession = "X-CPAMP-Client-Session"

	// HeaderConnectionEpoch propagates Manager's monotonic connection epoch to CPA OAuth sessions.
	HeaderConnectionEpoch = "X-CPAMP-Connection-Epoch"

	// HeaderWriterEpoch, HeaderSlotRevision, HeaderBootID, HeaderGuard, and
	// HeaderExpectedSlotRevision carry strict lease concurrency headers.
	HeaderWriterEpoch          = "X-CPA-Writer-Epoch"
	HeaderSlotRevision         = "X-CPA-Slot-Revision"
	HeaderExpectedSlotRevision = "X-CPA-Expected-Slot-Revision"
	HeaderBootID               = "X-CPA-Boot-ID"
	HeaderGuard                = "X-CPA-Guard"
	HeaderGuardStrict          = "1"

	// TrialHoldUninitializedStatus is returned with HTTP 200 when ext_cpa_* tables
	// are not yet created during the 60s post-upgrade Trial Hold window.
	TrialHoldUninitializedStatus = "trial_hold_uninitialized"

	// MaxJSSafeInteger is IEEE-754 double precision Number.MAX_SAFE_INTEGER (2^53 - 1).
	MaxJSSafeInteger uint64 = (1 << 53) - 1

	// Capability keys mirrored from CLIProxyAPI /v8/management/extensions/capabilities.
	CapGroupRoutingV1               = "group_routing_v1"
	CapGroupBindingGuardV1          = "group_binding_guard_v1"
	CapRuntimeLeaseV1               = "runtime_lease_v1"
	CapLeaseGuardV1                 = "lease_guard_v1"
	CapQuotaReadV1                  = "quota_read_v1"
	CapDiagnosticRunV1              = "diagnostic_run_v1"
	CapDiagnosticBindingV1          = "diagnostic_binding_v1"
	CapKeyHeadersV1                 = "key_headers_v1"
	CapOAuthExtensionsV1            = "oauth_extensions_v1"
	CapExcludedModelsOverrideV1     = "excluded_models_override_v1"
	CapSubscriptionSessionHeadersV1 = "subscription_session_headers_v1"
)

// FormatJSSafeUint64 returns a lossless base-10 string for v and a JSON-safe
// numeric pointer only when v <= MaxJSSafeInteger (preserving 0 explicitly).
func FormatJSSafeUint64(v uint64) (*uint64, string) {
	str := strconv.FormatUint(v, 10)
	if v > MaxJSSafeInteger {
		return nil, str
	}
	return Uint64Ptr(v), str
}

// AuthoritySnapshot captures one consistent point-in-time gateway authority state.
type AuthoritySnapshot struct {
	Mode              GatewayMode     `json:"mode"`
	WriteMode         WriteMode       `json:"write_mode,omitempty"`
	InstallationID    string          `json:"installation_id"`
	ConnectionID      string          `json:"connection_id"`
	ConnectionEpoch   uint64          `json:"connection_epoch"`
	BaseURL           string          `json:"base_url,omitempty"`
	ServerID          string          `json:"server_id,omitempty"`
	IdentityPersisted bool            `json:"identity_persisted"`
	BootID            string          `json:"boot_id,omitempty"`
	Supported         bool            `json:"supported"`
	Writable          bool            `json:"writable"`
	ReadOnlyReason    string          `json:"read_only_reason,omitempty"`
	ReadOnlyReasons   []string        `json:"read_only_reasons,omitempty"`
	AllowedActions    []string        `json:"allowed_actions,omitempty"`
	LastConfirmedAtMS int64           `json:"last_confirmed_at_ms,omitempty"`
	Capabilities      CapabilitiesDTO `json:"capabilities"`
}

// HasAllowedAction reports whether action is permitted in this authority snapshot.
func (s AuthoritySnapshot) HasAllowedAction(action ExtAction) bool {
	want := string(action)
	for _, item := range s.AllowedActions {
		if item == want {
			return true
		}
	}
	return false
}

// ManagementRequest describes a CPA /v8/management/* HTTP call issued through
// GatewayExtensionAuthority.
type ManagementRequest struct {
	Method  string
	Path    string
	Headers http.Header
	Body    []byte
}

// ManagementResponse captures the outer CPA management response.
// Outer management 401/403 triggers ExternalSavedCredentialGate refusal handling;
// third-party upstream 401/403 returned inside JSON response bodies must never
// trip the management credential gate.
type ManagementResponse struct {
	StatusCode         int
	Headers            http.Header
	Body               []byte
	ServerID           string
	ConnectionEpoch    uint64
	HasConnectionEpoch bool
}

// GatewayExtensionAuthority abstracts dual-posture access to CPA /v8/management/*
// endpoints for both ModeManaged (Supervisor-managed CPA) and ModeExternal
// (serialized inside cpa.ExternalSavedCredentialGate).
type GatewayExtensionAuthority interface {
	// Snapshot returns the current authority posture, epoch, and capabilities.
	Snapshot(ctx context.Context) (AuthoritySnapshot, error)

	// Capabilities queries GET /v8/management/extensions/capabilities.
	// When CPA returns 404 (unextended official v8), returns (zero, false, nil).
	Capabilities(ctx context.Context) (CapabilitiesDTO, bool, error)

	// Do executes a CPA /v8/management/* call under the appropriate posture gate.
	Do(ctx context.Context, req ManagementRequest) (ManagementResponse, error)

	// WriteAllowed reports whether extension writes and automated tasks are permitted.
	WriteAllowed(ctx context.Context) (bool, string)
}

// OAuthChannelCapabilityDTO mirrors CPA 8-dimensional OAuth channel capability flags.
type OAuthChannelCapabilityDTO struct {
	Login                  string   `json:"login"`
	Import                 string   `json:"import"`
	Refresh                string   `json:"refresh"`
	Models                 string   `json:"models"`
	Inference              string   `json:"inference"`
	Streaming              string   `json:"streaming"`
	Quota                  string   `json:"quota"`
	Groupable              string   `json:"groupable"`
	Region                 string   `json:"region,omitempty"`
	DisplayName            string   `json:"display_name,omitempty"`
	Flows                  []string `json:"flows,omitempty"`
	ImportModes            []string `json:"import_modes,omitempty"`
	RequiresEnterpriseHost bool     `json:"requires_enterprise_host,omitempty"`
	Notes                  string   `json:"notes,omitempty"`
	EvidenceSource         string   `json:"evidence_source,omitempty"`
}

// CapabilitiesDTO mirrors CPA GET /v8/management/extensions/capabilities.
type CapabilitiesDTO struct {
	ServerID          string                               `json:"server_id"`
	IdentityPersisted bool                                 `json:"identity_persisted"`
	BootID            string                               `json:"boot_id"`
	ContractVersion   string                               `json:"contract_version"`
	AppliedRev        uint64                               `json:"applied_rev"`
	Capabilities      []string                             `json:"capabilities"`
	OAuthChannels     map[string]OAuthChannelCapabilityDTO `json:"oauth_channels,omitempty"`
}

// HasCapability checks whether cap is listed in Capabilities.
func (c CapabilitiesDTO) HasCapability(cap string) bool {
	for _, item := range c.Capabilities {
		if item == cap {
			return true
		}
	}
	return false
}

// TargetModelCapabilityDTO mirrors CPA target model capability declarations.
type TargetModelCapabilityDTO struct {
	Name             string   `json:"name"`
	Alias            string   `json:"alias,omitempty"`
	InputModalities  []string `json:"input_modalities,omitempty"`
	OutputModalities []string `json:"output_modalities,omitempty"`
}

// RoutingTargetDTO mirrors CPA GET /v8/management/routing/targets items.
type RoutingTargetDTO struct {
	TargetID       string                     `json:"target_id"`
	TargetKind     string                     `json:"target_kind"`
	Provider       string                     `json:"provider"`
	DisplayName    string                     `json:"display_name"`
	StaticID       string                     `json:"static_id,omitempty"`
	AuthIndex      string                     `json:"auth_index,omitempty"`
	ParentTargetID string                     `json:"parent_target_id,omitempty"`
	Region         string                     `json:"region,omitempty"`
	BindingRev     string                     `json:"binding_rev"`
	Disabled       bool                       `json:"disabled"`
	Available      bool                       `json:"available"`
	Models         []TargetModelCapabilityDTO `json:"models,omitempty"`
}

// RoutingTargetsDTO mirrors CPA GET /v8/management/routing/targets.
type RoutingTargetsDTO struct {
	ServerID   string             `json:"server_id"`
	BootID     string             `json:"boot_id"`
	AppliedRev uint64             `json:"applied_rev"`
	Targets    []RoutingTargetDTO `json:"targets"`
}

// GroupMemberDTO mirrors CPA GroupMemberConfig.
type GroupMemberDTO struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Weight  int    `json:"weight,omitempty"`
	Enabled *bool  `json:"enabled,omitempty"`
}

// ProviderGroupDTO mirrors CPA ProviderGroupConfig.
type ProviderGroupDTO struct {
	ID             string           `json:"id"`
	Name           string           `json:"name,omitempty"`
	Enabled        bool             `json:"enabled"`
	Strategy       string           `json:"strategy,omitempty"`
	FallbackGroups []string         `json:"fallback-groups,omitempty"`
	Members        []GroupMemberDTO `json:"members,omitempty"`
}

// GroupModelRuleDTO mirrors CPA GroupModelRule.
type GroupModelRuleDTO struct {
	Match string `json:"match"`
	Group string `json:"group"`
}

// ClientKeyBindingDTO mirrors CPA ClientKeyBinding.
type ClientKeyBindingDTO struct {
	ClientID      string   `json:"client-id"`
	Group         string   `json:"group"`
	AllowedGroups []string `json:"allowed-groups,omitempty"`
}

// GroupRoutingDTO mirrors CPA GroupRoutingConfig.
type GroupRoutingDTO struct {
	Enabled              bool                  `json:"enabled"`
	MaxAttempts          int                   `json:"max-attempts,omitempty"`
	ReserveBackupAttempt *bool                 `json:"reserve-backup-attempt,omitempty"`
	AllowGroupPrefix     *bool                 `json:"allow-group-prefix,omitempty"`
	DefaultGroup         string                `json:"default-group,omitempty"`
	UnboundPolicy        string                `json:"unbound-policy,omitempty"`
	ModelRules           []GroupModelRuleDTO   `json:"model-rules,omitempty"`
	ClientKeyBindings    []ClientKeyBindingDTO `json:"client-key-bindings,omitempty"`
}

// ProviderBindingUpsertDTO mirrors CPA ProviderBindingUpsert.
type ProviderBindingUpsertDTO struct {
	Kind               string `json:"kind"`
	StaticID           string `json:"static_id"`
	ExpectedBindingRev string `json:"expected_binding_rev,omitempty"`
	Name               string `json:"name,omitempty"`
	AuthIndex          string `json:"auth_index,omitempty"`
}

// GroupPolicyDTO mirrors CPA GET/PUT /v8/management/routing/group-policy.
type GroupPolicyDTO struct {
	ServerID       string             `json:"server_id"`
	BootID         string             `json:"boot_id"`
	AppliedRev     uint64             `json:"applied_rev"`
	ETag           string             `json:"etag"`
	ProviderGroups []ProviderGroupDTO `json:"provider-groups"`
	GroupRouting   GroupRoutingDTO    `json:"group-routing"`
}

// GroupPolicyPutRequestDTO mirrors CPA PUT /v8/management/routing/group-policy request.
type GroupPolicyPutRequestDTO struct {
	ExpectedAppliedRev *uint64                    `json:"expected_applied_rev,omitempty"`
	ProviderGroups     []ProviderGroupDTO         `json:"provider-groups"`
	GroupRouting       GroupRoutingDTO            `json:"group-routing"`
	ProviderBindings   []ProviderBindingUpsertDTO `json:"provider_bindings,omitempty"`
}

// RuntimeOverrideSlotDTO mirrors CPA RuntimeOverrideSlot, preserving tri-state
// binding verification fields (status, binding_matched, current_binding_rev).
type RuntimeOverrideSlotDTO struct {
	SlotID               string `json:"slot_id"`
	OperationID          string `json:"operation_id,omitempty"`
	ServerID             string `json:"server_id"`
	BootID               string `json:"boot_id"`
	TargetKind           string `json:"target_kind"`
	TargetID             string `json:"target_id"`
	BindingRev           string `json:"binding_rev"`
	ModelScope           string `json:"model_scope"`
	Source               string `json:"source"`
	Reason               string `json:"reason"`
	ConstraintID         string `json:"constraint_id"`
	Action               string `json:"action"`
	WriterEpoch          uint64 `json:"writer_epoch"`
	Revision             uint64 `json:"revision"`
	RevokedFromRevision  uint64 `json:"revoked_from_revision,omitempty"`
	TTLSeconds           int    `json:"ttl_seconds"`
	RemainingSeconds     int    `json:"remaining_seconds"`
	PolicyDeadlineUnixMS int64  `json:"policy_deadline_ms,omitempty"`
	Active               bool   `json:"active"`
	Suppressed           bool   `json:"suppressed,omitempty"`
	SuppressedReason     string `json:"suppressed_reason,omitempty"`
	Status               string `json:"status,omitempty"`
	BindingMatched       *bool  `json:"binding_matched,omitempty"`
	CurrentBindingRev    string `json:"current_binding_rev,omitempty"`
	UpdatedAtUnixMS      int64  `json:"updated_at_ms"`
	ExpiresAtUnixMS      int64  `json:"expires_at_ms,omitempty"`
}

// EffectiveStatus resolves the canonical tri-state slot status without inferring
// live traffic redirection from local Active flags alone:
// - binding_matched == false -> "binding_mismatch"
// - explicit terminal/status -> returned when non-empty (except stale "active" when binding is unverified/mismatched)
// - suppressed == true -> "suppressed"
// - binding_matched == nil -> "unverified"
// - binding_matched == true && active && !suppressed -> "active"
func (s RuntimeOverrideSlotDTO) EffectiveStatus() string {
	if s.BindingMatched != nil && !*s.BindingMatched {
		return "binding_mismatch"
	}
	switch s.Status {
	case "binding_mismatch", "suppressed", "expired", "revoked", "unverified":
		return s.Status
	}
	if s.Suppressed {
		return "suppressed"
	}
	if s.BindingMatched == nil {
		return "unverified"
	}
	if s.Active {
		return "active"
	}
	return "unverified"
}

// QuotaMetricDTO mirrors CPA QuotaMetric.
type QuotaMetricDTO struct {
	Key               string   `json:"key"`
	Label             string   `json:"label,omitempty"`
	Kind              string   `json:"kind"`
	Pool              string   `json:"pool,omitempty"`
	Currency          string   `json:"currency,omitempty"`
	Unit              string   `json:"unit,omitempty"`
	Period            string   `json:"period,omitempty"`
	Total             *string  `json:"total,omitempty"`
	Used              *string  `json:"used,omitempty"`
	Remaining         *string  `json:"remaining,omitempty"`
	UsedPercent       *float64 `json:"used_percent,omitempty"`
	Unlimited         bool     `json:"unlimited,omitempty"`
	ResetAtMS         *int64   `json:"reset_at_ms,omitempty"`
	ResetAfterSeconds *int64   `json:"reset_after_seconds,omitempty"`
	ExpiresAtMS       *int64   `json:"expires_at_ms,omitempty"`
	ModelScope        string   `json:"model_scope,omitempty"`
	Status            string   `json:"status"`
	Note              string   `json:"note,omitempty"`
}

// QuotaReadRequestDTO mirrors CPA POST /v8/management/extensions/quota-read request.
type QuotaReadRequestDTO struct {
	Source        string            `json:"source"`
	TargetKind    string            `json:"target_kind"`
	TargetID      string            `json:"target_id"`
	BindingRev    string            `json:"binding_rev,omitempty"`
	AccountID     string            `json:"account_id,omitempty"`
	WorkspaceID   string            `json:"workspace_id,omitempty"`
	CustomBaseURL string            `json:"custom_base_url,omitempty"`
	AllowedHosts  []string          `json:"allowed_hosts,omitempty"`
	ExtraParams   map[string]string `json:"extra_params,omitempty"`
}

// QuotaReadResponseDTO mirrors CPA /v8/management/extensions/quota-read response.
type QuotaReadResponseDTO struct {
	JobID             string           `json:"job_id"`
	Status            string           `json:"status"`
	ServerID          string           `json:"server_id"`
	BootID            string           `json:"boot_id"`
	Source            string           `json:"source"`
	TargetKind        string           `json:"target_kind"`
	TargetID          string           `json:"target_id"`
	BindingRev        string           `json:"binding_rev,omitempty"`
	InnerHTTPStatus   int              `json:"inner_http_status,omitempty"`
	ErrorCode         string           `json:"error_code,omitempty"`
	ErrorMessage      string           `json:"error_message,omitempty"`
	ObservedAtUnixMS  int64            `json:"observed_at_ms"`
	RetryAfterSeconds int              `json:"retry_after_seconds,omitempty"`
	Complete          bool             `json:"complete"`
	Metrics           []QuotaMetricDTO `json:"metrics,omitempty"`
	Metadata          map[string]any   `json:"metadata,omitempty"`
}

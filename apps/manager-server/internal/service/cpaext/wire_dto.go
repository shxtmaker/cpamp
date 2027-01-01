package cpaext

// 本文件定义与 CLIProxyAPI /v8/management/extensions/* 及 /v8/management/routing/runtime-overrides
// 严格对齐的辅助通信 DTO（不改动已冻结的 contract.go 契约）。

const (
	// BootIDHeader 为可选的运行时租约防重启碰撞请求头（R05：CPA 重启后不匹配当前 boot_id 返回 409）。
	// 注意：避免与主干 contract.go 新增的 HeaderBootID 常量名冲突。
	BootIDHeader = "X-CPA-Boot-ID"
)

// WriterClaimRequestDTO 对应 CPA POST /v8/management/extensions/writer/claim 请求。
type WriterClaimRequestDTO struct {
	OperationID         string `json:"operation_id,omitempty"`
	WriterID            string `json:"writer_id"`
	TTLSeconds          int    `json:"ttl_seconds,omitempty"`
	ExpectedWriterEpoch uint64 `json:"expected_writer_epoch,omitempty"`
}

// WriterClaimResponseDTO 对应 CPA POST /v8/management/extensions/writer/claim 响应。
type WriterClaimResponseDTO struct {
	OperationID  string `json:"operation_id,omitempty"`
	ServerID     string `json:"server_id"`
	BootID       string `json:"boot_id"`
	WriterID     string `json:"writer_id"`
	WriterEpoch  uint64 `json:"writer_epoch"`
	TTLSeconds   int    `json:"ttl_seconds"`
	ExpiresAtMS  int64  `json:"expires_at_ms"`
	RemainingSec int    `json:"remaining_seconds"`
}

// WriterFenceRequestDTO 对应 CPA POST /v8/management/extensions/writer/fence 请求。
type WriterFenceRequestDTO struct {
	OperationID    string `json:"operation_id,omitempty"`
	WriterID       string `json:"writer_id,omitempty"`
	MinWriterEpoch uint64 `json:"min_writer_epoch,omitempty"`
	Source         string `json:"source,omitempty"`
	TargetKind     string `json:"target_kind,omitempty"`
	TargetID       string `json:"target_id,omitempty"`
	RevokeAll      bool   `json:"revoke_all,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// WriterFenceResponseDTO 对应 CPA POST /v8/management/extensions/writer/fence 响应。
type WriterFenceResponseDTO struct {
	OperationID    string `json:"operation_id,omitempty"`
	ServerID       string `json:"server_id"`
	BootID         string `json:"boot_id"`
	FencedEpoch    uint64 `json:"fenced_epoch"`
	RevokedSlots   int    `json:"revoked_slots"`
	FencedAtUnixMS int64  `json:"fenced_at_ms"`
}

// RuntimeOverridePutRequestDTO 对应 CPA PUT /v8/management/routing/runtime-overrides/:slot_id 请求。
type RuntimeOverridePutRequestDTO struct {
	OperationID          string `json:"operation_id,omitempty"`
	TargetKind           string `json:"target_kind"`
	TargetID             string `json:"target_id"`
	BindingRev           string `json:"binding_rev"`
	ModelScope           string `json:"model_scope,omitempty"`
	Source               string `json:"source"`
	Reason               string `json:"reason"`
	ConstraintID         string `json:"constraint_id,omitempty"`
	Action               string `json:"action"`
	WriterEpoch          uint64 `json:"writer_epoch"`
	Revision             uint64 `json:"revision"`
	TTLSeconds           int    `json:"ttl_seconds"`
	PolicyDeadlineUnixMS int64  `json:"policy_deadline_ms,omitempty"`
	RequireAlternative   bool   `json:"require_alternative,omitempty"`
}

// RuntimeOverrideListResponseDTO 对应 CPA GET /v8/management/routing/runtime-overrides 响应。
type RuntimeOverrideListResponseDTO struct {
	ServerID    string                   `json:"server_id"`
	BootID      string                   `json:"boot_id"`
	WriterEpoch uint64                   `json:"writer_epoch"`
	FencedEpoch uint64                   `json:"fenced_epoch"`
	Slots       []RuntimeOverrideSlotDTO `json:"slots"`
}

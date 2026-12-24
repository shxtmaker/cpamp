package cpaext

const (
	// Wave 3 国内外 8 个区域编码订阅内置渠道 ID（与 CLIProxyAPI extcontract 严格一致）。
	ChannelQoderCN         = "qoder-cn"
	ChannelQoderGlobal     = "qoder-global"
	ChannelQwenCode        = "qwencode"
	ChannelGLMCoding       = "glm-coding"
	ChannelWorkBuddyCN     = "workbuddy-cn"
	ChannelWorkBuddyGlobal = "workbuddy-global"
	ChannelCodeBuddyCN     = "codebuddy-cn"
	ChannelTraeCN          = "trae-cn"

	// 八维能力矩阵核验状态枚举。
	CapStateVerified    = "verified"
	CapStateUnverified  = "unverified"
	CapStateUnsupported = "unsupported"
)

// SubscriptionChannelIDs 按展示顺序冻结 8 个区域编码订阅渠道 ID。
var SubscriptionChannelIDs = []string{
	ChannelQoderCN,
	ChannelQoderGlobal,
	ChannelQwenCode,
	ChannelGLMCoding,
	ChannelWorkBuddyCN,
	ChannelWorkBuddyGlobal,
	ChannelCodeBuddyCN,
	ChannelTraeCN,
}

// OAuthExtensionSessionCreateRequestDTO 对应 POST /api/v2/extensions/oauth/sessions 请求体。
type OAuthExtensionSessionCreateRequestDTO struct {
	Provider     string         `json:"provider"`
	Flow         string         `json:"flow,omitempty"`
	ProxyURL     string         `json:"proxy_url,omitempty"`
	CustomHost   string         `json:"custom_host,omitempty"`
	AllowedHosts []string       `json:"allowed_hosts,omitempty"`
	ClientID     string         `json:"client_id,omitempty"`
	ClientSecret string         `json:"client_secret,omitempty"`
	TargetAuthID string         `json:"target_auth_id,omitempty"`
	Label        string         `json:"label,omitempty"`
	Prefix       string         `json:"prefix,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

// OAuthExtensionSessionDTO 对应受控 OAuth 会话脱敏状态快照（不含 token、client_secret 或原始回调 URL）。
type OAuthExtensionSessionDTO struct {
	SessionID               string `json:"session_id"`
	Provider                string `json:"provider"`
	Region                  string `json:"region,omitempty"`
	Flow                    string `json:"flow"`
	Status                  string `json:"status"`
	AuthURL                 string `json:"auth_url,omitempty"`
	RedirectURI             string `json:"redirect_uri,omitempty"`
	State                   string `json:"state,omitempty"`
	UserCode                string `json:"user_code,omitempty"`
	VerificationURI         string `json:"verification_uri,omitempty"`
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
	PollIntervalSec         int    `json:"poll_interval_sec,omitempty"`
	ExpiresAtUnixMS         int64  `json:"expires_at_ms"`
	CreatedAtUnixMS         int64  `json:"created_at_ms"`
	UpdatedAtUnixMS         int64  `json:"updated_at_ms"`
	AuthID                  string `json:"auth_id,omitempty"`
	FileName                string `json:"file_name,omitempty"`
	AccountLabel            string `json:"account_label,omitempty"`
	ErrorCode               string `json:"error_code,omitempty"`
	ErrorMessage            string `json:"error_message,omitempty"`
	ConnectionEpoch         uint64 `json:"connection_epoch,omitempty"`
	ServerID                string `json:"server_id,omitempty"`
	BootID                  string `json:"boot_id,omitempty"`
}

// OAuthExtensionCallbackRequestDTO 对应 POST /api/v2/extensions/oauth/sessions/:id/callback 请求体。
type OAuthExtensionCallbackRequestDTO struct {
	CallbackURL string `json:"callback_url"`
	Code        string `json:"code,omitempty"`
	State       string `json:"state,omitempty"`
}

// OAuthExtensionImportRequestDTO 对应 POST /api/v2/extensions/oauth/import 请求体。
type OAuthExtensionImportRequestDTO struct {
	Provider     string         `json:"provider"`
	Mode         string         `json:"mode"`
	Token        string         `json:"token,omitempty"`
	RawJSON      string         `json:"raw_json,omitempty"`
	ClientID     string         `json:"client_id,omitempty"`
	ClientSecret string         `json:"client_secret,omitempty"`
	CustomHost   string         `json:"custom_host,omitempty"`
	AllowedHosts []string       `json:"allowed_hosts,omitempty"`
	ProxyURL     string         `json:"proxy_url,omitempty"`
	Label        string         `json:"label,omitempty"`
	Prefix       string         `json:"prefix,omitempty"`
	TargetAuthID string         `json:"target_auth_id,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

// OAuthExtensionImportResponseDTO 对应离线导入成功后的脱敏结果。
type OAuthExtensionImportResponseDTO struct {
	Status               string         `json:"status"`
	Provider             string         `json:"provider"`
	Region               string         `json:"region,omitempty"`
	AuthID               string         `json:"auth_id"`
	FileName             string         `json:"file_name,omitempty"`
	AccountLabel         string         `json:"account_label,omitempty"`
	AuthKind             string         `json:"auth_kind,omitempty"`
	NonRefreshable       bool           `json:"non_refreshable"`
	ShadowReconciliation map[string]any `json:"shadow_reconciliation,omitempty"`
	ServerID             string         `json:"server_id,omitempty"`
	BootID               string         `json:"boot_id,omitempty"`
}

// OAuthExtensionChannelsResponseDTO 对应 GET /api/v2/extensions/oauth/channels 返回的八维能力矩阵。
type OAuthExtensionChannelsResponseDTO struct {
	Status          string                               `json:"status"`
	Supported       bool                                 `json:"supported"`
	Writable        bool                                 `json:"writable"`
	ReadOnlyReason  string                               `json:"read_only_reason,omitempty"`
	ServerID        string                               `json:"server_id,omitempty"`
	BootID          string                               `json:"boot_id,omitempty"`
	ConnectionEpoch uint64                               `json:"connection_epoch,omitempty"`
	Channels        map[string]OAuthChannelCapabilityDTO `json:"channels"`
}

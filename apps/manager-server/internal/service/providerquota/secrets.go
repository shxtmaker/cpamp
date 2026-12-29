package providerquota

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
)

const (
	secretEnvelopePrefix = "extenc:v1:"
	secretNonceSize      = 12
	secretTagSize        = 16
	secretKeyVersion     = 1
)

var (
	ErrSecretMasterKeyRequired = errors.New("providerquota: secret vault master key is required")
	ErrSecretEmpty             = errors.New("providerquota: secret plaintext must not be empty")
	ErrSecretDecryptFailed     = errors.New("providerquota: decrypt secret failed (invalid key, AAD mismatch, or corrupted ciphertext)")
)

// SecretVault 使用独立于 SQLite 文件的主密钥（例如 CPAMP data.key）通过 AES-256-GCM
// 认证加密存储第三方独立查账凭据（OpenRouter Management Key、OpenDesign Cookie、
// NewAPI User Access Token 等），并以 (secret_ref_id, server_id, source) 作为 AAD 防止密文跨行移植。
type SecretVault struct {
	repo       *extquota.Repository
	derivedKey []byte
	nowFunc    func() time.Time
}

// NewSecretVault 使用 32 字节或任意非空主密钥派生独立的 AES-256-GCM 密钥。
func NewSecretVault(repo *extquota.Repository, masterKey []byte) (*SecretVault, error) {
	if len(masterKey) == 0 {
		return nil, ErrSecretMasterKeyRequired
	}
	derived, err := hkdf.Key(sha256.New, masterKey, []byte("cpa-manager-plus-ext"), "ext-cpa-quota-secrets-v1", 32)
	if err != nil {
		return nil, err
	}
	return &SecretVault{
		repo:       repo,
		derivedKey: derived,
		nowFunc:    func() time.Time { return time.Now().UTC() },
	}, nil
}

// Encrypt 以 AES-256-GCM 加密明文并绑定行级 AAD，绝不在错误消息中回显明文。
func (v *SecretVault) Encrypt(secretRefID, serverID, source, plaintext string) (string, error) {
	if v == nil || len(v.derivedKey) != 32 {
		return "", ErrSecretMasterKeyRequired
	}
	trimmed := strings.TrimSpace(plaintext)
	if trimmed == "" {
		return "", ErrSecretEmpty
	}
	block, err := aes.NewCipher(v.derivedKey)
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, secretNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	aad := secretAAD(secretRefID, serverID, source)
	sealed := aead.Seal(nil, nonce, []byte(trimmed), aad)
	return secretEnvelopePrefix +
		base64.RawURLEncoding.EncodeToString(nonce) + ":" +
		base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Decrypt 校验封装格式、AAD 与 AES-256-GCM 认证标签后还原明文。
func (v *SecretVault) Decrypt(secretRefID, serverID, source, envelope string) (string, error) {
	if v == nil || len(v.derivedKey) != 32 {
		return "", ErrSecretMasterKeyRequired
	}
	if !IsValidSecretEnvelope(envelope) {
		return "", ErrSecretDecryptFailed
	}
	payload := strings.TrimPrefix(strings.TrimSpace(envelope), secretEnvelopePrefix)
	parts := strings.Split(payload, ":")
	nonce, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || len(nonce) != secretNonceSize {
		return "", ErrSecretDecryptFailed
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(ciphertext) < secretTagSize {
		return "", ErrSecretDecryptFailed
	}
	block, err := aes.NewCipher(v.derivedKey)
	if err != nil {
		return "", ErrSecretDecryptFailed
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", ErrSecretDecryptFailed
	}
	plain, err := aead.Open(nil, nonce, ciphertext, secretAAD(secretRefID, serverID, source))
	if err != nil {
		return "", ErrSecretDecryptFailed
	}
	return string(plain), nil
}

// IsValidSecretEnvelope 检查字符串是否具备合法的 extenc:v1 AES-256-GCM 密文封装结构。
func IsValidSecretEnvelope(envelope string) bool {
	trimmed := strings.TrimSpace(envelope)
	if !strings.HasPrefix(trimmed, secretEnvelopePrefix) {
		return false
	}
	payload := strings.TrimPrefix(trimmed, secretEnvelopePrefix)
	parts := strings.Split(payload, ":")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	nonce, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || len(nonce) != secretNonceSize {
		return false
	}
	ct, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(ct) < secretTagSize {
		return false
	}
	return true
}

// SaveSecret 加密并持久化独立查账凭据，仅返回脱敏元数据（has_secret + secret_updated_at_ms）。
func (v *SecretVault) SaveSecret(ctx context.Context, serverID, targetID, source, secretRefID, plaintext string) (SecretMetadata, error) {
	if v == nil || v.repo == nil {
		return SecretMetadata{}, ErrSecretMasterKeyRequired
	}
	serverID = strings.TrimSpace(serverID)
	targetID = strings.TrimSpace(targetID)
	source = strings.ToLower(strings.TrimSpace(source))
	secretRefID = strings.TrimSpace(secretRefID)
	if secretRefID == "" {
		secretRefID = CanonicalSecretRefID(serverID, targetID, source)
	}
	ciphertext, err := v.Encrypt(secretRefID, serverID, source, plaintext)
	if err != nil {
		return SecretMetadata{}, err
	}
	nowMS := v.nowFunc().UTC().UnixMilli()
	if err := v.repo.UpsertSecretRef(ctx, extquota.SecretRefRecord{
		SecretRefID: secretRefID,
		ServerID:    serverID,
		TargetID:    targetID,
		Source:      source,
		KeyVersion:  secretKeyVersion,
		Ciphertext:  ciphertext,
		UpdatedAtMS: nowMS,
	}); err != nil {
		return SecretMetadata{}, err
	}
	return SecretMetadata{
		SecretRefID:       secretRefID,
		TargetID:          targetID,
		Source:            source,
		HasSecret:         true,
		SecretUpdatedAtMS: nowMS,
	}, nil
}

// ResolvePlaintext 按 secret_ref_id 读取并解密独立查账凭据，严格核对 server_id 与 source 绑定。
func (v *SecretVault) ResolvePlaintext(ctx context.Context, secretRefID, expectedServerID, expectedSource string) (string, error) {
	if v == nil || v.repo == nil {
		return "", ErrSecretMasterKeyRequired
	}
	rec, err := v.repo.GetSecretRef(ctx, strings.TrimSpace(secretRefID))
	if err != nil {
		return "", err
	}
	if expectedServerID != "" && rec.ServerID != expectedServerID {
		return "", ErrSecretDecryptFailed
	}
	if expectedSource != "" && !strings.EqualFold(rec.Source, expectedSource) {
		return "", ErrSecretDecryptFailed
	}
	return v.Decrypt(rec.SecretRefID, rec.ServerID, rec.Source, rec.Ciphertext)
}

// GetMeta 查询单条凭据脱敏状态（不含密文与明文）。
func (v *SecretVault) GetMeta(ctx context.Context, secretRefID string) (SecretMetadata, bool, error) {
	if v == nil || v.repo == nil || strings.TrimSpace(secretRefID) == "" {
		return SecretMetadata{}, false, nil
	}
	meta, err := v.repo.GetSecretMeta(ctx, strings.TrimSpace(secretRefID))
	if errors.Is(err, extquota.ErrNotFound) {
		return SecretMetadata{}, false, nil
	}
	if err != nil {
		return SecretMetadata{}, false, err
	}
	return SecretMetadata{
		SecretRefID:       meta.SecretRefID,
		TargetID:          meta.TargetID,
		Source:            meta.Source,
		HasSecret:         true,
		SecretUpdatedAtMS: meta.UpdatedAtMS,
	}, true, nil
}

// ListMetas 列出指定 server_id 下所有凭据脱敏元数据。
func (v *SecretVault) ListMetas(ctx context.Context, serverID string) ([]SecretMetadata, error) {
	if v == nil || v.repo == nil {
		return []SecretMetadata{}, nil
	}
	metas, err := v.repo.ListSecretMetas(ctx, serverID)
	if err != nil {
		return nil, err
	}
	out := make([]SecretMetadata, 0, len(metas))
	for _, m := range metas {
		out = append(out, SecretMetadata{
			SecretRefID:       m.SecretRefID,
			TargetID:          m.TargetID,
			Source:            m.Source,
			HasSecret:         true,
			SecretUpdatedAtMS: m.UpdatedAtMS,
		})
	}
	return out, nil
}

// DeleteSecret 删除指定凭据引用。
func (v *SecretVault) DeleteSecret(ctx context.Context, secretRefID string) error {
	if v == nil || v.repo == nil {
		return nil
	}
	return v.repo.DeleteSecretRef(ctx, strings.TrimSpace(secretRefID))
}

// CanonicalSecretRefID generates a stable secret reference ID (containing no plaintext).
func CanonicalSecretRefID(serverID, targetID, source string) string {
	sum := sha256.Sum256([]byte(serverID + "\x00" + targetID + "\x00" + strings.ToLower(strings.TrimSpace(source))))
	return fmt.Sprintf("sec_%x", sum[:12])
}

// StagedSecretRefID generates a unique versioned secret reference ID for staged
// credential writes so a failed config update never overwrites a live secret.
func StagedSecretRefID() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return fmt.Sprintf("sec_staged_%x", buf), nil
}

// RedactSecrets 对错误消息或日志进行兜底脱敏，杜绝任何独立凭据泄露。
func RedactSecrets(text string, secrets ...string) string {
	out := text
	for _, sec := range secrets {
		s := strings.TrimSpace(sec)
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	return out
}

func secretAAD(secretRefID, serverID, source string) []byte {
	return []byte("ext-cpa-secret-v1|" + secretRefID + "|" + serverID + "|" + strings.ToLower(strings.TrimSpace(source)))
}

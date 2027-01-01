// Package artifact observes the exact executable selected by the Runtime
// Supervisor without making human-readable version metadata authoritative.
package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

const (
	EngineCPA              = "cpa"
	ManifestSchemaVersion  = 1
	SourceTypeOfficial     = "official"
	SourceTypeCustomPinned = "custom-pinned"
	BundleFlavorFullCustom = "full-custom"
	BundleFlavorEnv        = "CPAMP_BUNDLE_FLAVOR"
	officialCPARepoURL     = "https://github.com/router-for-me/CLIProxyAPI"
	artifactIDPrefix       = "sha256:"
	manifestLimit          = 16 << 10
)

var (
	ErrExecutableUnavailable = errors.New("active executable is unavailable")
	ErrManifestUnavailable   = errors.New("trusted artifact manifest is unavailable")
	ErrManifestInvalid       = errors.New("trusted artifact manifest is invalid")
	ErrManifestMismatch      = errors.New("trusted artifact manifest does not match the active executable")
)

// ID is the content-derived identity of exact executable bytes.
type ID string

func (id ID) IsValid() bool {
	value := string(id)
	if len(value) != len(artifactIDPrefix)+sha256.Size*2 || !strings.HasPrefix(value, artifactIDPrefix) {
		return false
	}
	for _, character := range value[len(artifactIDPrefix):] {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

// IsValidSourceType reports whether sourceType is empty (legacy official
// manifest) or a supported canonical sourceType value.
func IsValidSourceType(sourceType string) bool {
	switch sourceType {
	case "", SourceTypeOfficial, SourceTypeCustomPinned:
		return true
	default:
		return false
	}
}

// IsValidSourceCommit reports whether commit is a canonical 40-character
// lowercase hexadecimal Git commit SHA.
func IsValidSourceCommit(commit string) bool {
	if len(commit) != 40 {
		return false
	}
	for _, character := range commit {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

// IsCustomBundleFlavor reports whether the configured CPAMP_BUNDLE_FLAVOR value
// activates paired full-custom bundle mode.
func IsCustomBundleFlavor(flavor string) bool {
	return strings.TrimSpace(flavor) == BundleFlavorFullCustom
}

// Observation is safe to expose on the private Runtime status contract.
// Version is trusted display metadata only and is never an update fence.
type Observation struct {
	Engine       string `json:"engine"`
	ArtifactID   ID     `json:"artifactId"`
	Version      string `json:"version,omitempty"`
	SourceType   string `json:"sourceType,omitempty"`
	SourceCommit string `json:"sourceCommit,omitempty"`
}

func (o Observation) Validate() error {
	if o.Engine != EngineCPA {
		return fmt.Errorf("unsupported artifact engine %q", o.Engine)
	}
	if !o.ArtifactID.IsValid() {
		return fmt.Errorf("invalid artifact ID %q", o.ArtifactID)
	}
	if o.Version != strings.TrimSpace(o.Version) {
		return errors.New("artifact version must not contain surrounding whitespace")
	}
	if !IsValidSourceType(o.SourceType) {
		return fmt.Errorf("unsupported artifact source type %q", o.SourceType)
	}
	if o.SourceCommit != "" && !IsValidSourceCommit(o.SourceCommit) {
		return fmt.Errorf("invalid artifact source commit %q", o.SourceCommit)
	}
	return nil
}

// Manifest describes the CPAMP-owned trusted CPA artifact metadata file
// (cpa-artifact.json or staged artifact.json).
type Manifest struct {
	SchemaVersion        int      `json:"schemaVersion"`
	Engine               string   `json:"engine"`
	Version              string   `json:"version"`
	ArtifactID           ID       `json:"artifactId"`
	SourceArchiveDigest  string   `json:"sourceArchiveDigest,omitempty"`
	SourceType           string   `json:"sourceType,omitempty"`
	SourceRepo           string   `json:"sourceRepo,omitempty"`
	SourceCommit         string   `json:"sourceCommit,omitempty"`
	RequiredCapabilities []string `json:"requiredCapabilities,omitempty"`
}

// IsCustomPinned reports whether the manifest pins a paired custom CPA build.
func (m Manifest) IsCustomPinned() bool {
	return m.SourceType == SourceTypeCustomPinned
}

// Validate checks canonical schema and field invariants for Manifest.
func (m Manifest) Validate() error {
	if m.SchemaVersion != ManifestSchemaVersion || m.Engine != EngineCPA ||
		m.Version == "" || m.Version != strings.TrimSpace(m.Version) || !m.ArtifactID.IsValid() {
		return fmt.Errorf("%w: unsupported schema or noncanonical fields", ErrManifestInvalid)
	}
	if !IsValidSourceType(m.SourceType) {
		return fmt.Errorf("%w: unsupported sourceType %q", ErrManifestInvalid, m.SourceType)
	}
	if m.SourceCommit != "" && !IsValidSourceCommit(m.SourceCommit) {
		return fmt.Errorf("%w: invalid sourceCommit %q", ErrManifestInvalid, m.SourceCommit)
	}
	if m.SourceRepo != "" {
		if m.SourceRepo != strings.TrimSpace(m.SourceRepo) ||
			strings.ContainsAny(m.SourceRepo, " \t\r\n\x00") ||
			!strings.HasPrefix(m.SourceRepo, "https://") {
			return fmt.Errorf("%w: invalid sourceRepo %q", ErrManifestInvalid, m.SourceRepo)
		}
		if m.IsCustomPinned() && strings.EqualFold(strings.TrimRight(m.SourceRepo, "/"), officialCPARepoURL) {
			return fmt.Errorf("%w: custom-pinned manifest must not claim official CPA repository", ErrManifestInvalid)
		}
	}
	for _, capability := range m.RequiredCapabilities {
		if capability == "" || capability != strings.TrimSpace(capability) || strings.ContainsAny(capability, " \t\r\n\x00") {
			return fmt.Errorf("%w: invalid requiredCapabilities entry %q", ErrManifestInvalid, capability)
		}
	}
	return nil
}

// ParseManifest strictly decodes and validates a CPAMP-owned CPA artifact manifest.
func ParseManifest(encoded []byte) (Manifest, error) {
	if len(encoded) > manifestLimit {
		return Manifest{}, fmt.Errorf("%w: manifest exceeds %d bytes", ErrManifestInvalid, manifestLimit)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var trusted Manifest
	if err := decoder.Decode(&trusted); err != nil {
		return Manifest{}, fmt.Errorf("%w: decode manifest: %v", ErrManifestInvalid, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Manifest{}, fmt.Errorf("%w: manifest must contain one JSON value", ErrManifestInvalid)
	}
	if err := trusted.Validate(); err != nil {
		return Manifest{}, err
	}
	return trusted, nil
}

// LoadManifest reads, strictly decodes, and validates a CPA artifact manifest file.
func LoadManifest(manifestPath string) (Manifest, error) {
	if strings.TrimSpace(manifestPath) == "" {
		return Manifest{}, ErrManifestUnavailable
	}
	encoded, err := readManifestFile(manifestPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("%w: read manifest: %v", ErrManifestUnavailable, err)
	}
	return ParseManifest(encoded)
}

type fileOpener func(string) (io.ReadCloser, error)
type fileReader func(string) ([]byte, error)

// Observer caches an observation produced at an owning lifecycle boundary.
// Supervisor startup and every eligible child spawn refresh it; status polling
// only reads this cache. A future owning switch path can also refresh after it
// has atomically selected a new executable.
type Observer struct {
	executablePath string
	manifestPath   string
	openFile       fileOpener
	readFile       fileReader

	mu          sync.RWMutex
	observation *Observation
	lastError   error
}

func NewObserver(executablePath, manifestPath string) *Observer {
	return newObserver(executablePath, manifestPath, func(path string) (io.ReadCloser, error) {
		return os.Open(path)
	}, readManifestFile)
}

func readManifestFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	encoded, readErr := io.ReadAll(io.LimitReader(file, manifestLimit+1))
	return encoded, errors.Join(readErr, file.Close())
}

func newObserver(executablePath, manifestPath string, openFile fileOpener, readFile fileReader) *Observer {
	return &Observer{
		executablePath: executablePath,
		manifestPath:   manifestPath,
		openFile:       openFile,
		readFile:       readFile,
	}
}

// Refresh recomputes identity from the exact configured executable bytes.
// Manifest failures preserve the exact digest while withholding Version.
func (o *Observer) Refresh() error {
	return o.RefreshFrom(o.executablePath, o.manifestPath)
}

// RefreshFrom recomputes truth for the exact executable selected for one
// spawn. The caller owns path policy; this observer only hashes bytes and
// binds optional CPAMP-owned metadata to that digest.
func (o *Observer) RefreshFrom(executablePath, manifestPath string) error {
	observed, err := o.observe(executablePath, manifestPath)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lastError = err
	if observed.ArtifactID == "" {
		o.observation = nil
		return err
	}
	o.observation = &observed
	return err
}

// Observation returns a defensive copy of the cached observation and performs
// no filesystem access or hashing.
func (o *Observer) Observation() *Observation {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.observation == nil {
		return nil
	}
	observed := *o.observation
	return &observed
}

// Invalidate clears the cached observation and records err as LastError.
func (o *Observer) Invalidate(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.observation = nil
	o.lastError = err
}

func (o *Observer) LastError() error {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.lastError
}

func (o *Observer) observe(executablePath, manifestPath string) (Observation, error) {
	file, err := o.openFile(executablePath)
	if err != nil {
		return Observation{}, fmt.Errorf("%w: open executable: %v", ErrExecutableUnavailable, err)
	}
	hasher := sha256.New()
	_, copyErr := io.Copy(hasher, file)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		return Observation{}, fmt.Errorf("%w: read executable: %v", ErrExecutableUnavailable, errors.Join(copyErr, closeErr))
	}
	observed := Observation{
		Engine:     EngineCPA,
		ArtifactID: ID(artifactIDPrefix + hex.EncodeToString(hasher.Sum(nil))),
	}

	trusted, err := o.loadManifest(manifestPath)
	if err != nil {
		return observed, err
	}
	if trusted.ArtifactID != observed.ArtifactID {
		return observed, fmt.Errorf("%w: manifest artifact ID differs from executable digest", ErrManifestMismatch)
	}
	observed.Version = trusted.Version
	observed.SourceType = trusted.SourceType
	observed.SourceCommit = trusted.SourceCommit
	return observed, nil
}

func (o *Observer) loadManifest(manifestPath string) (Manifest, error) {
	if strings.TrimSpace(manifestPath) == "" {
		return Manifest{}, ErrManifestUnavailable
	}
	encoded, err := o.readFile(manifestPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("%w: read manifest: %v", ErrManifestUnavailable, err)
	}
	return ParseManifest(encoded)
}

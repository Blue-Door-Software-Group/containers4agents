package types

import (
	"context"
	"io"
	"time"
)

type SandboxSpec struct {
	ExternalID   string
	Profile      string
	ImageVersion string
	Image        string
	// Network is "none" (the default, also when empty) or "egress": outbound access only, on the
	// provider's dedicated egress network. The operator's image registry decides it, never a caller.
	Network string
	// Persistent mounts /workspace from a named volume keyed by ExternalID, kept when the sandbox
	// is removed (VolumePurger removes it), so a sandbox created again under the id finds it.
	Persistent bool
	Runtime    RuntimeOptions
	// Request images (policy request_images): RegistryAuth logs in for this pull only, never
	// stored; AlwaysPull makes the registry check every use (a private image another tenant
	// pulled is never served from the cache); EgressAllowlist is the egress_allowlist hosts.
	RegistryAuth    *RegistryAuth
	AlwaysPull      bool
	EgressAllowlist []string
}

// RegistryAuth is a registry login for one pull.
type RegistryAuth struct {
	Server, Username, Password string
}

// VolumePurger removes a persistent sandbox's workspace volume (a prune with purge).
type VolumePurger interface {
	RemoveWorkspaceVolume(ctx context.Context, externalID string) error
}

// Network modes of a sandbox.
const (
	NetworkNone            = "none"
	NetworkEgress          = "egress"
	NetworkEgressAllowlist = "egress_allowlist"
)

type RuntimeOptions struct {
	CPUMaxCores         float64
	MemoryMaxBytes      int64
	TmpDiskMaxBytes     int64
	PIDsMax             int
	ExecUser            string
	DropAllCapabilities bool
	NoNewPrivileges     bool
	ReadOnlyRootFS      bool
	SeccompProfilePath  string
	// Runtime is the Docker runtime ("" is Docker's default); StartDockerd starts the image's
	// dockerd as the container's root before the idle process (nested profiles, sysbox-runc).
	Runtime      string
	StartDockerd bool
}

type ProviderContainer struct {
	ProviderRef string
	State       string
	// ImageDigest is the image it was created from (repo@sha256:…, or the image id), when known.
	ImageDigest string
}

type ExecRequest struct {
	Command        []string
	Timeout        time.Duration
	MaxStdoutBytes int
	MaxStderrBytes int
	User           string
	// Env is extra environment for this command only (name → value); never logged.
	Env map[string]string
}

type ExecResult struct {
	Status       string
	ExitCode     *int
	Stdout       string
	Stderr       string
	TruncatedOut bool
	TruncatedErr bool
}

type FileEntry struct {
	Path      string
	Name      string
	Type      string
	SizeBytes int64
	ModTime   time.Time
	Hash      *FileHash
}

type FileHash struct {
	Algorithm string
	Value     string
}

type UsageSnapshot struct {
	WorkspaceBytes int64
	FileCount      int64
}

type ContainerProvider interface {
	CreateSandbox(ctx context.Context, spec SandboxSpec) (ProviderContainer, error)
	StartSandbox(ctx context.Context, providerRef string) error
	StopSandbox(ctx context.Context, providerRef string) error
	PruneSandbox(ctx context.Context, providerRef string) error
	Exec(ctx context.Context, providerRef string, req ExecRequest) (ExecResult, error)
	UploadFile(ctx context.Context, providerRef string, path string, content io.Reader) error
	DownloadFile(ctx context.Context, providerRef string, path string, dst io.Writer) error
	DeletePath(ctx context.Context, providerRef string, path string) error
	ListWorkspace(ctx context.Context, providerRef string) ([]FileEntry, error)
	ReadUsage(ctx context.Context, providerRef string) (UsageSnapshot, error)
}

package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/Blue-Door-Software-Group/containers4agents/internal/provider/types"
)

type Provider struct {
	host            string
	cli             *client.Client
	imagePullPolicy string
	registryAuth    *registry.AuthConfig
	devMode         bool
	proxyImage      string
}

func New(host string) (*Provider, error) {
	return NewWithOptions(host, Options{})
}

type Options struct {
	ImagePullPolicy  string
	RegistryServer   string
	RegistryUsername string
	RegistryPassword string
	DevMode          bool
	// EgressProxyImage runs egress_allowlist sandboxes' proxies (containers4agents' own image);
	// empty leaves that network unavailable.
	EgressProxyImage string
}

func NewWithOptions(host string, opts Options) (*Provider, error) {
	clientOpts := []client.Opt{
		client.FromEnv,
		client.WithAPIVersionNegotiation(),
	}
	if strings.TrimSpace(host) != "" {
		clientOpts = append(clientOpts, client.WithHost(host))
	}

	cli, err := client.NewClientWithOpts(clientOpts...)
	if err != nil {
		return nil, fmt.Errorf("%w: init docker client: %v", types.ErrProviderUnavailable, err)
	}

	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := cli.Ping(pingCtx); err != nil {
		_ = cli.Close()
		return nil, fmt.Errorf("%w: ping docker daemon: %v", types.ErrProviderUnavailable, err)
	}

	pullPolicy, err := normalizeImagePullPolicy(opts.ImagePullPolicy)
	if err != nil {
		_ = cli.Close()
		return nil, err
	}
	registryAuth, err := buildRegistryAuthConfig(opts.RegistryServer, opts.RegistryUsername, opts.RegistryPassword)
	if err != nil {
		_ = cli.Close()
		return nil, err
	}

	return &Provider{
		host:            host,
		cli:             cli,
		imagePullPolicy: pullPolicy,
		registryAuth:    registryAuth,
		devMode:         opts.DevMode,
		proxyImage:      strings.TrimSpace(opts.EgressProxyImage),
	}, nil
}

func (p *Provider) CreateSandbox(ctx context.Context, spec types.SandboxSpec) (types.ProviderContainer, error) {
	if err := p.ensureImageFor(ctx, spec); err != nil {
		return types.ProviderContainer{}, err
	}

	var networkMode container.NetworkMode
	var proxyID string
	if spec.Network == types.NetworkEgressAllowlist {
		netName, id, err := p.allowlistNetwork(ctx, spec)
		if err != nil {
			return types.ProviderContainer{}, err
		}
		networkMode, proxyID = container.NetworkMode(netName), id
	} else {
		var err error
		if networkMode, err = p.networkMode(ctx, spec.Network); err != nil {
			return types.ProviderContainer{}, err
		}
	}
	var mounts []mount.Mount
	if spec.Persistent {
		name, err := p.ensureWorkspaceVolume(ctx, spec.ExternalID)
		if err != nil {
			return types.ProviderContainer{}, err
		}
		mounts = append(mounts, mount.Mount{Type: mount.TypeVolume, Source: name, Target: "/workspace"})
	}
	cfg, hostCfg := containerConfig(spec, networkMode, mounts)
	if proxyID != "" {
		cfg.Labels[egressProxyLabel] = proxyID
		cfg.Env = append(cfg.Env, proxyEnv()...)
	}

	created, err := p.cli.ContainerCreate(ctx, cfg, hostCfg, nil, nil, "")
	if err != nil {
		p.removeAllowlistNetwork(ctx, proxyID, string(networkMode))
		return types.ProviderContainer{}, mapDockerErr(err)
	}
	containerID := strings.TrimSpace(created.ID)
	if err := p.cli.ContainerStart(ctx, containerID, container.StartOptions{}); err != nil {
		return types.ProviderContainer{}, mapDockerErr(err)
	}

	return types.ProviderContainer{
		ProviderRef: containerID,
		State:       "running",
		ImageDigest: p.imageDigest(ctx, spec.Image),
	}, nil
}

// containerConfig is the Docker config for a sandbox: a pure function of the spec, so tests
// can pin what a create asks Docker for.
func containerConfig(spec types.SandboxSpec, networkMode container.NetworkMode, mounts []mount.Mount) (*container.Config, *container.HostConfig) {
	cfg := &container.Config{
		Image:      spec.Image,
		WorkingDir: "/workspace",
		Labels: map[string]string{
			"c4a.external_id":   spec.ExternalID,
			"c4a.profile":       spec.Profile,
			"c4a.image_version": spec.ImageVersion,
			"c4a.network":       networkLabel(spec.Network),
		},
		// The chmod may fail on a mounted volume the image's user does not own (the volume copies the
		// image's /workspace ownership when it has one): the sandbox still starts.
		Cmd: []string{"sh", "-lc", "mkdir -p /workspace; chmod 0777 /workspace 2>/dev/null; exec sleep infinity"},
	}

	if spec.Runtime.StartDockerd {
		// Nested profiles (sysbox-runc only, enforced by the policy): the main process is root
		// of the container's own user namespace, starts the image's dockerd, then idles. Execs
		// still run as the profile's exec user.
		// Not a login shell: as root, the image's profile scripts would create the exec user's
		// $HOME owned by root.
		cfg.User = "0"
		cfg.Cmd = []string{"sh", "-c", "mkdir -p /workspace; chmod 0777 /workspace 2>/dev/null; (dockerd >/var/log/c4a-dockerd.log 2>&1 &); exec sleep infinity"}
		// File scripts run as the container's user unless this label names another. Here that's
		// root, whose login shell would create the exec user's $HOME (and caches) owned by root:
		// so file operations run as the exec user instead.
		if spec.Runtime.ExecUser != "" {
			cfg.Labels[filesUserLabel] = spec.Runtime.ExecUser
		}
	}

	hostCfg := &container.HostConfig{
		Mounts:      mounts,
		NetworkMode: networkMode,
		Resources: container.Resources{
			Memory:     spec.Runtime.MemoryMaxBytes,
			MemorySwap: spec.Runtime.MemoryMaxBytes,
			NanoCPUs:   int64(spec.Runtime.CPUMaxCores * 1_000_000_000),
		},
		CapDrop:         []string{},
		SecurityOpt:     []string{},
		ReadonlyRootfs:  spec.Runtime.ReadOnlyRootFS,
		PublishAllPorts: false,
		Privileged:      false,
		AutoRemove:      false,
		RestartPolicy:   container.RestartPolicy{Name: "no"},
		Runtime:         spec.Runtime.Runtime,
	}
	if spec.Runtime.StartDockerd {
		// An init as PID 1 reaps the shims and processes nested containers leave behind;
		// sleep doesn't, and the zombies count against the profile's pids limit.
		initOn := true
		hostCfg.Init = &initOn
	}
	if spec.Runtime.MemoryMaxBytes <= 0 {
		hostCfg.Resources.Memory = 0
		hostCfg.Resources.MemorySwap = 0
	}
	if spec.Runtime.CPUMaxCores <= 0 {
		hostCfg.Resources.NanoCPUs = 0
	}
	if spec.Runtime.PIDsMax > 0 {
		pids := int64(spec.Runtime.PIDsMax)
		hostCfg.Resources.PidsLimit = &pids
	}
	if spec.Runtime.DropAllCapabilities {
		hostCfg.CapDrop = append(hostCfg.CapDrop, "ALL")
	}
	if spec.Runtime.NoNewPrivileges {
		hostCfg.SecurityOpt = append(hostCfg.SecurityOpt, "no-new-privileges")
	}
	if spec.Runtime.SeccompProfilePath != "" {
		hostCfg.SecurityOpt = append(hostCfg.SecurityOpt, "seccomp="+spec.Runtime.SeccompProfilePath)
	}
	if spec.Runtime.TmpDiskMaxBytes > 0 {
		hostCfg.Tmpfs = map[string]string{
			"/tmp": fmt.Sprintf("rw,noexec,nosuid,size=%d", spec.Runtime.TmpDiskMaxBytes),
		}
	}

	return cfg, hostCfg
}

func (p *Provider) StartSandbox(ctx context.Context, providerRef string) error {
	if proxy := p.proxyOf(ctx, providerRef); proxy != "" {
		if err := p.cli.ContainerStart(ctx, proxy, container.StartOptions{}); err != nil {
			return mapDockerErr(err)
		}
	}
	if err := p.cli.ContainerStart(ctx, providerRef, container.StartOptions{}); err != nil {
		return mapDockerErr(err)
	}
	return nil
}

func (p *Provider) StopSandbox(ctx context.Context, providerRef string) error {
	timeout := 10
	proxy := p.proxyOf(ctx, providerRef)
	if err := p.cli.ContainerStop(ctx, providerRef, container.StopOptions{Timeout: &timeout}); err != nil {
		return mapDockerErr(err)
	}
	if proxy != "" {
		_ = p.cli.ContainerStop(ctx, proxy, container.StopOptions{Timeout: &timeout})
	}
	return nil
}

func (p *Provider) PruneSandbox(ctx context.Context, providerRef string) error {
	proxy, netName := p.proxyOf(ctx, providerRef), p.networkOf(ctx, providerRef)
	if err := p.cli.ContainerRemove(ctx, providerRef, container.RemoveOptions{Force: true}); err != nil {
		return mapDockerErr(err)
	}
	if proxy != "" {
		p.removeAllowlistNetwork(ctx, proxy, netName)
	}
	return nil
}

func (p *Provider) Exec(ctx context.Context, providerRef string, req types.ExecRequest) (types.ExecResult, error) {
	if providerRef == "" {
		return types.ExecResult{}, fmt.Errorf("%w: missing provider reference", types.ErrProviderInternal)
	}
	if len(req.Command) == 0 {
		return types.ExecResult{}, fmt.Errorf("%w: empty command", types.ErrProviderInternal)
	}

	stdoutBuffer := newLimitedBuffer(req.MaxStdoutBytes)
	stderrBuffer := newLimitedBuffer(req.MaxStderrBytes)

	exitCode, err := p.runExec(ctx, providerRef, req.Command, req.User, execEnv(req.Env), nil, stdoutBuffer, stderrBuffer)
	result := types.ExecResult{
		Stdout:       stdoutBuffer.String(),
		Stderr:       stderrBuffer.String(),
		TruncatedOut: stdoutBuffer.Truncated(),
		TruncatedErr: stderrBuffer.Truncated(),
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		result.Status = "timeout"
		return result, nil
	}
	if err != nil {
		return types.ExecResult{}, mapDockerErr(err)
	}
	if exitCode == 0 {
		exitCode := 0
		result.Status = "ok"
		result.ExitCode = &exitCode
		return result, nil
	}
	result.ExitCode = &exitCode
	result.Status = mapExecExitStatus(result.Stderr, exitCode)
	return result, nil
}

func mapExecExitStatus(stderr string, exitCode int) string {
	message := strings.ToLower(stderr)
	switch {
	case strings.Contains(message, "out of memory"), strings.Contains(message, "oom"), exitCode == 137:
		return "oom"
	case strings.Contains(message, "no space left on device"), strings.Contains(message, "disk quota exceeded"):
		return "disk_quota"
	case strings.Contains(message, "operation not permitted"), strings.Contains(message, "permission denied"), strings.Contains(message, "seccomp"):
		return "sandbox_violation"
	case strings.Contains(message, "is not running"):
		return "killed"
	default:
		return "user_error"
	}
}

func (p *Provider) UploadFile(ctx context.Context, providerRef string, path string, content io.Reader) error {
	if providerRef == "" {
		return fmt.Errorf("%w: missing provider reference", types.ErrProviderInternal)
	}
	if path == "" {
		return fmt.Errorf("%w: missing file path", types.ErrProviderInternal)
	}

	script := uploadScript()

	stderrBuffer := newLimitedBuffer(16 * 1024)
	if err := p.runFileScript(
		ctx,
		providerRef,
		[]string{"sh", "-lc", script, "--", path},
		content,
		io.Discard,
		stderrBuffer,
		"upload",
		path,
	); err != nil {
		return err
	}
	return nil
}

// uploadScript writes stdin to /workspace/$1. It runs as the image's user while commands run as
// the exec user (another uid), so it creates folders and files with umask 000: a folder an upload
// made must take new files from commands, and an uploaded file must be editable in place by them.
// The workspace is the sandbox's own; nothing outside it is reachable either way.
func uploadScript() string {
	return strings.Join([]string{
		"set -eu",
		"umask 000",
		`rel="$1"`,
		`dest="/workspace/$rel"`,
		`parent=$(dirname "$dest")`,
		`mkdir -p "$parent"`,
		`resolved_parent=$(readlink -f "$parent")`,
		`case "$resolved_parent/" in /workspace/*) ;; *) echo "path escapes workspace" >&2; exit 42;; esac`,
		`final="$resolved_parent/$(basename "$dest")"`,
		`if [ -L "$final" ]; then`,
		`  resolved_final=$(readlink -f "$final" || true)`,
		`  case "$resolved_final" in /workspace/*) ;; *) echo "symlink escapes workspace" >&2; exit 42;; esac`,
		`fi`,
		`cat > "$final"`,
	}, "\n")
}

func (p *Provider) DownloadFile(ctx context.Context, providerRef string, path string, dst io.Writer) error {
	if providerRef == "" {
		return fmt.Errorf("%w: missing provider reference", types.ErrProviderInternal)
	}
	if path == "" {
		return fmt.Errorf("%w: missing file path", types.ErrProviderInternal)
	}
	if dst == nil {
		return fmt.Errorf("%w: missing destination writer", types.ErrProviderInternal)
	}

	script := strings.Join([]string{
		"set -eu",
		`rel="$1"`,
		`target="/workspace/$rel"`,
		`resolved=$(readlink -f "$target" 2>/dev/null || true)`,
		`if [ -z "$resolved" ]; then echo "not found" >&2; exit 44; fi`,
		`case "$resolved" in /workspace/*) ;; *) echo "path escapes workspace" >&2; exit 42;; esac`,
		`if [ ! -f "$resolved" ]; then echo "not a regular file" >&2; exit 45; fi`,
		`cat "$resolved"`,
	}, "\n")

	stderrBuffer := newLimitedBuffer(16 * 1024)
	if err := p.runFileScript(
		ctx,
		providerRef,
		[]string{"sh", "-lc", script, "--", path},
		nil,
		dst,
		stderrBuffer,
		"download",
		path,
	); err != nil {
		return err
	}
	return nil
}

func (p *Provider) DeletePath(ctx context.Context, providerRef string, path string) error {
	if providerRef == "" {
		return fmt.Errorf("%w: missing provider reference", types.ErrProviderInternal)
	}
	if path == "" {
		return fmt.Errorf("%w: missing file path", types.ErrProviderInternal)
	}

	script := strings.Join([]string{
		"set -eu",
		`rel="$1"`,
		`target="/workspace/$rel"`,
		`resolved=$(readlink -f "$target" 2>/dev/null || true)`,
		`if [ -z "$resolved" ]; then echo "not found" >&2; exit 44; fi`,
		`case "$resolved" in /workspace/*) ;; *) echo "path escapes workspace" >&2; exit 42;; esac`,
		`if [ "$resolved" = "/workspace" ]; then echo "cannot delete workspace root" >&2; exit 42; fi`,
		`rm -rf -- "$resolved"`,
	}, "\n")

	stderrBuffer := newLimitedBuffer(16 * 1024)
	if err := p.runFileScript(
		ctx,
		providerRef,
		[]string{"sh", "-lc", script, "--", path},
		nil,
		io.Discard,
		stderrBuffer,
		"delete",
		path,
	); err != nil {
		return err
	}
	return nil
}

func (p *Provider) ListWorkspace(ctx context.Context, providerRef string) ([]types.FileEntry, error) {
	if providerRef == "" {
		return nil, fmt.Errorf("%w: missing provider reference", types.ErrProviderInternal)
	}

	script := `set -eu
find /workspace -mindepth 1 -exec sh -c '
for p do
  rel="${p#/workspace/}"
  name="${rel##*/}"
  if [ -d "$p" ]; then
    typ="directory"; size="0"; hash=""
  elif [ -f "$p" ]; then
    typ="file"; size=$(wc -c < "$p" | tr -d " "); hash=$(sha256sum "$p"); hash=${hash%% *}
  elif [ -L "$p" ]; then
    typ="symlink"; size="0"; hash=""
  else
    typ="other"; size="0"; hash=""
  fi
  mtime=$(stat -c %Y "$p" 2>/dev/null || stat -f %m "$p")
  printf "%s\0%s\0%s\0%s\0%s\0%s\0" "$rel" "$name" "$typ" "$size" "$mtime" "$hash"
done
' sh {} +`

	stdoutBuffer := &bytes.Buffer{}
	stderrBuffer := newLimitedBuffer(16 * 1024)
	if err := p.runFileScript(
		ctx,
		providerRef,
		[]string{"sh", "-lc", script},
		nil,
		stdoutBuffer,
		stderrBuffer,
		"manifest",
		"",
	); err != nil {
		return nil, err
	}

	return parseManifestOutput(stdoutBuffer.Bytes())
}

func (p *Provider) ReadUsage(ctx context.Context, providerRef string) (types.UsageSnapshot, error) {
	if providerRef == "" {
		return types.UsageSnapshot{}, fmt.Errorf("%w: missing provider reference", types.ErrProviderInternal)
	}

	script := strings.Join([]string{
		"set -eu",
		`bytes=$(find /workspace -type f -exec wc -c {} + 2>/dev/null | awk 'BEGIN{s=0} { if ($2 != "total") s += $1 } END { print s + 0 }')`,
		`count=$(find /workspace -type f 2>/dev/null | wc -l | tr -d ' ')`,
		`printf '%s\t%s\n' "$bytes" "$count"`,
	}, "\n")

	stdoutBuffer := &bytes.Buffer{}
	stderrBuffer := newLimitedBuffer(16 * 1024)
	if err := p.runFileScript(
		ctx,
		providerRef,
		[]string{"sh", "-lc", script},
		nil,
		stdoutBuffer,
		stderrBuffer,
		"usage",
		"",
	); err != nil {
		return types.UsageSnapshot{}, err
	}

	parts := strings.Split(strings.TrimSpace(stdoutBuffer.String()), "\t")
	if len(parts) != 2 {
		return types.UsageSnapshot{}, fmt.Errorf("%w: malformed usage output %q", types.ErrProviderInternal, strings.TrimSpace(stdoutBuffer.String()))
	}

	bytesUsed, parseErr := strconv.ParseInt(parts[0], 10, 64)
	if parseErr != nil {
		return types.UsageSnapshot{}, fmt.Errorf("%w: invalid usage bytes %q", types.ErrProviderInternal, parts[0])
	}
	fileCount, parseErr := strconv.ParseInt(parts[1], 10, 64)
	if parseErr != nil {
		return types.UsageSnapshot{}, fmt.Errorf("%w: invalid usage file count %q", types.ErrProviderInternal, parts[1])
	}

	return types.UsageSnapshot{
		WorkspaceBytes: bytesUsed,
		FileCount:      fileCount,
	}, nil
}

func (p *Provider) State(ctx context.Context, providerRef string) (string, error) {
	inspect, err := p.cli.ContainerInspect(ctx, providerRef)
	if err != nil {
		return "", mapDockerErr(err)
	}
	if inspect.State == nil {
		return "", types.ErrProviderInternal
	}
	switch inspect.State.Running {
	case true:
		return "running", nil
	case false:
		return "stopped", nil
	}
	return "", types.ErrProviderInternal
}

func (p *Provider) ensureImage(ctx context.Context, imageRef string) error {
	if p.imagePullPolicy == "never" || p.imagePullPolicy == "if-not-present" {
		_, _, inspectErr := p.cli.ImageInspectWithRaw(ctx, imageRef)
		if inspectErr == nil {
			return nil
		}
		if p.imagePullPolicy == "never" {
			return fmt.Errorf("%w: image %s not present locally and pull policy is never", types.ErrProviderNotFound, imageRef)
		}
		if !errdefs.IsNotFound(inspectErr) {
			return mapDockerErr(inspectErr)
		}
	}

	pullOpts := image.PullOptions{}
	if p.registryAuth != nil {
		rawAuth, err := json.Marshal(p.registryAuth)
		if err != nil {
			return fmt.Errorf("%w: encode registry auth: %v", types.ErrProviderInternal, err)
		}
		pullOpts.RegistryAuth = base64.StdEncoding.EncodeToString(rawAuth)
	}

	reader, err := p.cli.ImagePull(ctx, imageRef, pullOpts)
	if err != nil {
		return mapDockerErr(err)
	}
	defer reader.Close()
	_, _ = io.Copy(io.Discard, reader)
	return nil
}

func normalizeImagePullPolicy(policy string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(policy))
	if normalized == "" {
		return "if-not-present", nil
	}
	switch normalized {
	case "always", "if-not-present", "never":
		return normalized, nil
	default:
		return "", fmt.Errorf("%w: invalid image pull policy %q", types.ErrProviderInternal, policy)
	}
}

func buildRegistryAuthConfig(server, username, password string) (*registry.AuthConfig, error) {
	if strings.TrimSpace(username) == "" && strings.TrimSpace(password) == "" {
		return nil, nil
	}
	if strings.TrimSpace(username) == "" || strings.TrimSpace(password) == "" {
		return nil, fmt.Errorf("%w: registry username/password must both be set", types.ErrProviderInternal)
	}
	registryServer := strings.TrimSpace(server)
	if registryServer == "" {
		registryServer = "ghcr.io"
	}
	return &registry.AuthConfig{
		Username:      strings.TrimSpace(username),
		Password:      strings.TrimSpace(password),
		ServerAddress: registryServer,
	}, nil
}

func parseManifestOutput(raw []byte) ([]types.FileEntry, error) {
	if len(raw) == 0 {
		return []types.FileEntry{}, nil
	}

	parts := bytes.Split(raw, []byte{0})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 {
		return []types.FileEntry{}, nil
	}
	if len(parts)%6 != 0 {
		return nil, fmt.Errorf("%w: malformed manifest output", types.ErrProviderInternal)
	}

	entries := make([]types.FileEntry, 0, len(parts)/6)
	for i := 0; i < len(parts); i += 6 {
		pathField := string(parts[i])
		nameField := string(parts[i+1])
		typeField := string(parts[i+2])
		sizeField := string(parts[i+3])
		mtimeField := string(parts[i+4])
		hashField := string(parts[i+5])

		size, parseErr := strconv.ParseInt(sizeField, 10, 64)
		if parseErr != nil {
			return nil, fmt.Errorf("%w: invalid file size", types.ErrProviderInternal)
		}
		mtimeUnix, parseErr := strconv.ParseInt(mtimeField, 10, 64)
		if parseErr != nil {
			return nil, fmt.Errorf("%w: invalid mtime", types.ErrProviderInternal)
		}

		entry := types.FileEntry{
			Path:      pathField,
			Name:      nameField,
			Type:      typeField,
			SizeBytes: size,
			ModTime:   time.Unix(mtimeUnix, 0).UTC(),
		}
		if entry.Type == "file" && hashField != "" {
			entry.Hash = &types.FileHash{
				Algorithm: "sha256",
				Value:     hashField,
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func mapDockerErr(err error) error {
	if err == nil {
		return nil
	}
	message := strings.ToLower(strings.TrimSpace(err.Error()))
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %v", types.ErrProviderTimeout, err)
	case errdefs.IsNotFound(err):
		return fmt.Errorf("%w: %v", types.ErrProviderNotFound, err)
	case errdefs.IsUnavailable(err), errdefs.IsSystem(err):
		return fmt.Errorf("%w: %v", types.ErrProviderUnavailable, err)
	case errdefs.IsConflict(err):
		return fmt.Errorf("%w: %v", types.ErrProviderConflict, err)
	case errdefs.IsForbidden(err), errdefs.IsUnauthorized(err):
		return fmt.Errorf("%w: %v", types.ErrProviderDenied, err)
	case strings.Contains(message, "cannot connect to the docker daemon"),
		strings.Contains(message, "error during connect"),
		strings.Contains(message, "is the docker daemon running"),
		strings.Contains(message, "connection refused"),
		strings.Contains(message, "no such host"):
		// Preserve provider-unavailable semantics for untyped connectivity errors.
		return fmt.Errorf("%w: %v", types.ErrProviderUnavailable, err)
	default:
		return fmt.Errorf("%w: %v", types.ErrProviderInternal, err)
	}
}

func (p *Provider) Close() error {
	if p == nil || p.cli == nil {
		return nil
	}
	return p.cli.Close()
}

func (p *Provider) mapFileOpErr(err error, stderr string, operation string, path string) error {
	if err == nil {
		return nil
	}

	message := strings.TrimSpace(stderr)
	if message == "" {
		message = err.Error()
	}
	switch {
	case errdefs.IsNotFound(err):
		return types.ErrProviderNotFound
	case errdefs.IsUnavailable(err), errdefs.IsSystem(err):
		return types.ErrProviderUnavailable
	case strings.Contains(strings.ToLower(message), "no space left on device"), strings.Contains(strings.ToLower(message), "disk quota exceeded"):
		return types.ErrProviderQuotaExceeded
	case errors.Is(err, context.DeadlineExceeded):
		return types.ErrProviderTimeout
	default:
		if path != "" {
			return fmt.Errorf("%w: %s %s: %s", types.ErrProviderInternal, operation, path, message)
		}
		return fmt.Errorf("%w: %s: %s", types.ErrProviderInternal, operation, message)
	}
}

func (p *Provider) mapFileExitCode(code int, stderr string, operation string, filePath string) error {
	switch code {
	case 42, 45:
		return types.ErrProviderDenied
	case 44:
		return types.ErrProviderNotFound
	}
	message := strings.TrimSpace(stderr)
	if message == "" {
		message = fmt.Sprintf("operation %s failed with exit code %d", operation, code)
	}
	if filePath != "" {
		return fmt.Errorf("%w: %s %s: %s", types.ErrProviderInternal, operation, filePath, message)
	}
	return fmt.Errorf("%w: %s: %s", types.ErrProviderInternal, operation, message)
}

var _ types.ContainerProvider = (*Provider)(nil)
var _ interface {
	State(context.Context, string) (string, error)
} = (*Provider)(nil)

type limitedBuffer struct {
	builder   strings.Builder
	maxBytes  int
	written   int
	truncated bool
}

func newLimitedBuffer(maxBytes int) *limitedBuffer {
	if maxBytes < 1 {
		maxBytes = 1
	}
	return &limitedBuffer{maxBytes: maxBytes}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.written += len(p)

	remaining := b.maxBytes - b.builder.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = b.builder.Write(p[:remaining])
		} else {
			_, _ = b.builder.Write(p)
		}
	}
	if b.written > b.maxBytes {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.builder.String()
}

func (b *limitedBuffer) Truncated() bool {
	return b.truncated
}

var _ io.Writer = (*limitedBuffer)(nil)

func (p *Provider) runExec(
	ctx context.Context,
	providerRef string,
	cmd []string,
	user string,
	env []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
) (int, error) {
	create, err := p.cli.ContainerExecCreate(ctx, providerRef, container.ExecOptions{
		Cmd:          cmd,
		User:         user,
		Env:          env,
		WorkingDir:   "/workspace",
		AttachStdin:  stdin != nil,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false,
	})
	if err != nil {
		return 0, err
	}

	attached, err := p.cli.ContainerExecAttach(ctx, create.ID, container.ExecAttachOptions{
		Tty: false,
	})
	if err != nil {
		return 0, err
	}
	defer attached.Close()

	stdoutWriter := stdout
	if stdoutWriter == nil {
		stdoutWriter = io.Discard
	}
	stderrWriter := stderr
	if stderrWriter == nil {
		stderrWriter = io.Discard
	}

	var stdinErr error
	if stdin != nil {
		go func() {
			_, stdinErr = io.Copy(attached.Conn, stdin)
			_ = attached.CloseWrite()
		}()
	}

	if _, err := stdcopy.StdCopy(stdoutWriter, stderrWriter, attached.Reader); err != nil && !errors.Is(err, io.EOF) {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return 0, context.DeadlineExceeded
		}
		return 0, err
	}
	if stdinErr != nil && !errors.Is(stdinErr, io.EOF) {
		return 0, stdinErr
	}

	inspect, err := p.cli.ContainerExecInspect(ctx, create.ID)
	if err != nil {
		return 0, err
	}
	return inspect.ExitCode, nil
}

// filesUserLabel names the user file scripts run as; set on nested sandboxes only.
const filesUserLabel = "c4a.files_user"

// fileScriptUserFromLabels is the exec user for a file script: the label's, or "" for the
// container's own user (every sandbox without the label, as before it existed).
func fileScriptUserFromLabels(labels map[string]string) string {
	return labels[filesUserLabel]
}

func (p *Provider) fileScriptUser(ctx context.Context, providerRef string) (string, error) {
	inspect, err := p.cli.ContainerInspect(ctx, providerRef)
	if err != nil {
		return "", err
	}
	if inspect.Config == nil {
		return "", nil
	}
	return fileScriptUserFromLabels(inspect.Config.Labels), nil
}

func (p *Provider) runFileScript(
	ctx context.Context,
	providerRef string,
	cmd []string,
	stdin io.Reader,
	stdout io.Writer,
	stderrBuffer *limitedBuffer,
	operation string,
	filePath string,
) error {
	user, err := p.fileScriptUser(ctx, providerRef)
	if err != nil {
		return p.mapFileOpErr(err, "", operation, filePath)
	}
	exitCode, err := p.runExec(ctx, providerRef, cmd, user, nil, stdin, stdout, stderrBuffer)
	if err != nil {
		if p.devMode {
			slog.WarnContext(
				ctx,
				"docker file script execution failed",
				"component", "provider_docker",
				"operation", operation,
				"provider_ref", providerRef,
				"path", filePath,
				"command", strings.Join(cmd, " "),
				"stderr", stderrBuffer.String(),
				"error", err.Error(),
			)
		}
		return p.mapFileOpErr(err, stderrBuffer.String(), operation, filePath)
	}
	if exitCode != 0 {
		if p.devMode {
			slog.WarnContext(
				ctx,
				"docker file script returned non-zero exit",
				"component", "provider_docker",
				"operation", operation,
				"provider_ref", providerRef,
				"path", filePath,
				"command", strings.Join(cmd, " "),
				"exit_code", exitCode,
				"stderr", stderrBuffer.String(),
			)
		}
		return p.mapFileExitCode(exitCode, stderrBuffer.String(), operation, filePath)
	}
	return nil
}

// EgressNetworkName is the bridge network egress sandboxes join: outbound access only. Docker
// cannot deny destinations on its own; scripts/egress-firewall.sh installs DOCKER-USER rules for
// this network (metadata IPs, RFC1918, link-local, control planes).
const EgressNetworkName = "c4a-egress"

// EgressBridgeName is the egress network's bridge interface on the host.
const EgressBridgeName = "c4a-egress0"

func networkLabel(mode string) string {
	if mode == types.NetworkEgress {
		return types.NetworkEgress
	}
	return types.NetworkNone
}

// networkMode is the Docker network for a sandbox's network mode, creating the egress network on
// first use. Anything but egress is no network at all.
func (p *Provider) networkMode(ctx context.Context, mode string) (container.NetworkMode, error) {
	switch mode {
	case "", types.NetworkNone:
		return container.NetworkMode("none"), nil
	case types.NetworkEgressAllowlist:
		return "", fmt.Errorf("%w: egress_allowlist sandboxes get their own network", types.ErrProviderInternal)
	case types.NetworkEgress:
		if err := p.ensureEgressNetwork(ctx); err != nil {
			return "", err
		}
		return container.NetworkMode(EgressNetworkName), nil
	default:
		return "", fmt.Errorf("%w: unknown network mode %q", types.ErrProviderDenied, mode)
	}
}

// ensureEgressNetwork creates the egress bridge network when it is missing: no traffic between
// containers on it (enable_icc=false), and nothing published inbound.
func (p *Provider) ensureEgressNetwork(ctx context.Context) error {
	if _, err := p.cli.NetworkInspect(ctx, EgressNetworkName, network.InspectOptions{}); err == nil {
		return nil
	} else if !errdefs.IsNotFound(err) {
		return fmt.Errorf("%w: inspect egress network: %v", types.ErrProviderUnavailable, err)
	}
	_, err := p.cli.NetworkCreate(ctx, EgressNetworkName, network.CreateOptions{
		Driver: "bridge",
		Options: map[string]string{
			"com.docker.network.bridge.enable_icc":           "false",
			"com.docker.network.bridge.enable_ip_masquerade": "true",
			// A fixed interface name, so scripts/egress-firewall.sh can close the host's INPUT to it.
			"com.docker.network.bridge.name": EgressBridgeName,
		},
		Labels: map[string]string{"c4a.network": types.NetworkEgress},
	})
	if err != nil && !errdefs.IsConflict(err) {
		return fmt.Errorf("%w: create egress network: %v", types.ErrProviderUnavailable, err)
	}
	return nil
}

// execEnv is an exec's extra environment as Docker takes it, sorted for a stable order.
func execEnv(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// WorkspaceVolumeName is a persistent sandbox's workspace volume: a hash of its external id, since
// external ids may hold characters volume names cannot (":"), and a mapping could collide.
func WorkspaceVolumeName(externalID string) string {
	sum := sha256.Sum256([]byte(externalID))
	return "c4a-ws-" + hex.EncodeToString(sum[:])[:32]
}

// ensureWorkspaceVolume creates the sandbox's workspace volume when it is missing (labelled with
// its external id) and returns its name; an existing one is reused, which is the point.
func (p *Provider) ensureWorkspaceVolume(ctx context.Context, externalID string) (string, error) {
	name := WorkspaceVolumeName(externalID)
	if _, err := p.cli.VolumeInspect(ctx, name); err == nil {
		return name, nil
	} else if !errdefs.IsNotFound(err) {
		return "", fmt.Errorf("%w: inspect workspace volume: %v", types.ErrProviderUnavailable, err)
	}
	_, err := p.cli.VolumeCreate(ctx, volume.CreateOptions{
		Name:   name,
		Labels: map[string]string{"c4a.external_id": externalID, "c4a.volume": "workspace"},
	})
	if err != nil && !errdefs.IsConflict(err) {
		return "", fmt.Errorf("%w: create workspace volume: %v", types.ErrProviderUnavailable, err)
	}
	return name, nil
}

// RemoveWorkspaceVolume removes a persistent sandbox's workspace volume (a prune with purge); a
// volume already gone is fine.
func (p *Provider) RemoveWorkspaceVolume(ctx context.Context, externalID string) error {
	err := p.cli.VolumeRemove(ctx, WorkspaceVolumeName(externalID), true)
	if err != nil && !errdefs.IsNotFound(err) {
		return mapDockerErr(err)
	}
	return nil
}

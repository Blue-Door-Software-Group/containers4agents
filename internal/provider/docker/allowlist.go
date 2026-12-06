package docker

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/errdefs"

	"github.com/Blue-Door-Software-Group/containers4agents/internal/provider/types"
)

// egressProxyLabel on an egress_allowlist sandbox names its proxy container.
const egressProxyLabel = "c4a.egress_proxy"

// proxyAlias is the proxy's name on the sandbox's internal network.
const proxyAlias = "c4a-egress-proxy"

func proxyEnv() []string {
	u := "http://" + proxyAlias + ":3128"
	return []string{"HTTP_PROXY=" + u, "HTTPS_PROXY=" + u, "http_proxy=" + u, "https_proxy=" + u, "NO_PROXY=localhost,127.0.0.1", "no_proxy=localhost,127.0.0.1"}
}

// allowlistNetworkName is a sandbox's own internal network.
func allowlistNetworkName(externalID string) string {
	sum := sha256.Sum256([]byte(externalID))
	return "c4a-allow-" + hex.EncodeToString(sum[:8])
}

// allowlistNetwork gives an egress_allowlist sandbox its own internal network (no route out) and
// a proxy on it and on the egress network that lets through only the allowlisted hosts
// (internal/egressproxy). It returns the network's name and the proxy container's id.
func (p *Provider) allowlistNetwork(ctx context.Context, spec types.SandboxSpec) (string, string, error) {
	if p.proxyImage == "" {
		return "", "", fmt.Errorf("%w: egress_allowlist needs C4A_EGRESS_PROXY_IMAGE", types.ErrProviderDenied)
	}
	if len(spec.EgressAllowlist) == 0 {
		return "", "", fmt.Errorf("%w: egress_allowlist needs at least one host", types.ErrProviderDenied)
	}
	if err := p.ensureEgressNetwork(ctx); err != nil {
		return "", "", err
	}
	if err := p.ensureImage(ctx, p.proxyImage); err != nil {
		return "", "", err
	}
	netName := allowlistNetworkName(spec.ExternalID)
	labels := map[string]string{"c4a.external_id": spec.ExternalID, "c4a.network": types.NetworkEgressAllowlist}
	if _, err := p.cli.NetworkCreate(ctx, netName, network.CreateOptions{Driver: "bridge", Internal: true, Labels: labels}); err != nil && !errdefs.IsConflict(err) {
		return "", "", fmt.Errorf("%w: create allowlist network: %v", types.ErrProviderUnavailable, err)
	}
	readOnly, noNewPrivs := true, []string{"no-new-privileges"}
	created, err := p.cli.ContainerCreate(ctx,
		&container.Config{Image: p.proxyImage, Cmd: []string{"egress-proxy"}, Labels: map[string]string{"c4a.proxy_for": spec.ExternalID},
			Env: []string{"C4A_EGRESS_ALLOWLIST=" + strings.Join(spec.EgressAllowlist, ",")}},
		&container.HostConfig{NetworkMode: container.NetworkMode(EgressNetworkName), ReadonlyRootfs: readOnly, SecurityOpt: noNewPrivs, CapDrop: []string{"ALL"},
			Resources: container.Resources{Memory: 64 << 20, NanoCPUs: 250_000_000, PidsLimit: ptr(int64(64))}, RestartPolicy: container.RestartPolicy{Name: "no"}},
		nil, nil, "")
	if err != nil {
		p.removeAllowlistNetwork(ctx, "", netName)
		return "", "", mapDockerErr(err)
	}
	if err := p.cli.NetworkConnect(ctx, netName, created.ID, &network.EndpointSettings{Aliases: []string{proxyAlias}}); err != nil {
		p.removeAllowlistNetwork(ctx, created.ID, netName)
		return "", "", fmt.Errorf("%w: attach proxy: %v", types.ErrProviderUnavailable, err)
	}
	if err := p.cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		p.removeAllowlistNetwork(ctx, created.ID, netName)
		return "", "", mapDockerErr(err)
	}
	return netName, created.ID, nil
}

func ptr[T any](v T) *T { return &v }

// removeAllowlistNetwork removes a sandbox's proxy and its internal network (best effort).
func (p *Provider) removeAllowlistNetwork(ctx context.Context, proxyID, netName string) {
	if proxyID != "" {
		_ = p.cli.ContainerRemove(ctx, proxyID, container.RemoveOptions{Force: true})
	}
	if strings.HasPrefix(netName, "c4a-allow-") {
		_ = p.cli.NetworkRemove(ctx, netName)
	}
}

// proxyOf is an egress_allowlist sandbox's proxy container ("" for other sandboxes).
func (p *Provider) proxyOf(ctx context.Context, providerRef string) string {
	c, err := p.cli.ContainerInspect(ctx, providerRef)
	if err != nil || c.Config == nil {
		return ""
	}
	return c.Config.Labels[egressProxyLabel]
}

// networkOf is a sandbox's network mode.
func (p *Provider) networkOf(ctx context.Context, providerRef string) string {
	c, err := p.cli.ContainerInspect(ctx, providerRef)
	if err != nil || c.HostConfig == nil {
		return ""
	}
	return string(c.HostConfig.NetworkMode)
}

// ensureImageFor pulls a sandbox's image: a request image always (so the registry, with this
// create's login, decides every use), others by the pull policy.
func (p *Provider) ensureImageFor(ctx context.Context, spec types.SandboxSpec) error {
	if !spec.AlwaysPull && spec.RegistryAuth == nil {
		return p.ensureImage(ctx, spec.Image)
	}
	opts := image.PullOptions{}
	if a := spec.RegistryAuth; a != nil {
		raw, err := json.Marshal(registry.AuthConfig{ServerAddress: a.Server, Username: a.Username, Password: a.Password})
		if err != nil {
			return fmt.Errorf("%w: encode registry auth: %v", types.ErrProviderInternal, err)
		}
		opts.RegistryAuth = base64.URLEncoding.EncodeToString(raw)
	}
	reader, err := p.cli.ImagePull(ctx, spec.Image, opts)
	if err != nil {
		return fmt.Errorf("%w: pull %s: %v", types.ErrProviderNotFound, spec.Image, err)
	}
	defer reader.Close()
	_, _ = io.Copy(io.Discard, reader)
	return nil
}

// imageDigest is ref's repo digest, or its image id, when Docker knows it.
func (p *Provider) imageDigest(ctx context.Context, ref string) string {
	img, _, err := p.cli.ImageInspectWithRaw(ctx, ref)
	if err != nil {
		return ""
	}
	if len(img.RepoDigests) > 0 {
		return img.RepoDigests[0]
	}
	return img.ID
}

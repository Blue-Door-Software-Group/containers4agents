package lifecycle

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/Blue-Door-Software-Group/containers4agents/internal/config"
	"github.com/Blue-Door-Software-Group/containers4agents/internal/metadata/repository"
	"github.com/Blue-Door-Software-Group/containers4agents/internal/policy"
	"github.com/Blue-Door-Software-Group/containers4agents/internal/provider/types"
)

// requestConfig is imagesConfig plus request_images on two profiles and three networks.
func requestConfig() config.Config {
	cfg := imagesConfig()
	r := &policy.RequestImagesPolicy{AllowedRefs: []string{"ghcr.io/acme/*", "docker.io/library/node:22"}, Profiles: []string{"small", "large"},
		DefaultProfile: "small", Networks: []string{"none", "egress", "egress_allowlist"}, MaxAllowlistHosts: 2, AllowStopOnly: true, AllowPersistent: true}
	cfg.RequestImages = r
	for _, p := range r.Profiles {
		settings := cfg.Images["runtime"].Settings
		settings.DefaultProfile, settings.DockerImage = p, ""
		if p == "large" {
			settings.ContainerMemoryMaxBytes = 16 << 30
		}
		for _, n := range r.Networks {
			name := policy.RequestImageName(p, n)
			cfg.Images[name] = config.Image{Name: name, Network: n, Settings: settings, Request: true, AllowStopOnly: true, AllowPersistent: true}
		}
	}
	return cfg
}

func TestCreateContainer_RequestImage(t *testing.T) {
	rows := map[string]*repository.Container{}
	var created repository.CreateParams
	var spec types.SandboxSpec
	svc := NewService(memRepo(rows, &created), specProvider{spec: &spec}, requestConfig())
	auth := &types.RegistryAuth{Server: "ghcr.io", Username: "acme-bot", Password: "s3cret"}

	view, err := svc.CreateContainer(context.Background(), CreateOptions{ExternalID: "sf-1", ImageRef: "ghcr.io/acme/dev:2026.12", Profile: "large",
		Network: "egress_allowlist", EgressAllowlist: []string{"github.com", "*.npmjs.org"}, RegistryAuth: auth, Lifecycle: LifecycleStopOnly, Storage: StoragePersistent})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Image != "ghcr.io/acme/dev:2026.12" || !spec.AlwaysPull || spec.RegistryAuth != auth || spec.Network != types.NetworkEgressAllowlist ||
		!reflect.DeepEqual(spec.EgressAllowlist, []string{"github.com", "*.npmjs.org"}) || spec.Runtime.MemoryMaxBytes != 16<<30 || !spec.Persistent {
		t.Fatalf("sandbox spec = %+v", spec)
	}
	if created.ImageName != "req.large.egress_allowlist" || created.ImageRef != "ghcr.io/acme/dev:2026.12" || created.Profile != "large" {
		t.Fatalf("create params = %+v", created)
	}
	if view.ImageRef != "ghcr.io/acme/dev:2026.12" || view.ImageName != "" || view.Network != types.NetworkEgressAllowlist || view.ImageDigest != "ghcr.io/acme/dev@sha256:abc" {
		t.Fatalf("view = %+v", view)
	}

	// Defaults: request_images' default profile and egress.
	if _, err := svc.CreateContainer(context.Background(), CreateOptions{ExternalID: "sf-2", ImageRef: "docker.io/library/node:22"}); err != nil {
		t.Fatal(err)
	}
	if spec.Network != types.NetworkEgress || created.Profile != "small" || spec.RegistryAuth != nil || !spec.AlwaysPull {
		t.Fatalf("defaults: %+v %+v", spec, created)
	}

	// Registered images are unchanged: no forced pull, no ref.
	if _, err := svc.CreateContainer(context.Background(), CreateOptions{ExternalID: "sf-3", Image: "swarm-dev"}); err != nil {
		t.Fatal(err)
	}
	if spec.AlwaysPull || spec.RegistryAuth != nil || created.ImageRef != "" {
		t.Fatalf("registered image: %+v %+v", spec, created)
	}
}

func TestCreateContainer_RequestImageRefusals(t *testing.T) {
	svc := NewService(memRepo(map[string]*repository.Container{}, &repository.CreateParams{}), specProvider{spec: &types.SandboxSpec{}}, requestConfig())
	for name, o := range map[string]CreateOptions{
		"ref not allowed":           {ImageRef: "docker.io/evil/miner:latest"},
		"profile not allowed":       {ImageRef: "ghcr.io/acme/dev:1", Profile: "huge"},
		"network not allowed":       {ImageRef: "ghcr.io/acme/dev:1", Network: "host"},
		"allowlist without hosts":   {ImageRef: "ghcr.io/acme/dev:1", Network: "egress_allowlist"},
		"hosts without allowlist":   {ImageRef: "ghcr.io/acme/dev:1", EgressAllowlist: []string{"github.com"}},
		"too many hosts":            {ImageRef: "ghcr.io/acme/dev:1", Network: "egress_allowlist", EgressAllowlist: []string{"a.com", "b.com", "c.com"}},
		"not a host":                {ImageRef: "ghcr.io/acme/dev:1", Network: "egress_allowlist", EgressAllowlist: []string{"10.0.0.1"}},
		"both image and ref":        {ImageRef: "ghcr.io/acme/dev:1", Image: "runtime"},
		"internal name by image":    {Image: "req.small.egress"},
		"lifecycle not offered yet": {ImageRef: "ghcr.io/acme/dev:1", Lifecycle: "forever"},
	} {
		if _, err := svc.CreateContainer(context.Background(), o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A server without request_images refuses refs.
	cfg := imagesConfig()
	plain := NewService(memRepo(map[string]*repository.Container{}, &repository.CreateParams{}), specProvider{spec: &types.SandboxSpec{}}, cfg)
	if _, err := plain.CreateContainer(context.Background(), CreateOptions{ImageRef: "ghcr.io/acme/dev:1"}); !errors.Is(err, ErrPolicyNotAllowed) {
		t.Fatalf("without request_images: %v", err)
	}
}

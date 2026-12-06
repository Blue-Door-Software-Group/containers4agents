package docker

import (
	"reflect"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"

	"github.com/Blue-Door-Software-Group/containers4agents/internal/provider/types"
)

// A create without the nested options asks Docker for exactly what it did before them: the
// sleep command, the image's user, Docker's default runtime. This pins WhatIff's containers.
func TestContainerConfigUnchangedWithoutNestedOptions(t *testing.T) {
	spec := types.SandboxSpec{ExternalID: "x1", Profile: "prod-strict", ImageVersion: "v1", Image: "runtime:latest", Network: "none",
		Runtime: types.RuntimeOptions{CPUMaxCores: 2, MemoryMaxBytes: 3 << 30, TmpDiskMaxBytes: 2 << 30, PIDsMax: 256, ExecUser: "65534:65534",
			DropAllCapabilities: true, NoNewPrivileges: true}}
	cfg, host := containerConfig(spec, container.NetworkMode("none"), []mount.Mount{})
	wantCmd := []string{"sh", "-lc", "mkdir -p /workspace; chmod 0777 /workspace 2>/dev/null; exec sleep infinity"}
	if !reflect.DeepEqual([]string(cfg.Cmd), wantCmd) || cfg.User != "" || cfg.WorkingDir != "/workspace" {
		t.Fatalf("config: cmd %v user %q", cfg.Cmd, cfg.User)
	}
	wantLabels := map[string]string{"c4a.external_id": "x1", "c4a.profile": "prod-strict", "c4a.image_version": "v1", "c4a.network": "none"}
	if !reflect.DeepEqual(cfg.Labels, wantLabels) || fileScriptUserFromLabels(cfg.Labels) != "" {
		t.Fatalf("labels %v: file scripts must keep running as the container's user", cfg.Labels)
	}
	if host.Init != nil || host.Runtime != "" || host.Privileged || !reflect.DeepEqual([]string(host.CapDrop), []string{"ALL"}) ||
		!reflect.DeepEqual(host.SecurityOpt, []string{"no-new-privileges"}) || *host.Resources.PidsLimit != 256 || host.NetworkMode != "none" {
		t.Fatalf("host config: %+v", host)
	}
}

func TestContainerConfigNestedStartsDockerdUnderSysbox(t *testing.T) {
	spec := types.SandboxSpec{ExternalID: "x2", Image: "shipfriday-nested:dev", Network: "egress",
		Runtime: types.RuntimeOptions{CPUMaxCores: 4, MemoryMaxBytes: 8 << 30, PIDsMax: 4096, ExecUser: "10001:10001",
			DropAllCapabilities: true, NoNewPrivileges: true, Runtime: "sysbox-runc", StartDockerd: true}}
	cfg, host := containerConfig(spec, container.NetworkMode("c4a-egress"), nil)
	if cfg.User != "0" || len(cfg.Cmd) != 3 || cfg.Cmd[1] != "-c" || cfg.Cmd[2] != "mkdir -p /workspace; chmod 0777 /workspace 2>/dev/null; (dockerd >/var/log/c4a-dockerd.log 2>&1 &); exec sleep infinity" {
		t.Fatalf("config: user %q cmd %v", cfg.User, cfg.Cmd)
	}
	if got := fileScriptUserFromLabels(cfg.Labels); got != "10001:10001" {
		t.Fatalf("file scripts in a nested sandbox run as %q, want the exec user (root would own the exec user's $HOME)", got)
	}
	if host.Init == nil || !*host.Init {
		t.Fatal("nested sandboxes need an init to reap nested containers' processes")
	}
	if host.Runtime != "sysbox-runc" || host.Privileged || !reflect.DeepEqual(host.SecurityOpt, []string{"no-new-privileges"}) {
		t.Fatalf("host config: %+v", host)
	}
}

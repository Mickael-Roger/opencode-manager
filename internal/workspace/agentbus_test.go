package workspace

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mickael-menu/opencode-manager/internal/runtime"
)

func TestAgentBusMembership(t *testing.T) {
	cfg := testConfig(t)
	reg := NewRegistry(cfg)
	created, err := reg.Create("API server")
	if err != nil {
		t.Fatal(err)
	}
	ws := Summary{Manifest: created.Manifest, Path: created.Path}
	l := Lifecycle{cfg: cfg, registry: reg, driver: &specRecordingDriver{fakeDriver: &fakeDriver{}}}
	if err := l.SetAgentGroup(t.Context(), ws, "demo"); err == nil {
		t.Fatal("allowed global opt-out")
	}
	l.cfg.AgentBus.Enabled = true
	if err := l.SetAgentGroup(t.Context(), ws, "demo"); err != nil {
		t.Fatal(err)
	}
	manifest, err := LoadManifest(filepath.Join(ws.Path, ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	if !manifest.AgentBus.Enabled || manifest.AgentBus.Group != "demo" {
		t.Fatal(manifest.AgentBus)
	}
	ws.Manifest = manifest
	ws.Manifest.Env["OPENCODE_CONFIG_CONTENT"] = `{"mcp":{"existing":{"enabled":false}},"plugin":["my-plugin"]}`
	_, spec, err := l.provision(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	raw := spec.Env["OPENCODE_CONFIG_CONTENT"]
	if !json.Valid([]byte(raw)) || !strings.Contains(raw, "my-plugin") || !strings.Contains(raw, "existing") || !strings.Contains(raw, "opencode.mjs") || !strings.Contains(raw, "mcp.mjs") {
		t.Fatal(raw)
	}
	member := manifest.busMember()
	if member.ID != "api-server" || spec.Env[busEnv] != member.Key {
		t.Fatal("incorrect bus identity")
	}
	views := map[string]bool{}
	for _, mount := range spec.Mounts {
		if strings.Contains(mount.Source, "agent-bus") {
			if filepath.Base(filepath.Dir(mount.Source)) != member.Key {
				t.Fatalf("unexpected shared mount: %+v", mount)
			}
			views[mount.Target] = mount.ReadOnly
		}
	}
	if len(views) != 2 || !views["/opt/ocm-bus"] || views["/run/ocm-bus"] {
		t.Fatal(views)
	}
	manifest.AgentBus.Group = "new"
	if manifest.busMember().Key == member.Key {
		t.Fatal("group change reused inbox")
	}
	manifest.AgentBus.Group = "demo"
	manifest.CreatedAt = manifest.CreatedAt.Add(time.Minute)
	if manifest.busMember().Key == member.Key {
		t.Fatal("recreated workspace reused inbox")
	}
	l.cfg.AgentBus.Enabled = false
	_, spec, err = l.provision(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Env[busEnv] != "" || strings.Contains(spec.Env["OPENCODE_CONFIG_CONTENT"], "ocm-bus") {
		t.Fatal("bus still enabled")
	}
	l.driver = &driftDriver{fakeDriver: &fakeDriver{}, rc: runtime.ContainerRuntimeConfig{NetworkMode: "bridge", Env: map[string]string{OpenCodePortEnv: spec.Env[OpenCodePortEnv], busEnv: member.Key}}}
	if !l.containerSpecDrift(t.Context(), ws.Manifest, spec) {
		t.Fatal("existing bus container would survive opt-out")
	}
}

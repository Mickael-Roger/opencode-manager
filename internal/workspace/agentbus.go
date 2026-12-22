package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/mickael-menu/opencode-manager/internal/agentbus"
	"github.com/mickael-menu/opencode-manager/internal/config"
	"github.com/mickael-menu/opencode-manager/internal/runtime"
)

const busEnv = "OCM_AGENT_BUS"

// SetAgentGroup only changes a stopped workspace. Its next start reconciles
// mounts and launches all configured harnesses with the new membership.
func (l Lifecycle) SetAgentGroup(ctx context.Context, ws Summary, group string) error {
	if !l.cfg.AgentBus.Enabled || l.isImprovement(ws) {
		return fmt.Errorf("Agent Bus is not enabled for this workspace")
	}
	current, unlock, err := l.beginWorkspaceOperation(ctx, ws)
	if err != nil {
		return err
	}
	defer unlock()
	m := current.Manifest
	if !m.CreatedAt.Equal(ws.Manifest.CreatedAt) {
		return fmt.Errorf("workspace has been replaced")
	}
	status, err := l.driver.ContainerStatus(ctx, m.ContainerName)
	if err != nil {
		return err
	}
	if status != runtime.StatusExited && status != runtime.StatusMissing && status != runtime.StatusCreated {
		return fmt.Errorf("stop the workspace before changing its Agent Bus group")
	}
	m.AgentBus.Group = strings.TrimSpace(group)
	m.AgentBus.Enabled = m.AgentBus.Group != ""
	m.UpdatedAt = time.Now().UTC()
	return SaveManifest(filepath.Join(ws.Path, ManifestFile), m)
}

func (m Manifest) busMember() agentbus.Member {
	id := SafeName(m.Name)
	key := sha256.Sum256([]byte(id + "\x00" + m.CreatedAt.UTC().Format(time.RFC3339Nano) + "\x00" + m.AgentBus.Group))
	return agentbus.Member{
		ID: id, Name: m.Name, Description: m.AgentBus.Description,
		Group: m.AgentBus.Group, Key: fmt.Sprintf("%x", key), Harness: m.EffectiveDefaultRuntime(),
	}
}

func RunAgentBus(root string) error {
	return agentbus.Run(root, func() ([]agentbus.Member, bool, error) {
		cfg, err := config.Load("")
		if err != nil {
			return nil, false, err
		}
		if !cfg.AgentBus.Enabled || cfg.WorkspaceRoot != root {
			return nil, false, nil
		}
		workspaces, err := NewRegistry(cfg).List()
		if err != nil {
			return nil, false, err
		}
		var members []agentbus.Member
		for _, ws := range workspaces {
			if ws.Manifest.AgentBus.Enabled {
				members = append(members, ws.Manifest.busMember())
			}
		}
		return members, true, nil
	})
}

func busMounts(root string, member agentbus.Member, env map[string]string) ([]runtime.Mount, error) {
	const key = "OPENCODE_CONFIG_CONTENT"
	cfg := map[string]any{"$schema": "https://opencode.ai/config.json"}
	if raw := env[key]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil || cfg == nil {
			return nil, fmt.Errorf("Agent Bus requires %s to be a JSON object", key)
		}
	}
	plugins, ok := cfg["plugin"].([]any)
	if !ok && cfg["plugin"] != nil {
		return nil, fmt.Errorf("invalid plugin list in %s", key)
	}
	cfg["plugin"] = append(plugins, "file:///opt/ocm-bus/opencode.mjs")
	servers, ok := cfg["mcp"].(map[string]any)
	if !ok && cfg["mcp"] != nil {
		return nil, fmt.Errorf("invalid mcp servers in %s", key)
	}
	if servers == nil {
		servers = map[string]any{}
	}
	if _, exists := servers["ocm"]; exists {
		return nil, fmt.Errorf("Agent Bus needs the reserved MCP name ocm")
	}
	servers["ocm"] = map[string]any{"type": "local", "command": []string{"node", "/opt/ocm-bus/mcp.mjs"}}
	cfg["mcp"] = servers
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	view, spool, err := agentbus.Prepare(root, member)
	if err != nil {
		return nil, err
	}
	env[key] = string(data)
	env[busEnv] = member.Key
	return []runtime.Mount{{Source: view, Target: "/opt/ocm-bus", ReadOnly: true}, {Source: spool, Target: "/run/ocm-bus"}}, nil
}

package module

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitLabConfigImport(t *testing.T) {
	moduleDir, err := filepath.Abs("../../modules/tools/gitlab")
	if err != nil {
		t.Fatal(err)
	}
	host := t.TempDir()
	workspace := t.TempDir()
	bin := t.TempDir()
	configPath := filepath.Join(".config", "glab-cli", "config.yml")
	hostConfig := "hosts:\n  gitlab.example.com:\n    token: example-token\n"
	if err := os.MkdirAll(filepath.Dir(filepath.Join(host, configPath)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, configPath), []byte(hostConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	// Simulate a CLI that creates a default configuration when invoked.
	fake := "#!/bin/sh\nmkdir -p \"$HOME/.config/glab-cli\"\n[ -f \"$HOME/.config/glab-cli/config.yml\" ] || printf default > \"$HOME/.config/glab-cli/config.yml\"\nprintf 'glab test\\n'\n"
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	resolve := exec.Command("sh", filepath.Join(moduleDir, "resolve"))
	resolve.Env = append(os.Environ(), "HOME="+host, "GLAB_CONFIG_DIR=", "OCM_IMPORT_CONFIG=true")
	output, err := resolve.Output()
	if err != nil {
		t.Fatal(err)
	}
	want := "config_b64=" + base64.StdEncoding.EncodeToString([]byte(hostConfig))
	if strings.TrimSpace(string(output)) != want {
		t.Fatal("resolve did not return the host configuration")
	}
	runInstall := func(encoded string) {
		t.Helper()
		cmd := exec.Command("sh", filepath.Join(moduleDir, "install"))
		cmd.Env = append(os.Environ(), "HOME="+workspace, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "OCM_CONFIG_B64="+encoded)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("install: %v: %s", err, output)
		}
	}
	runInstall(strings.TrimPrefix(want, "config_b64="))
	path := filepath.Join(workspace, configPath)
	data, err := os.ReadFile(path)
	if err != nil || string(data) != hostConfig {
		t.Fatalf("host configuration was not imported: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected config permissions: %v %v", info, err)
	}
	if err := os.WriteFile(path, []byte("workspace changes"), 0o600); err != nil {
		t.Fatal(err)
	}
	runInstall("")
	data, err = os.ReadFile(path)
	if err != nil || string(data) != "workspace changes" {
		t.Fatalf("workspace configuration was not preserved: %v", err)
	}
	runInstall(strings.TrimPrefix(want, "config_b64="))
	data, err = os.ReadFile(path)
	if err != nil || string(data) != hostConfig {
		t.Fatalf("existing configuration was not replaced: %v", err)
	}
}

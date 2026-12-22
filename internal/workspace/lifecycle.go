package workspace

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mickael-menu/opencode-manager/internal/agent"
	"github.com/mickael-menu/opencode-manager/internal/agentbus"
	"github.com/mickael-menu/opencode-manager/internal/config"
	"github.com/mickael-menu/opencode-manager/internal/runtime"
	"github.com/mickael-menu/opencode-manager/internal/termproxy"
)

type Lifecycle struct {
	cfg      config.Config
	registry Registry
	driver   runtime.Driver
	agents   agent.Registry
}

type Status struct {
	Bus       agentbus.Snapshot
	Workspace Summary
	Container string
	Activity  Activity
	Pending   int // sessions currently blocked on a permission prompt
	Error     string
	// CheckPending means the runtime probe was cancelled or timed out, so it
	// provides no new evidence about the workspace's state.
	CheckPending bool
}

type AttachResultMsg struct {
	Err error
	// StillRunning reports whether the container is still up after the attach
	// command returned. Detaching (Ctrl-C) exits the attach client non-zero but
	// leaves opencode running, so this distinguishes a detach from a real
	// failure or a clean exit that stopped the container.
	StillRunning bool
}

type ShellResultMsg struct {
	Err          error
	StillRunning bool
	Completed    bool
}

func NewLifecycle(cfg config.Config) (Lifecycle, error) {
	driver, err := runtime.NewDriver(cfg.Runtime)
	if err != nil {
		return Lifecycle{}, err
	}

	return Lifecycle{cfg: cfg, registry: NewRegistry(cfg), driver: driver, agents: agent.NewRegistry()}, nil
}

// RuntimeAvailable reports whether the configured container runtime (docker or
// podman) is installed and responding. Used by `ocm doctor` for preflight.
func (l Lifecycle) RuntimeAvailable(ctx context.Context) error {
	return l.driver.Available(ctx)
}

func (l Lifecycle) EnsureBaseImage(ctx context.Context) error {
	slog.Debug("ensuring base image is available")
	if err := l.driver.Available(ctx); err != nil {
		return err
	}

	_, err := l.resolveBaseImage(ctx, imageConfigFromConfig(l.cfg))
	return err
}

// resolveBaseImage makes the base image the workspace image will build FROM
// available and returns its reference.
//
// For the published ocm-base image (any tag/digest, see
// config.IsManagedBaseImage) it only pulls: the image already embeds every tool,
// so with no user extras it is used directly, and with extra packages/commands a
// thin overlay is built on top of it (no tool reinstall). For any other (custom)
// base it falls back to building the full base recipe locally, preserving the
// prior behavior for users who point baseImage.name at a different distro.
func (l Lifecycle) resolveBaseImage(ctx context.Context, image ImageConfig) (string, error) {
	return l.resolveBaseImageWithRefresh(ctx, image, false)
}

// resolveBaseImageWithRefresh optionally refreshes the configured base reference
// and rebuilds a managed overlay so a workspace update cannot reuse its old base
// through the local build cache.
func (l Lifecycle) resolveBaseImageWithRefresh(ctx context.Context, image ImageConfig, refresh bool) (string, error) {
	prebuilt := config.IsManagedBaseImage(image.BaseImage)

	if prebuilt {
		if refresh {
			if err := l.driver.PullImage(ctx, image.BaseImage); err != nil {
				return "", err
			}
		} else if err := l.ensurePulled(ctx, image.BaseImage); err != nil {
			return "", err
		}
		if len(image.Packages) == 0 && len(image.Commands) == 0 {
			return image.BaseImage, nil
		}
	}

	managed, err := managedBaseImageName(image)
	if err != nil {
		return "", err
	}
	if err := l.driver.BuildBaseImage(ctx, runtime.BaseBuildSpec{
		ImageName: managed,
		FromImage: image.BaseImage,
		Packages:  image.Packages,
		Commands:  image.Commands,
		Prebuilt:  prebuilt,
		Refresh:   refresh,
	}); err != nil {
		return "", err
	}
	return managed, nil
}

// ensurePulled pulls ref if it is not already present locally. The published
// base image moves under the :latest tag, but pulling on every startup would
// add network latency and break offline use, so a present image is reused; the
// app upgrade flow is what refreshes it.
func (l Lifecycle) ensurePulled(ctx context.Context, ref string) error {
	id, err := l.driver.ImageID(ctx, ref)
	if err != nil {
		return err
	}
	if id != "" {
		slog.Debug("base image already present, skipping pull", "image", ref)
		return nil
	}
	return l.driver.PullImage(ctx, ref)
}

func (l Lifecycle) Statuses(ctx context.Context, workspaces []Summary) []Status {
	statuses := make([]Status, 0, len(workspaces))
	for _, ws := range workspaces {
		if ctx.Err() != nil {
			statuses = append(statuses, Status{Workspace: ws, CheckPending: true})
			continue
		}
		containerStatus, err := l.driver.ContainerStatus(ctx, ws.Manifest.ContainerName)
		status := Status{Workspace: ws, Container: containerStatus}
		if l.cfg.AgentBus.Enabled && ws.Manifest.AgentBus.Enabled && !l.isImprovement(ws) {
			status.Bus = agentbus.Status(l.cfg.WorkspaceRoot, ws.Manifest.busMember())
		}
		if err != nil {
			// CommandContext may return "signal: killed" rather than wrapping
			// the context error when a busy runtime exceeds the probe budget.
			if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				slog.Debug("container status check deferred", "container", ws.Manifest.ContainerName, "error", err)
				statuses = append(statuses, Status{Workspace: ws, CheckPending: true})
				continue
			}
			status.Error = err.Error()
		}
		status.Activity, status.Pending = readWorkspaceActivity(
			ws.Manifest.HomeDir,
			containerStatus == runtime.StatusRunning,
			ws.Manifest.RuntimeEnabled(agent.DeepSeek),
			ws.Manifest.RuntimeEnabled(agent.Claude),
		)
		statuses = append(statuses, status)
	}

	return statuses
}

func (l Lifecycle) EnsureStarted(ctx context.Context, summary Summary) error {
	summary, unlock, err := l.beginWorkspaceOperation(ctx, summary)
	if err != nil {
		return err
	}
	defer unlock()
	return l.ensureStarted(ctx, summary, false)
}

// ensureStarted and its helpers require the caller to hold the workspace lock.
func (l Lifecycle) ensureStarted(ctx context.Context, summary Summary, refreshBase bool) error {
	return l.ensureStartedWithOptions(ctx, summary, refreshBase, false)
}

func (l Lifecycle) ensureStartedWithOptions(ctx context.Context, summary Summary, refreshBase, recreate bool) error {
	name := summary.Manifest.ContainerName
	slog.Info("ensuring workspace is started", "workspace", summary.Manifest.Name, "container", name)

	status, spec, err := l.provisionWithOptions(ctx, summary, refreshBase, recreate)
	if err != nil {
		return err
	}

	if status != runtime.StatusRunning {
		if err := l.driver.StartContainer(ctx, name); err != nil {
			slog.Warn("starting container failed, recreating", "workspace", summary.Manifest.Name, "container", name, "error", err)
			if recreateErr := l.recreateAndStart(ctx, summary, spec); recreateErr != nil {
				return fmt.Errorf("start failed: %w; recreate failed: %v", err, recreateErr)
			}
		}
		if err := l.verifyStarted(ctx, name); err != nil {
			return err
		}
		slog.Info("workspace container started", "workspace", summary.Manifest.Name, "container", name)
	} else {
		slog.Debug("workspace container already running", "workspace", summary.Manifest.Name, "container", name)
	}

	// Converge module state: a freshly (re)created container has lost its
	// writable layer, so reinstall any selected modules. This is a cheap no-op
	// (one marker read) when nothing changed. Explicit updates/recovery must not
	// report success before modules are ready. Normal starts remain best-effort.
	if err := l.reconcile(ctx, summary); err != nil {
		if refreshBase || recreate {
			return fmt.Errorf("reconcile workspace modules: %w", err)
		}
		slog.Warn("module reconcile failed", "workspace", summary.Manifest.Name, "container", name, "error", err)
	}
	if err := l.reconcileDeepSeekProfilesLocked(ctx, summary); err != nil {
		return err
	}

	// Run the one-shot post-create commands the first time this workspace starts,
	// after modules are in place. Best-effort: failures are logged, not fatal.
	if !l.isImprovement(summary) {
		l.runPostCreateHook(ctx, summary)
	}

	return nil
}

const (
	startupGracePeriod  = time.Second
	startupPollInterval = 50 * time.Millisecond
)

// verifyStarted catches entrypoint failures that occur just after the runtime
// accepts start, including failed CA trust-store installation.
func (l Lifecycle) verifyStarted(ctx context.Context, name string) error {
	timer := time.NewTimer(startupGracePeriod)
	defer timer.Stop()
	ticker := time.NewTicker(startupPollInterval)
	defer ticker.Stop()

	for {
		status, err := l.driver.ContainerStatus(ctx, name)
		if err != nil {
			return fmt.Errorf("verify started container: %w", err)
		}
		if status != runtime.StatusRunning {
			return fmt.Errorf("workspace container exited during startup: %s", status)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		case <-ticker.C:
		}
	}
}

func (l Lifecycle) provision(ctx context.Context, summary Summary) (string, runtime.ContainerSpec, error) {
	return l.provisionWithBaseRefresh(ctx, summary, false)
}

func (l Lifecycle) provisionWithBaseRefresh(ctx context.Context, summary Summary, refreshBase bool) (string, runtime.ContainerSpec, error) {
	return l.provisionWithOptions(ctx, summary, refreshBase, false)
}

func (l Lifecycle) provisionWithOptions(ctx context.Context, summary Summary, refreshBase, recreate bool) (string, runtime.ContainerSpec, error) {
	if l.isImprovement(summary) {
		if !l.cfg.SelfImprovement.Enabled {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, fmt.Errorf("self-improvement is disabled")
		}
		if err := seedImprovementAssets(summary.Manifest.HomeDir); err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, err
		}
	}
	if err := l.driver.Available(ctx); err != nil {
		return runtime.StatusUnknown, runtime.ContainerSpec{}, err
	}

	uid, gid, err := currentUserIDs()
	if err != nil {
		return runtime.StatusUnknown, runtime.ContainerSpec{}, err
	}

	manifest := summary.Manifest

	// Ensure the workspace has a persisted OpenCode port. This backfills workspaces
	// created before per-workspace ports existed, but provision runs on every start
	// (including before each module add/remove), so it must persist via a
	// read-modify-write against the on-disk manifest rather than re-saving the
	// possibly-stale in-memory snapshot — otherwise it would clobber modules a prior
	// operation just wrote.
	if manifest.OpenCodePort == 0 {
		port, err := l.ensureOpenCodePort(summary)
		if err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, err
		}
		manifest.OpenCodePort = port
	}
	if manifest.RuntimeEnabled(agent.DeepSeek) && manifest.DeepSeekPort == 0 {
		port, err := l.ensureDeepSeekPort(summary)
		if err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, err
		}
		manifest.DeepSeekPort = port
	}

	if recreate {
		// Recovery must use the existing workspace image, even if its base was
		// pruned. Check it before removing the old container.
		id, err := l.driver.ImageID(ctx, manifest.ImageName)
		if err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, fmt.Errorf("inspect workspace image: %w", err)
		}
		if id == "" {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, fmt.Errorf("workspace image %q is missing; update the workspace image first", manifest.ImageName)
		}
	} else {
		baseImageName, err := l.resolveBaseImageWithRefresh(ctx, manifest.Image, refreshBase)
		if err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, err
		}

		if err := l.driver.BuildImage(ctx, runtime.BuildSpec{
			ImageName: manifest.ImageName,
			BaseImage: baseImageName,
			UID:       uid,
			GID:       gid,
			Refresh:   refreshBase,
		}); err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, err
		}

	}

	// Converge shared host OpenCode configuration into the writable workspace
	// copy before starting the server.
	if err := syncWorkspaceOpenCodeConfig(manifest.HomeDir); err != nil {
		return runtime.StatusUnknown, runtime.ContainerSpec{}, err
	}
	if manifest.RuntimeEnabled(agent.DeepSeek) {
		if err := syncWorkspaceDeepSeekConfig(manifest.HomeDir); err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, err
		}
	}

	mounts, err := openCodeMounts(l.cfg.UseLocalOpenCodeAuth)
	if err != nil {
		return runtime.StatusUnknown, runtime.ContainerSpec{}, err
	}
	extraCAMounts, extraCAFingerprint, err := extraCACertificateMounts(l.cfg.ExtraCACertificates)
	if err != nil {
		return runtime.StatusUnknown, runtime.ContainerSpec{}, err
	}
	mounts = append(mounts, extraCAMounts...)
	// Mount the host module directory read-only so module install/uninstall
	// scripts are runnable inside the container.
	mounts = append(mounts, moduleMounts(l.cfg)...)
	mounts = append(mounts, extraMounts(l.cfg)...)
	// Mounts declared by the modules installed in this workspace only.
	installedMounts, installedMountsFingerprint, err := l.installedModuleMounts(manifest)
	if err != nil {
		return runtime.StatusUnknown, runtime.ContainerSpec{}, err
	}
	mounts = append(mounts, installedMounts...)
	if l.isImprovement(summary) {
		internalMounts, err := l.improvementMounts()
		if err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, err
		}
		for _, mount := range mounts {
			for _, internal := range internalMounts {
				if mount.Target == internal.Target || strings.HasPrefix(internal.Target, strings.TrimRight(mount.Target, "/")+"/") || strings.HasPrefix(mount.Target, internal.Target+"/") {
					return runtime.StatusUnknown, runtime.ContainerSpec{}, fmt.Errorf("mount target %q conflicts with self-improvement mounts", mount.Target)
				}
			}
		}
		mounts = append(mounts, internalMounts...)
	}
	if l.cfg.UseLocalOpenCodeAuth {
		if err := os.MkdirAll(filepath.Join(manifest.HomeDir, ".local", "share", "opencode"), 0o700); err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, fmt.Errorf("create workspace OpenCode data directory: %w", err)
		}
	}
	workspaceEnv, err := l.cfg.ResolveWorkspaceEnv()
	if err != nil {
		return runtime.StatusUnknown, runtime.ContainerSpec{}, err
	}

	// Carry the workspace's manifest env plus the assigned OpenCode port into the
	// container without mutating the persisted env map. The entrypoint binds the
	// server to this port and the attach client connects to it.
	env := make(map[string]string, len(manifest.Env)+len(workspaceEnv)+5)
	for k, v := range manifest.Env {
		env[k] = v
	}
	for k, v := range workspaceEnv {
		env[k] = v
	}
	env[OpenCodePortEnv] = strconv.Itoa(manifest.OpenCodePort)
	delete(env, busEnv)
	if l.cfg.AgentBus.Enabled && manifest.AgentBus.Enabled && !l.isImprovement(summary) {
		bus, err := busMounts(l.cfg.WorkspaceRoot, manifest.busMember(), env)
		if err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, fmt.Errorf("configure agent bus: %w", err)
		}
		mounts = append(mounts, bus...)
	}
	if manifest.RuntimeEnabled(agent.DeepSeek) {
		env[DeepSeekPortEnv] = strconv.Itoa(manifest.DeepSeekPort)
		env["DSH_HOME"] = openCodeHomeDir + "/.config/deepseek"
	}
	env[workspaceEnvKeysEnv] = l.cfg.WorkspaceEnvKeys()
	if extraCAFingerprint != "" {
		env[extraCACertificateFingerprintEnv] = extraCAFingerprint
	}
	if fingerprint := extraMountsFingerprint(l.cfg.ExtraMounts); fingerprint != "" {
		env[extraMountsFingerprintEnv] = fingerprint
	}
	if installedMountsFingerprint != "" {
		env[moduleMountsFingerprintEnv] = installedMountsFingerprint
	}
	if l.isImprovement(summary) {
		privateMounts := make([]config.ExtraMount, 0, len(mounts))
		for _, mount := range mounts {
			privateMounts = append(privateMounts, config.ExtraMount{Source: mount.Source, Target: mount.Target, ReadOnly: mount.ReadOnly})
		}
		env[extraMountsFingerprintEnv] = extraMountsFingerprint(privateMounts)
	}

	spec := runtime.ContainerSpec{
		Name:        manifest.ContainerName,
		ImageName:   manifest.ImageName,
		HomeDir:     manifest.HomeDir,
		UID:         uid,
		GID:         gid,
		Env:         env,
		Mounts:      mounts,
		Command:     openCodeServeCommand(),
		HostNetwork: l.cfg.HostNetwork,
		ExtraArgs:   l.cfg.RuntimeArgs,
	}

	status, err := l.driver.ContainerStatus(ctx, manifest.ContainerName)
	if err != nil {
		return runtime.StatusUnknown, runtime.ContainerSpec{}, err
	}

	// Recreate a container when it no longer matches the desired spec, so the new
	// settings actually take effect:
	//   - a now-outdated image after a base-image refresh, or
	//   - drift in network mode / assigned OpenCode port (e.g. hostNetwork was
	//     toggled, or the workspace was backfilled a unique port). Without this the
	//     container keeps its old namespace and stale/missing OCM_OPENCODE_PORT,
	//     falling back to the shared default 4096 — which collides with other
	//     workspaces under host networking.
	if status != runtime.StatusMissing {
		stale, serr := l.containerImageStale(ctx, manifest)
		if serr != nil {
			stale = false
		}
		if recreate || refreshBase || stale || l.containerSpecDrift(ctx, manifest, spec) {
			reason := "config drift"
			if recreate {
				reason = "explicit recovery"
			} else if refreshBase {
				reason = "base image update"
			} else if stale {
				reason = "stale image"
			}
			slog.Warn("recreating workspace container", "workspace", manifest.Name, "container", manifest.ContainerName, "reason", reason)
			if err := l.driver.RemoveContainer(ctx, manifest.ContainerName); err != nil {
				return runtime.StatusUnknown, runtime.ContainerSpec{}, err
			}
			status = runtime.StatusMissing
		}
	}

	if status == runtime.StatusMissing {
		slog.Info("creating workspace container", "workspace", manifest.Name, "container", manifest.ContainerName, "image", manifest.ImageName)
		if err := l.driver.CreateContainer(ctx, spec); err != nil {
			return runtime.StatusUnknown, runtime.ContainerSpec{}, err
		}
		status = runtime.StatusCreated
	}

	return status, spec, nil
}

// ensureOpenCodePort returns the workspace's persisted OpenCode port, allocating
// and persisting one when it is missing. It reads the manifest fresh from disk so
// it neither reallocates a port already assigned nor overwrites other manifest
// fields (e.g. modules) that the in-memory snapshot may not yet reflect. When no
// manifest is persisted yet it falls back to persisting the snapshot with a fresh
// port so the file exists for subsequent read-modify-write updates.
func (l Lifecycle) ensureOpenCodePort(summary Summary) (int, error) {
	path := filepath.Join(summary.Path, ManifestFile)

	onDisk, err := LoadManifest(path)
	if err != nil {
		manifest := summary.Manifest
		port, perr := l.registry.AllocateOpenCodePort()
		if perr != nil {
			return 0, perr
		}
		manifest.OpenCodePort = port
		if serr := SaveManifest(path, manifest); serr != nil {
			return 0, serr
		}
		slog.Info("assigned OpenCode port to workspace", "workspace", manifest.Name, "port", port)
		return port, nil
	}

	if onDisk.OpenCodePort != 0 {
		return onDisk.OpenCodePort, nil
	}

	port, err := l.registry.AllocateOpenCodePort()
	if err != nil {
		return 0, err
	}
	onDisk.OpenCodePort = port
	if err := SaveManifest(path, onDisk); err != nil {
		return 0, err
	}
	slog.Info("assigned OpenCode port to workspace", "workspace", onDisk.Name, "port", port)
	return port, nil
}

func (l Lifecycle) ensureDeepSeekPort(summary Summary) (int, error) {
	path := filepath.Join(summary.Path, ManifestFile)
	onDisk, err := LoadManifest(path)
	if err != nil {
		return 0, fmt.Errorf("load workspace manifest for DeepSeek port: %w", err)
	}
	if onDisk.DeepSeekPort != 0 {
		return onDisk.DeepSeekPort, nil
	}
	port, err := l.registry.allocateRuntimePort(onDisk.OpenCodePort)
	if err != nil {
		return 0, err
	}
	onDisk.DeepSeekPort = port
	if err := SaveManifest(path, onDisk); err != nil {
		return 0, err
	}
	slog.Info("assigned DeepSeek port to workspace", "workspace", onDisk.Name, "port", port)
	return port, nil
}

// openCodeHomeDir is the workspace user's home directory inside the container.
const openCodeHomeDir = "/home/debian"

// openCodeConfigDir is where OpenCode reads its global configuration inside the
// container.
const openCodeConfigDir = openCodeHomeDir + "/.config/opencode"

const openCodeAuthRelPath = ".local/share/opencode/auth.json"

const (
	extraCACertificateFingerprintEnv = "OCM_EXTRA_CA_CERTIFICATE_SHA256"
	extraMountsFingerprintEnv        = "OCM_EXTRA_MOUNTS_SHA256"
	moduleMountsFingerprintEnv       = "OCM_MODULE_MOUNTS_SHA256"
	workspaceEnvKeysEnv              = "OCM_WORKSPACE_ENV_KEYS"
)

func extraMounts(cfg config.Config) []runtime.Mount {
	mounts := make([]runtime.Mount, 0, len(cfg.ExtraMounts))
	for _, mount := range cfg.ExtraMounts {
		mounts = append(mounts, runtime.Mount{Source: mount.Source, Target: mount.Target, ReadOnly: mount.ReadOnly})
	}
	return mounts
}

func extraMountsFingerprint(mounts []config.ExtraMount) string {
	if len(mounts) == 0 {
		return ""
	}
	data, err := json.Marshal(mounts)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// extraCACertificateMounts returns mounts and a combined fingerprint for all
// optional host CA certificates. Any list or content change recreates containers.
func extraCACertificateMounts(paths []string) ([]runtime.Mount, string, error) {
	if len(paths) == 0 {
		return nil, "", nil
	}

	mounts := make([]runtime.Mount, 0, len(paths))
	hash := sha256.New()
	for index, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, "", fmt.Errorf("check extra CA certificate %q: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return nil, "", fmt.Errorf("extra CA certificate %q must be a regular file", path)
		}
		if err := config.ValidateCACertificate(path); err != nil {
			return nil, "", err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, "", fmt.Errorf("read extra CA certificate %q: %w", path, err)
		}
		fmt.Fprintf(hash, "%d:%s\x00", index, path)
		hash.Write(data)
		mounts = append(mounts, runtime.Mount{Source: path, Target: fmt.Sprintf("/run/opencode-manager-extra-ca-%d.crt", index), ReadOnly: true})
	}

	return mounts, fmt.Sprintf("%x", hash.Sum(nil)), nil
}

// openCodeMounts returns optional OpenCode-related mounts. Shared configuration
// is copied into the workspace home rather than mounted, so it remains writable.
func openCodeMounts(useLocalAuth bool) ([]runtime.Mount, error) {
	mounts := make([]runtime.Mount, 0, 1)
	if useLocalAuth {
		source, err := localOpenCodeAuthPath()
		if err != nil {
			return nil, err
		}
		if err := validateOpenCodeAuthFile(source); err != nil {
			return nil, err
		}
		mounts = append(mounts, runtime.Mount{
			Source:   source,
			Target:   openCodeHomeDir + "/" + openCodeAuthRelPath,
			ReadOnly: false,
		})
	}

	return mounts, nil
}

func localOpenCodeAuthPath() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find user home directory: %w", err)
	}

	return filepath.Join(homeDir, openCodeAuthRelPath), nil
}

func validateOpenCodeAuthFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("local OpenCode auth file %q is required when useLocalOpenCodeAuth is true", path)
		}
		return fmt.Errorf("check local OpenCode auth file %q: %w", path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("local OpenCode auth path %q is a directory", path)
	}

	return nil
}

func (l Lifecycle) recreateAndStart(ctx context.Context, summary Summary, spec runtime.ContainerSpec) error {
	if err := l.driver.RemoveContainer(ctx, summary.Manifest.ContainerName); err != nil {
		return err
	}
	if err := l.driver.CreateContainer(ctx, spec); err != nil {
		return err
	}
	return l.driver.StartContainer(ctx, summary.Manifest.ContainerName)
}

func (l Lifecycle) Stop(ctx context.Context, summary Summary) error {
	summary, unlock, err := l.beginWorkspaceOperation(ctx, summary)
	if err != nil {
		return err
	}
	defer unlock()
	name := summary.Manifest.ContainerName
	slog.Info("stopping workspace", "workspace", summary.Manifest.Name, "container", name)

	status, err := l.driver.ContainerStatus(ctx, name)
	if err != nil {
		return err
	}
	if status == runtime.StatusMissing {
		return fmt.Errorf("container %s does not exist", name)
	}
	if status != runtime.StatusRunning {
		slog.Debug("workspace container not running, nothing to stop", "workspace", summary.Manifest.Name, "container", name, "status", status)
		return nil
	}

	return l.driver.StopContainer(ctx, name)
}

// RecreateContainer removes the workspace container and starts a fresh one from
// the current workspace image, keeping the workspace itself. The host-mounted
// home survives, and module reconciliation restores tools installed into the
// disposable container layer. It is the recovery path for a container left in a
// broken state, e.g. after an interrupted update.
func (l Lifecycle) RecreateContainer(ctx context.Context, summary Summary) error {
	summary, unlock, err := l.beginWorkspaceOperation(ctx, summary)
	if err != nil {
		return err
	}
	defer unlock()
	slog.Info("recreating workspace container", "workspace", summary.Manifest.Name, "container", summary.Manifest.ContainerName)
	if err := l.ensureStartedWithOptions(ctx, summary, false, true); err != nil {
		return fmt.Errorf("start recreated workspace container: %w", err)
	}
	return nil
}

// UpdateWorkspaceImage refreshes a workspace's configured base image, rebuilds
// its workspace image without cache, and replaces its container. The host-mounted
// home remains intact, and module reconciliation restores tools that modules
// install into the disposable container layer.
func (l Lifecycle) UpdateWorkspaceImage(ctx context.Context, summary Summary) error {
	summary, unlock, err := l.beginWorkspaceOperation(ctx, summary)
	if err != nil {
		return err
	}
	defer unlock()
	// A workspace records the image definition it was created with so normal
	// starts remain stable. An explicit update intentionally opts into the current
	// global definition, allowing config.yaml to move an old workspace to a newer
	// published base tag.
	manifest := summary.Manifest
	manifest.Image = imageConfigFromConfig(l.cfg)
	manifest.UpdatedAt = time.Now().UTC()
	if err := SaveManifest(filepath.Join(summary.Path, ManifestFile), manifest); err != nil {
		return fmt.Errorf("save updated workspace image configuration: %w", err)
	}
	summary.Manifest = manifest

	slog.Info("updating workspace base image", "workspace", summary.Manifest.Name, "baseImage", summary.Manifest.Image.BaseImage)
	if err := l.ensureStarted(ctx, summary, true); err != nil {
		return fmt.Errorf("update workspace base image: %w", err)
	}
	slog.Info("workspace base image updated", "workspace", summary.Manifest.Name, "baseImage", summary.Manifest.Image.BaseImage)
	return nil
}

// OpenCodeVersion returns the OpenCode version installed in the workspace's
// running container, as reported by `opencode --version`.
func (l Lifecycle) OpenCodeVersion(ctx context.Context, summary Summary) (string, error) {
	return l.openCodeVersion(ctx, summary.Manifest.ContainerName)
}

// openCodeVersion returns the OpenCode version installed in the running
// container, as reported by `opencode --version`.
func (l Lifecycle) openCodeVersion(ctx context.Context, containerName string) (string, error) {
	output, err := l.driver.ExecOutput(ctx, containerName, []string{"opencode", "--version"})
	if err != nil {
		return "", fmt.Errorf("read OpenCode version: %w", err)
	}

	version := strings.TrimSpace(string(output))
	if i := strings.IndexByte(version, '\n'); i >= 0 {
		version = strings.TrimSpace(version[:i])
	}
	if version == "" {
		return "unknown", nil
	}

	return version, nil
}

func (l Lifecycle) Delete(ctx context.Context, summary Summary) error {
	summary, unlock, err := l.beginWorkspaceOperation(ctx, summary)
	if err != nil {
		return err
	}
	defer unlock()
	slog.Info("deleting workspace", "workspace", summary.Manifest.Name, "container", summary.Manifest.ContainerName, "image", summary.Manifest.ImageName)

	// Run the pre-delete commands while the workspace still exists. Best-effort:
	// failures are logged and never block the deletion that follows.
	l.runPreDeleteHook(ctx, summary)

	if err := l.driver.RemoveContainer(ctx, summary.Manifest.ContainerName); err != nil {
		return err
	}
	if err := l.driver.RemoveImage(ctx, summary.Manifest.ImageName); err != nil {
		return err
	}
	if err := l.registry.Delete(summary); err != nil {
		return err
	}

	slog.Info("workspace deleted", "workspace", summary.Manifest.Name)
	return nil
}

func (l Lifecycle) AttachCommand(ctx context.Context, summary Summary) (*exec.Cmd, error) {
	return l.AttachRuntimeCommand(ctx, summary, summary.Manifest.EffectiveDefaultRuntime())
}

func (l Lifecycle) AttachRuntimeCommand(ctx context.Context, summary Summary, runtimeName string) (*exec.Cmd, error) {
	if !summary.Manifest.RuntimeEnabled(runtimeName) {
		return nil, fmt.Errorf("agent runtime %q is not enabled for workspace %q", runtimeName, summary.Manifest.Name)
	}
	provider, err := l.agents.Get(runtimeName)
	if err != nil {
		return nil, err
	}
	slog.Info("attaching to workspace runtime", "workspace", summary.Manifest.Name, "runtime", runtimeName, "container", summary.Manifest.ContainerName)
	if err := l.ensureCurrentRunning(ctx, summary); err != nil {
		return nil, err
	}

	args, err := provider.AttachCommand()
	if err != nil {
		return nil, err
	}
	return l.driver.ExecCommand(summary.Manifest.ContainerName, args), nil
}

// ensureCurrentRunning converges the workspace before we exec into it so changes
// to global workspace settings, including host environment references, apply on
// the normal attach path.
func (l Lifecycle) ensureCurrentRunning(ctx context.Context, summary Summary) error {
	return l.EnsureStarted(ctx, summary)
}

// containerImageStale reports whether the container was created from a different
// image than the one currently tagged for the workspace, meaning it should be
// recreated. Missing IDs are treated as not stale to avoid spurious recreation.
func (l Lifecycle) containerImageStale(ctx context.Context, manifest Manifest) (bool, error) {
	containerImage, err := l.driver.ContainerImageID(ctx, manifest.ContainerName)
	if err != nil {
		return false, err
	}
	currentImage, err := l.driver.ImageID(ctx, manifest.ImageName)
	if err != nil {
		return false, err
	}
	if containerImage == "" || currentImage == "" {
		return false, nil
	}

	stale := containerImage != currentImage
	if stale {
		slog.Debug("container image differs from current workspace image", "workspace", manifest.Name, "containerImage", containerImage, "currentImage", currentImage)
	}
	return stale, nil
}

// containerSpecDrift reports whether the existing container's runtime config no
// longer matches the desired spec in ways that require recreation: a changed
// network namespace (config.HostNetwork toggled), a stale/missing assigned
// OpenCode port, or a changed extra CA certificate. A failed inspect returns
// false so a transient error never churns containers.
func (l Lifecycle) containerSpecDrift(ctx context.Context, manifest Manifest, spec runtime.ContainerSpec) bool {
	rc, err := l.driver.ContainerRuntimeConfig(ctx, manifest.ContainerName)
	if err != nil {
		return false
	}

	if (rc.NetworkMode == "host") != spec.HostNetwork {
		slog.Debug("container network mode differs from desired", "workspace", manifest.Name, "container", manifest.ContainerName, "have", rc.NetworkMode, "wantHost", spec.HostNetwork)
		return true
	}

	want := strconv.Itoa(manifest.OpenCodePort)
	if rc.Env[OpenCodePortEnv] != want {
		slog.Debug("container OpenCode port differs from desired", "workspace", manifest.Name, "container", manifest.ContainerName, "have", rc.Env[OpenCodePortEnv], "want", want)
		return true
	}

	wantDeepSeekPort := ""
	if manifest.RuntimeEnabled(agent.DeepSeek) {
		wantDeepSeekPort = strconv.Itoa(manifest.DeepSeekPort)
	}
	if rc.Env[DeepSeekPortEnv] != wantDeepSeekPort {
		slog.Debug("container DeepSeek port differs from desired", "workspace", manifest.Name, "container", manifest.ContainerName, "have", rc.Env[DeepSeekPortEnv], "want", wantDeepSeekPort)
		return true
	}

	if rc.Env[busEnv] != spec.Env[busEnv] {
		return true
	}
	if rc.Env[extraCACertificateFingerprintEnv] != spec.Env[extraCACertificateFingerprintEnv] {
		slog.Debug("container extra CA certificate differs from desired", "workspace", manifest.Name, "container", manifest.ContainerName)
		return true
	}

	if rc.Env[extraMountsFingerprintEnv] != spec.Env[extraMountsFingerprintEnv] {
		slog.Debug("container extra mounts differ from desired", "workspace", manifest.Name, "container", manifest.ContainerName)
		return true
	}

	if rc.Env[moduleMountsFingerprintEnv] != spec.Env[moduleMountsFingerprintEnv] {
		slog.Debug("container module mounts differ from desired", "workspace", manifest.Name, "container", manifest.ContainerName)
		return true
	}

	if rc.Env[workspaceEnvKeysEnv] != spec.Env[workspaceEnvKeysEnv] {
		slog.Debug("container workspace environment keys differ from desired", "workspace", manifest.Name, "container", manifest.ContainerName)
		return true
	}
	for key := range l.cfg.WorkspaceEnv {
		if rc.Env[key] != spec.Env[key] {
			slog.Debug("container workspace environment differs from desired", "workspace", manifest.Name, "container", manifest.ContainerName, "key", key)
			return true
		}
	}

	return false
}

func (l Lifecycle) Attach(ctx context.Context, summary Summary) (tea.Cmd, error) {
	return l.AttachRuntime(ctx, summary, summary.Manifest.EffectiveDefaultRuntime())
}

func (l Lifecycle) AttachRuntime(ctx context.Context, summary Summary, runtimeName string) (tea.Cmd, error) {
	cmd, err := l.AttachRuntimeCommand(ctx, summary, runtimeName)
	if err != nil {
		return nil, err
	}

	done := func(execErr error) tea.Msg {
		// Use a fresh context: the caller's ctx is already cancelled by the time
		// the attached process exits.
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		status, _ := l.driver.ContainerStatus(bg, summary.Manifest.ContainerName)
		return AttachResultMsg{Err: execErr, StillRunning: status == runtime.StatusRunning}
	}
	if runtimeName == agent.Claude && !l.isImprovement(summary) {
		return tea.Exec(ClaudeAttachProcess(summary.Manifest.ContainerName, cmd), done), nil
	}
	return tea.ExecProcess(cmd, done), nil
}

// claudeTerminalModes holds, per container, the terminal modes its detached
// Claude Code session expects, so a reattach restores them.
var claudeTerminalModes sync.Map

// ClaudeAttachProcess relays a Claude Code attach command through termproxy.
// Claude switches capable terminals to the kitty keyboard protocol, where the
// detach key no longer reaches dtach as the byte it matches; the relay restores
// it, turns the keyboard modes off after a detach so the dashboard keeps
// working, and turns them back on when the user reattaches.
func ClaudeAttachProcess(container string, cmd *exec.Cmd) *termproxy.Command {
	modes, _ := claudeTerminalModes.LoadOrStore(container, &termproxy.Modes{})
	return termproxy.New(cmd, agent.ClaudeDetachKey, modes.(*termproxy.Modes))
}

// ShellCommand ensures the workspace container is running and returns a command
// that opens an interactive shell inside it.
func (l Lifecycle) ShellCommand(ctx context.Context, summary Summary) (*exec.Cmd, error) {
	slog.Info("opening shell in workspace", "workspace", summary.Manifest.Name, "container", summary.Manifest.ContainerName)
	if err := l.EnsureStarted(ctx, summary); err != nil {
		return nil, err
	}

	return l.driver.ExecCommand(summary.Manifest.ContainerName, []string{"/bin/bash"}), nil
}

// ExecCommand ensures the workspace container is running and returns a command
// that runs argv inside it as the workspace user, wired to a TTY. The caller is
// responsible for attaching stdio and running it. Used by `ocm workspaces exec`.
func (l Lifecycle) ExecCommand(ctx context.Context, summary Summary, argv []string) (*exec.Cmd, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("exec requires a command")
	}
	slog.Info("exec in workspace", "workspace", summary.Manifest.Name, "container", summary.Manifest.ContainerName, "argv", argv)
	if err := l.EnsureStarted(ctx, summary); err != nil {
		return nil, err
	}
	return l.driver.ExecCommand(summary.Manifest.ContainerName, argv), nil
}

// RunCommand ensures the workspace container is running and returns a command
// that runs OpenCode non-interactively against the given prompt, inside the
// workspace project directory. It is the headless counterpart to AttachCommand:
// the agent executes one turn and exits, printing its result, which makes
// workspaces usable from scripts, CI, and pipelines. Used by `ocm workspaces run`.
func (l Lifecycle) RunCommand(ctx context.Context, summary Summary, prompt string) (*exec.Cmd, error) {
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("run requires a non-empty prompt")
	}
	slog.Info("headless run in workspace", "workspace", summary.Manifest.Name, "container", summary.Manifest.ContainerName)
	provider, err := l.agents.Get(summary.Manifest.EffectiveDefaultRuntime())
	if err != nil {
		return nil, err
	}
	argv, err := provider.RunCommand(prompt)
	if err != nil {
		return nil, err
	}
	if err := l.EnsureStarted(ctx, summary); err != nil {
		return nil, err
	}
	return l.driver.ExecCommand(summary.Manifest.ContainerName, argv), nil
}

func (l Lifecycle) Shell(ctx context.Context, summary Summary) (tea.Cmd, error) {
	markerName, err := shellMarkerName()
	if err != nil {
		return nil, err
	}
	markerPath := filepath.Join(summary.Manifest.HomeDir, markerName)
	rcName := strings.TrimSuffix(markerName, ".done") + ".rc"
	rcPath := filepath.Join(summary.Manifest.HomeDir, rcName)
	markerContainerPath := openCodeHomeDir + "/" + markerName
	if err := writeShellRC(rcPath, markerContainerPath); err != nil {
		return nil, err
	}
	cmd, err := l.shellCommand(ctx, summary, openCodeHomeDir+"/"+rcName)
	if err != nil {
		_ = os.Remove(rcPath)
		return nil, err
	}

	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		completed := consumeShellMarker(markerPath)
		_ = os.Remove(rcPath)
		// Use a fresh context: the caller's ctx is already cancelled by the time
		// the interactive shell exits.
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		status, _ := l.driver.ContainerStatus(bg, summary.Manifest.ContainerName)
		return ShellResultMsg{Err: err, StillRunning: status == runtime.StatusRunning, Completed: completed}
	}), nil
}

func shellMarkerName() (string, error) {
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		return "", fmt.Errorf("generate shell completion marker: %w", err)
	}
	return ".ocm-shell-" + hex.EncodeToString(token) + ".done", nil
}

func (l Lifecycle) shellCommand(ctx context.Context, summary Summary, rcPath string) (*exec.Cmd, error) {
	if rcPath == "" {
		return l.ShellCommand(ctx, summary)
	}

	slog.Info("opening shell in workspace", "workspace", summary.Manifest.Name, "container", summary.Manifest.ContainerName)
	if err := l.EnsureStarted(ctx, summary); err != nil {
		return nil, err
	}
	return l.driver.ExecCommand(summary.Manifest.ContainerName, shellCommandArgs(rcPath)), nil
}

func writeShellRC(rcPath, markerPath string) error {
	content := fmt.Sprintf("if [ -f \"$HOME/.bashrc\" ] && ! . \"$HOME/.bashrc\"; then exit 1; fi\n: > %q\n", markerPath)
	if err := os.WriteFile(rcPath, []byte(content), 0o600); err != nil {
		return fmt.Errorf("write shell startup file: %w", err)
	}
	return nil
}

func shellCommandArgs(rcPath string) []string {
	return []string{"/bin/bash", "--rcfile", rcPath, "-i"}
}

func consumeShellMarker(markerPath string) bool {
	_, err := os.Stat(markerPath)
	if err != nil {
		return false
	}
	_ = os.Remove(markerPath)
	return true
}

// openCodeServeCommand is the container's main process: the supervisor
// entrypoint, which sources the per-workspace ~/.env and then runs a persistent,
// headless OpenCode server. The server keeps the container alive, runs the agent
// (so work continues while no client is attached), and loads the status-reporter
// plugin so the dashboard reflects activity server-side. The server binds the
// workspace's assigned loopback port (manifest.OpenCodePort, passed in as
// OCM_OPENCODE_PORT); the port is unique per workspace so the servers do not
// collide when config.HostNetwork makes containers share the host loopback.
// Sourcing ~/.env lets module-provided environment variables reach the server
// and the tools it spawns; bouncing only the server child reloads them without
// recreating the container.
func openCodeServeCommand() []string {
	return []string{runtime.EntrypointPath}
}

// openCodeSessionCommand runs a TUI client that attaches to the container's
// OpenCode server over HTTP. Because the client is a separate process from the
// server, Ctrl-C exits only the client and the server keeps running in the
// background; re-attaching reconnects to the same live session. The client draws
// directly to the real terminal, so there is no multiplexer or nested-terminal
// issue. The wrapper script waits for the server and picks --continue when a
// session already exists.
func openCodeSessionCommand() []string {
	provider, _ := agent.NewRegistry().Get(agent.OpenCode)
	args, _ := provider.AttachCommand()
	return args
}

// TokenUsage combines OpenCode and Claude Code usage reported by tokscale with
// DSH usage observed by the bundled dsh-tui client.
type TokenUsage struct {
	TotalTokens int64
	TotalCost   float64
	TotalMsgs   int
	// TotalInput, TotalOutput, and TotalCacheRead break the all-time token count
	// into the input (prompt), output (completion), and cache-read totals shown in
	// the dashboard column (I/O/C).
	TotalInput     int64
	TotalOutput    int64
	TotalCacheRead int64
	TodayTokens    int64
	TodayCost      float64
	TodayMsgs      int
}

type tokscaleEntry struct {
	Input        int64   `json:"input"`
	Output       int64   `json:"output"`
	CacheRead    int64   `json:"cacheRead"`
	CacheWrite   int64   `json:"cacheWrite"`
	Reasoning    int64   `json:"reasoning"`
	MessageCount int     `json:"messageCount"`
	Cost         float64 `json:"cost"`
}

type tokscaleReport struct {
	Entries []tokscaleEntry `json:"entries"`
}

type tokscaleAggregate struct {
	tokens    int64
	cost      float64
	msgs      int
	input     int64
	output    int64
	cacheRead int64
}

// TokenUsage runs tokscale inside the workspace container to summarize OpenCode
// and Claude Code token usage, both all-time and for the current day. The container must be
// running.
func (l Lifecycle) TokenUsage(ctx context.Context, summary Summary) (TokenUsage, error) {
	containerName := summary.Manifest.ContainerName

	total, err := l.runTokscale(ctx, containerName, nil)
	if err != nil {
		return TokenUsage{}, err
	}

	today, err := l.runTokscale(ctx, containerName, []string{"--today"})
	if err != nil {
		return TokenUsage{}, err
	}

	dshTokens, dshMessages := readDeepSeekUsage(summary.Manifest.HomeDir)
	return TokenUsage{
		TotalTokens:    total.tokens + dshTokens,
		TotalCost:      total.cost,
		TotalMsgs:      total.msgs + dshMessages,
		TotalInput:     total.input,
		TotalOutput:    total.output,
		TotalCacheRead: total.cacheRead,
		TodayTokens:    today.tokens,
		TodayCost:      today.cost,
		TodayMsgs:      today.msgs,
	}, nil
}

// SessionMessages returns the message JSON for the most recently updated
// OpenCode session. The server only listens on the container loopback address,
// so the HTTP requests must run inside the workspace container.
func (l Lifecycle) SessionMessages(ctx context.Context, summary Summary) ([]byte, error) {
	port := summary.Manifest.OpenCodePort
	if port == 0 {
		return nil, fmt.Errorf("workspace %q has no OpenCode server port", summary.Manifest.Name)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	sessionsJSON, err := l.driver.ExecOutput(ctx, summary.Manifest.ContainerName, []string{"curl", "--fail", "--silent", "--show-error", baseURL + "/session"})
	if err != nil {
		return nil, fmt.Errorf("list OpenCode sessions: %w", err)
	}

	var sessions []struct {
		ID   string `json:"id"`
		Time struct {
			Updated int64 `json:"updated"`
		} `json:"time"`
	}
	if err := json.Unmarshal(sessionsJSON, &sessions); err != nil {
		return nil, fmt.Errorf("decode OpenCode sessions: %w", err)
	}
	if len(sessions) == 0 {
		return []byte("[]"), nil
	}
	latest := sessions[0]
	for _, session := range sessions[1:] {
		if session.Time.Updated > latest.Time.Updated {
			latest = session
		}
	}
	if latest.ID == "" {
		return nil, fmt.Errorf("latest OpenCode session has no ID")
	}

	messagesURL := baseURL + "/session/" + url.PathEscape(latest.ID) + "/message"
	messages, err := l.driver.ExecOutput(ctx, summary.Manifest.ContainerName, []string{"curl", "--fail", "--silent", "--show-error", messagesURL})
	if err != nil {
		return nil, fmt.Errorf("list OpenCode session messages: %w", err)
	}
	return messages, nil
}

// SessionEvents opens the OpenCode server's event stream from inside the
// container. Callers cancel ctx to close the stream.
func (l Lifecycle) SessionEvents(ctx context.Context, summary Summary) (*exec.Cmd, error) {
	if summary.Manifest.OpenCodePort == 0 {
		return nil, fmt.Errorf("workspace %q has no OpenCode server port", summary.Manifest.Name)
	}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/event", summary.Manifest.OpenCodePort)
	return l.driver.ExecStreamCommand(ctx, summary.Manifest.ContainerName, []string{"curl", "--no-buffer", "--fail", "--silent", "--show-error", endpoint}), nil
}

// tokscaleClients lists the agents whose local session data tokscale sums for a
// workspace: OpenCode's database and Claude Code's ~/.claude/projects
// transcripts. A workspace may have used either agent, so both always count.
const tokscaleClients = "opencode,claude"

func (l Lifecycle) runTokscale(ctx context.Context, containerName string, extra []string) (tokscaleAggregate, error) {
	args := append([]string{"tokscale", "--json", "--client", tokscaleClients}, extra...)
	output, err := l.driver.ExecOutput(ctx, containerName, args)
	if err != nil {
		return tokscaleAggregate{}, err
	}

	var report tokscaleReport
	if err := json.Unmarshal(output, &report); err != nil {
		return tokscaleAggregate{}, fmt.Errorf("parse tokscale output: %w", err)
	}

	var agg tokscaleAggregate
	for _, entry := range report.Entries {
		agg.tokens += entry.Input + entry.Output + entry.CacheRead + entry.CacheWrite + entry.Reasoning
		agg.cost += entry.Cost
		agg.msgs += entry.MessageCount
		agg.input += entry.Input
		agg.output += entry.Output
		agg.cacheRead += entry.CacheRead
	}

	return agg, nil
}

func imageConfigFromConfig(cfg config.Config) ImageConfig {
	return ImageConfig{
		BaseImage: cfg.BaseImage.Name,
		Packages:  append([]string(nil), cfg.BaseImage.Packages...),
		Commands:  append([]string(nil), cfg.BaseImage.Commands...),
	}
}

// baseImageRevision is bumped whenever the managed base image's build recipe
// changes (independently of the user's baseImage config) so existing cached base
// images are invalidated and rebuilt. Bump this when editing the base
// Containerfile (e.g. adding packages, the attach wrapper, or the OpenCode
// install method).
//
// Revision 7: added the supervisor entrypoint (sources ~/.env, reloadable
// server), passwordless sudo for the sudo group, and the interactive-shell env
// hook, for the module system.
//
// Revision 8: added the openssh-client package so SSH remotes (e.g. ssh-style
// git clone URLs) work without a per-module install.
//
// Revision 9: grant passwordless sudo to ALL users instead of the sudo group.
// The server/install processes run under a numeric --user UID:GID, which loads
// no supplementary groups, so a %sudo group rule never matched the live process
// (sudo prompted for a password); a user-agnostic rule works regardless of the
// process's group set.
//
// Revision 10: put /home/debian/.local/bin on the default PATH so per-user
// installs (pip --user, pipx, uv tool, curl|sh installers) are visible to the
// OpenCode server without each module having to export PATH into ~/.env.
//
// Revision 11: make the passwordless sudoers rule explicit for target user and
// group with (ALL:ALL), and repeat it in the workspace image layer so older
// cached base images cannot reintroduce password prompts.
//
// Revision 12: install pinned DeepSeek Harness and ACP adapter binaries.
// Revision 13: export the persistent DeepSeek Harness home from the image.
// Revision 14: install pinned pnpm for synchronized DSH profile dependencies.
// Revision 15: remove the terminal ACP client and use DSH Web profiles.
// Revision 16: install Claude Code in the base image.
// Revision 17: include libatomic1 for Node.js LTS binaries installed by modules.
const baseImageRevision = 17

func managedBaseImageName(image ImageConfig) (string, error) {
	payload := struct {
		Rev   int         `json:"rev"`
		Image ImageConfig `json:"image"`
	}{Rev: baseImageRevision, Image: image}

	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode base image definition: %w", err)
	}

	sum := sha256.Sum256(data)
	return "opencode-manager/base:" + hex.EncodeToString(sum[:])[:16], nil
}

func currentUserIDs() (int, int, error) {
	uid := os.Getuid()
	gid := os.Getgid()
	if uid <= 0 || gid <= 0 {
		return 0, 0, fmt.Errorf("current uid/gid must be positive, got %d:%d", uid, gid)
	}

	return uid, gid, nil
}

func lifecycleContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Minute)
}

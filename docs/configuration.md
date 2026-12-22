# Configuration

`opencode-manager` is configured by a single global file:

```text
~/.config/opencode-manager/config.yaml
```

A working default is written on install, so `ocm` runs out of the box. This page
documents every option.

## Full example

```yaml
workspaceRoot: /home/user/.local/share/opencode-manager
runtime: docker
useLocalOpenCodeAuth: false
extraCACertificate: []
workspaceEnv: {}
extraMounts: []
hostNetwork: false
runtimeArgs:
  - --dns
  - 1.1.1.1
logLevel: warning
baseImage:
  name: docker.io/mroger78/ocm-base:latest
  packages:
    - htop
    - unzip
  commands:
    - update-ca-certificates
moduleDirs:
  - /home/user/.config/opencode-manager/modules
workspacePostCreateCommands:
  - git clone git@github.com:me/project.git .
  - npm install
workspacePreDeleteCommands:
  - git push
preserveData: false
selfImprovement:
  enabled: false
  agent: opencode
```

## Options

### `agentBus`

Set `agentBus.enabled: true` to enable [Agent Bus](agent-bus.md) in Notify mode.
It defaults to `false`. Assign a group to each participating workspace with `b`.

### `selfImprovement`

Enables a private workspace for analyzing usage and proposing configuration and
instruction improvements. Default: disabled. `agent` is optional and only
`opencode` is supported.

```yaml
selfImprovement:
  enabled: true
  agent: opencode
  instructions:
    mode: extend # or replace; personal file: self-improvement/AGENTS.md
  analysis:
    initialDays: 7
    maxSessionsPerWorkspace: 20
    maxCharsPerRun: 240000
    maxCharsPerSession: 60000
    maxWorkers: 4
  directories:
    - name: knowledge
      path: ~/knowledge-base
      description: Shared procedures and conventions
      readOnly: false
```

The manager creates its persistent layout automatically on the next launch.
Open it with `ocm improve` or `i` on the dashboard. It is excluded from workspace
lists and selectors. Its container starts on first access; `ocm improve`/`i`
reattaches to the latest session. Use `/analyze` to start a bounded incremental
analysis. Ctrl+C detaches while the server and running analysis continue.
The target is the entire manager configuration plus named additional directories.
Personal instructions extend or replace the built-in protocol. Reports, minor
observations, proposal decisions and progress persist across runs.
Disabling the option prevents subsequent access and preserves
the instance's data; it does not stop an already-running container.

See [Self improvement](self-improvement.md) for mounts, commands, session coverage,
and analysis state.

### `workspaceRoot`

Directory under which every workspace is stored. Each workspace gets its own
subdirectory containing `workspace.yaml` and `home/`.

### `runtime`

Container runtime. Must be either `docker` or `podman`. Set it to match what you
have installed.

### `useLocalOpenCodeAuth`

When `true`, the host file `~/.local/share/opencode/auth.json` is mounted
**read-write** into the same path in every workspace container, so workspaces
share your host OpenCode login. Default `false` keeps auth isolated from the host
— in keeping with the [security principle](concepts.md#security-principle).

### `extraCACertificate`

Optional list of absolute paths to host CA certificate files. The manager mounts
each file **read-only** into every workspace container and installs them in the
Debian system trust store before OpenCode starts. This lets OpenCode and other
workspace tools trust services signed by private or corporate CAs.

```yaml
extraCACertificate:
  - /home/user/certificates/company-root-ca.crt
  - /home/user/certificates/partner-root-ca.crt
```

Every path must point to an existing, readable regular file. Certificate list or
content changes take effect the next time a workspace starts; its container is
recreated while the workspace home and module state are preserved. Existing
single-path configurations remain supported.

### `extraMounts`

Optional bind mounts added to every workspace container. Each `source` is an
absolute existing host path, and `target` is its absolute path inside the
container. Mounts are read-write by default; set `readOnly: true` to prevent
container writes.

```yaml
extraMounts:
  - source: /home/user/projects/shared
    target: /home/debian/shared
  - source: /home/user/.ssh/known_hosts
    target: /home/debian/.ssh/known_hosts
    readOnly: true
```

The workspace home target (`/home/debian`) cannot be replaced. Changing a mount
definition, including its source, target, or read-only setting, recreates each
workspace container the next time OCM starts it. The workspace home and module
state remain preserved.

### `hostNetwork`

When `true`, each workspace container shares the **host's network namespace**
(`docker`/`podman --network host`) instead of getting an isolated one. Default
`false`.

Enable it when the agent (or its tools) needs to reach services listening on the
host's loopback — a local model server, a database, a dev server, etc. With an
isolated network those `127.0.0.1` services are unreachable from inside the
container.

Inside every container OpenCode, and when enabled DeepSeek Harness Web, run on
loopback interfaces. With isolated networking they could share a port, but under
host networking they share the host's loopback, so fixed ports would collide. To
avoid that, each runtime receives a **unique loopback port** (range `4096–4999`),
recorded as `openCodePort` or `deepSeekPort` in `workspace.yaml` and reused across
restarts. Existing DSH-enabled workspaces without `deepSeekPort` receive one on
their next start. Assignment happens regardless of `hostNetwork`, so toggling the
option never requires a migration. DSH Web's changing startup token is stored
only in `home/.config/deepseek/web-token`, never in shared configuration or the
workspace manifest.

Toggling `hostNetwork` (or otherwise changing a workspace's network namespace or
assigned port) takes effect the next time the workspace starts: the manager
recreates a container whose live network mode, `OCM_OPENCODE_PORT`, or
`OCM_DSH_PORT` no longer matches. Recreation preserves the workspace (the home
is bind-mounted and modules reinstall idempotently).

> **Note:** host networking is opt-in because it weakens isolation — the
> container can reach (and bind) anything on the host's network interfaces. It
> also has limited support on Docker Desktop (macOS/Windows); on Linux with
> docker/podman it works as expected.

### `workspaceEnv`

Environment variables passed to every workspace container. Values can be literal
or a reference to a variable in the manager host's environment:

```yaml
workspaceEnv:
  LOG_LEVEL: debug
  MY_VAR: "{env:LOCAL_VAR}"
```

`MY_VAR` is available in each workspace with the current host value of
`LOCAL_VAR`. The reference is resolved whenever a workspace is provisioned; a
missing host variable prevents the workspace from starting. Changes to literal
values, referenced host values, or configured keys recreate the workspace
container. Referenced values are not written to `workspace.yaml`, but they are
visible to users who can inspect the container runtime. Module exports in the
workspace's `~/.env` take precedence for the OpenCode process.

### `runtimeArgs`

Optional list of extra flags passed **verbatim** to the `docker`/`podman create`
command used to create each workspace container. They are inserted in the options
section, just before the image name, so they can extend (or override) anything the
manager sets itself. This is an escape hatch for runtime options the manager does
not model natively — no code change required. For example:

```yaml
runtimeArgs:
  - --dns
  - 1.1.1.1
  - --add-host=db:10.0.0.5
  - --device=/dev/fuse
```

Each entry is one argument token, exactly as you would type it on the command
line: a flag and its value are **separate list items** (`- --dns` then
`- 1.1.1.1`), or combined with `=` in a single item (`- --add-host=db:10.0.0.5`).
The list is applied to every workspace; an empty entry is rejected.

> **Note:** values are passed through untouched and are not validated by the
> manager — a flag your runtime rejects will surface as a container-create error.

### `logLevel`

How much is written to the log file. One of `debug`, `info`, `warning`
(default), or `error`.

#### Logging

Logs are **appended to a file**, not printed to the terminal, so they never
interfere with the TUI:

```text
~/.local/share/opencode-manager/logs/opencode-manager.log
```

### `moduleDirs`

List of directories scanned for [modules](modules.md). The built-in modules are
installed into the first one on package install; add your own module directories
here to extend the catalogue.

### `workspacePostCreateCommands`

Optional list of shell commands run **inside the workspace container** the first
time the workspace is started, after its modules are installed. Each command runs
as the workspace user, in the project directory (`/home/debian/workspace`), with
the workspace's `~/.env` sourced — so module-provided environment variables are
available, exactly as the agent sees them. They are a one-shot per workspace
setup hook: clone the project repo, install dependencies, prime a cache, etc.

```yaml
workspacePostCreateCommands:
  - git clone git@github.com:me/project.git .
  - npm install
```

A completion marker is stored in the workspace directory after the first run, so
the commands never re-run on later starts (attach, shell, module edits…). A
command that exits non-zero is logged and skipped — it never blocks the
workspace from starting, and the workspace is still marked as set up.

### `workspacePreDeleteCommands`

Optional list of shell commands run **inside the workspace container** just before
a workspace is deleted, while it still exists. Same execution environment as
`workspacePostCreateCommands` (workspace user, project directory, `~/.env`
sourced). Use them for teardown — push pending commits, archive work, deregister
from a service:

```yaml
workspacePreDeleteCommands:
  - git push
```

If the container is stopped it is started first; if no container exists the hook
is skipped. A failing command is logged and **never blocks the deletion** — a
broken command can't make a workspace undeletable. As with all destructive
actions, the deletion confirmation still applies; these commands run only once
you confirm.

### `preserveData`

When `true`, deleting a workspace keeps its **home directory** on disk instead of
removing it. The container, image, and `workspace.yaml` manifest are still
removed, but the local directory bind-mounted as the container home
(`<workspaceRoot>/workspaces/<slug>/home`) is left untouched, so its contents —
your project files, credentials cached in the home, shell history — survive.
Default `false`, in which case a deleted workspace is removed entirely.

```yaml
preserveData: true
```

The leftover directory has no manifest, so the workspace no longer appears in the
list and its slug stays reserved: creating a new workspace with the same name is
refused until you remove the preserved `home` directory by hand.

## Base image

The `baseImage` block controls the container image workspaces are built from.

```yaml
baseImage:
  name: docker.io/mroger78/ocm-base:latest
  packages:
    - htop
    - unzip
  commands:
    - update-ca-certificates
```

### `baseImage.name`

The base image to use. Defaults to the published, prebuilt
`docker.io/mroger78/ocm-base:latest`, which already contains the full tooling
(`npx`, `uvx`, `git`, `ripgrep`, `jq`, `opencode`, `claude`, `tokscale`, and the manager
scripts). With this default and no extras, `ocm` simply **pulls** that image
instead of building one, so the first start is fast.

With opencode-manager `2.x`, an explicitly versioned managed base image below
`2.0.0` triggers a TUI/CLI warning because it does not contain DeepSeek Harness.
Use `mroger78/ocm-base:2.0.0` or newer. Floating tags such as `latest` and `dev`
are not warned about because their resolved version is not present in the image
reference.

### Shared DeepSeek Harness configuration

OCM creates `~/.config/opencode-manager/deepseek/` as the shared source for
non-secret DSH configuration. It is copied one way into DSH-enabled workspaces at
`~/.config/deepseek/`. Keep credentials and runtime state out of this source:
`profiles/<name>/package.json` is synchronized so profile modules can be managed
centrally. `.credentials.yaml`, `.env`, sessions, `node_modules`, and package
lockfiles are ignored and remain workspace-local; pnpm regenerates each
workspace profile's lockfile from the shared manifest through `dsh plugin --profile
<name> install` at startup.

### `baseImage.packages` / `baseImage.commands`

Project-wide extras layered on top of the base.

- Adding `packages` or `commands` builds a thin **local overlay** on top of the
  prebuilt base — only the extras are applied.
- `commands` run during the image build immediately after the packages are
  installed (e.g. `update-ca-certificates`).

Pointing `baseImage.name` at a different distro instead (e.g.
`debian:stable-slim`) falls back to building the **complete** base recipe locally
from that image.

### Always included

Generated workspace images always include `npx`, `uvx`, `git`, `ripgrep`, and
`jq`, regardless of configuration. Use `packages`/`commands` only for additional
tools.

### How images are reused

A managed base image is tagged from a stable hash of the `baseImage` definition
and **reused** until that definition changes; changing any field produces a new
managed base image. The published image and the local-build fallback share the
same recipe (under `internal/runtime/buildcontext/`), so they never drift.

When the TUI starts it ensures the base image is available, showing
`Creating the base image...` while it is pulled or built.

## Related

- [Concepts → Shared OpenCode config](concepts.md#shared-opencode-config) — the
  read-only OpenCode templates shared into every workspace.
- [Troubleshooting](troubleshooting.md) — when the base image won't build or the
  runtime can't be found.

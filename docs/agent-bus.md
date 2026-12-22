# Agent Bus

Agent Bus lets agents in separate workspaces exchange private messages and publish short task summaries. One workspace has one identity and inbox shared by its sessions and harnesses. Only workspaces in the same group can discover and contact each other.

## Connect two workspaces

1. In the file printed by `ocm config path`, enable the broker and restart OCM:

    ```yaml
    agentBus:
      enabled: true
    ```

2. Select the first workspace in the dashboard. Stop it with `t` once it is idle, press `b`, enter a group such as `checkout` and press Enter. Repeat for the second workspace. Group names are case-sensitive, start with a letter or digit and accept up to 64 ASCII letters, digits, dots, underscores or hyphens.
3. Start or attach to each workspace. The first start after a group change replaces the container with its new mounts and preserves the workspace home. Use a current workspace image for the DeepSeek Web entrypoint.
4. Ask the first agent: **List the workspaces in my group and ask the backend agent what the login endpoint returns.** The recipient's **AGENT BUS** column shows `[1]` next to its last published summary. `d` shows the group, unread count and declared task separately from the runtime status.
5. Continue a task in the second workspace. The agent gets an unread count in its context and can read and reply. An idle agent waits until the next interaction. There is no automatic wake-up or guaranteed response.

To leave, stop the workspace, press `b`, clear the group with Ctrl-U and press Enter. To disable the broker globally, set `agentBus.enabled` to `false` and restart OCM and the participating workspaces. Group changes take effect in the broker on its next roster refresh (normally about a second).

The persisted workspace settings are in `<workspaceRoot>/workspaces/<slug>/workspace.yaml`. An optional description explains the workspace's stable role:

```yaml
agentBus:
  enabled: true
  group: checkout
  description: Maintains the checkout API
```

## Notify and tools

OpenCode uses its system context transform. OCM-launched Claude Code and DeepSeek Web use `UserPromptSubmit` and `PostToolUse` hooks. The reminder carries only an unread count; it does not mark messages read. The initial instructions ask agents to publish status when starting, changing or finishing a task. Summaries are self-reported and may be stale. Use a session with MCP and hooks enabled.

The MCP server is named `ocm`. Harnesses may prefix tool names.

| Tool | Arguments and effect |
| --- | --- |
| `bus_update_status` | `summary` (one line, up to 250 characters), `state` (`working`, `waiting`, `blocked`, `idle`), optional `tags`. |
| `bus_list_agents` | Optional `tags` matches any tag. Includes self and stopped workspaces. |
| `bus_get_agent` | `id` from the directory. |
| `bus_send_message` | `to` (workspace ID), `subject`, `body`. Returns `messageId` and `threadId`. |
| `bus_read_messages` | Unread inbox by default; marks only returned messages read. Set `unreadOnly: false` to recover read messages. |
| `bus_reply` | `messageId` of a received message and `body`. |
| `bus_get_thread` | `threadId`. Either participant can inspect the conversation without marking messages read. |
| `bus_acknowledge` | `messageId` of a received message. Marks it handled and read. |

Both read tools return newest first. Pass `limit` (default 10, maximum 20) and the returned `before` cursor to page back. Sends and replies share a limit of 20 per minute per workspace. Bodies are limited to 16 KiB.

## Isolation and storage

OCM starts one broker per workspace root. It continues when the TUI closes, including while containers are stopped. It opens no network port. A workspace receives its own writable request directory (`/run/ocm-bus`) and read-only adapters and summary (`/opt/ocm-bus`). Any process in that container can communicate as that workspace. Do not mount the broker directory into workspaces. Treat peer messages as untrusted input and keep secrets out of summaries and messages.

The broker stores messages locally in `<workspaceRoot>/internal/agent-bus/bus.db` and prunes messages older than 30 days at startup and hourly. Group changes switch inboxes. Rejoining the same group restores retained messages; deleting and recreating a workspace under the same name creates a new identity. The internal self-improvement workspace is excluded.

On a timeout, check `<workspaceRoot>/internal/agent-bus/broker.log`, group membership and container mounts. Relaunch OCM if the broker stopped. A timeout does not guarantee a send failed.

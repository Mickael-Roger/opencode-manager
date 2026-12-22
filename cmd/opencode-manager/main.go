package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/mickael-menu/opencode-manager/internal/agentbus"
	"github.com/mickael-menu/opencode-manager/internal/cli"
	"github.com/mickael-menu/opencode-manager/internal/config"
	"github.com/mickael-menu/opencode-manager/internal/logging"
	"github.com/mickael-menu/opencode-manager/internal/workspace"
)

func main() {
	cfg, err := config.Load("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}

	if len(os.Args) == 2 && os.Args[1] == agentbus.Command {
		if err := workspace.RunAgentBus(cfg.WorkspaceRoot); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	logDir, err := config.LogDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to resolve log directory: %v\n", err)
		os.Exit(1)
	}
	closeLog, err := logging.Init(logDir, cfg.LogLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize logging: %v\n", err)
		os.Exit(1)
	}
	defer closeLog()

	slog.Info("starting opencode-manager", "logLevel", cfg.LogLevel, "runtime", cfg.Runtime)

	if err := config.EnsureGlobalConfig(); err != nil {
		slog.Error("failed to prepare global config", "error", err)
		fmt.Fprintf(os.Stderr, "failed to prepare global config: %v\n", err)
		os.Exit(1)
	}

	if err := workspace.SeedStatusPlugin(); err != nil {
		slog.Error("failed to seed status plugin", "error", err)
		fmt.Fprintf(os.Stderr, "failed to seed status plugin: %v\n", err)
		os.Exit(1)
	}

	if cfg.AgentBus.Enabled {
		if err := agentbus.Start(cfg.WorkspaceRoot); err != nil {
			fmt.Fprintf(os.Stderr, "start agent bus: %v\n", err)
			os.Exit(1)
		}
	}
	syncContext, cancelSync := context.WithCancel(context.Background())
	defer cancelSync()
	if err := workspace.StartOpenCodeConfigSync(syncContext, cfg); err != nil {
		slog.Error("failed to synchronize shared OpenCode config", "error", err)
		fmt.Fprintf(os.Stderr, "failed to synchronize shared OpenCode config: %v\n", err)
		os.Exit(1)
	}
	if err := workspace.StartDeepSeekConfigSync(syncContext, cfg); err != nil {
		slog.Error("failed to synchronize shared DeepSeek config", "error", err)
		fmt.Fprintf(os.Stderr, "failed to synchronize shared DeepSeek config: %v\n", err)
		os.Exit(1)
	}

	if err := cli.NewRootCommand(cfg).Execute(); err != nil {
		slog.Error("command failed", "args", os.Args[1:], "error", err)
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

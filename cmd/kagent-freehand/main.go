// Command kagent-freehand serves the FreeHand agent harness as a kagent BYO Harness runtime.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/kagent-dev/kagent/go/adk/pkg/app"
	"github.com/kagent-dev/kagent/go/adk/pkg/bootstrap"
	runtimeconfig "github.com/kagent-dev/kagent/go/adk/pkg/config"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	runtimea2a "github.com/kagent-dev/kagent/go/harness/runtime/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime/continuation"
	"github.com/kagent-dev/kagent/go/pkg/logging"
	"github.com/kagent-dev/kagent/go/pkg/tracing"

	"github.com/jayaras/freehand-kagent/internal/freehand"
)

// dataDir is the Actor's durable volume. It survives snapshot restore and Actor replacement.
const dataDir = "/data"

func main() {
	check := flag.Bool("check", false, "validate the configuration and the FreeHand installation, then exit")
	flag.Parse()
	logger, err := logging.New(os.Stderr, "info")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx := logging.IntoContext(context.Background(), logger)
	if err := run(ctx, *check); err != nil {
		logger.ErrorContext(ctx, "freehand harness stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, check bool) error {
	bundle, err := bootstrap.FromEnvironment(ctx, os.Getenv)
	if err != nil {
		return err
	}
	var cfg configv1.ADKConfig
	if err := runtimeconfig.Unmarshal(bundle.ConfigJson, &cfg); err != nil {
		return fmt.Errorf("decode agent configuration: %w", err)
	}
	var card a2atype.AgentCard
	if err := json.Unmarshal(bundle.AgentCardJson, &card); err != nil {
		return fmt.Errorf("decode agent card: %w", err)
	}
	process := cfg.GetRuntime()
	if process == nil {
		return fmt.Errorf("agent configuration has no runtime section")
	}
	logger, err := logging.New(os.Stderr, cmp.Or(process.GetLogLevel(), "info"))
	if err != nil {
		return err
	}
	ctx = logging.IntoContext(ctx, logger)

	plan, err := freehand.NewPlan(&cfg)
	if err != nil {
		return err
	}
	for _, warning := range plan.Warnings {
		logger.WarnContext(ctx, "unsupported agent setting", "detail", warning)
	}
	executable := cmp.Or(os.Getenv("FREEHAND_BIN"), "freehand")
	versionCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	version, err := exec.CommandContext(versionCtx, executable, "--version").Output()
	if err != nil {
		return fmt.Errorf("run %s --version: %w", executable, err)
	}
	logger.InfoContext(ctx, "freehand installed", "version", strings.TrimSpace(string(version)),
		"provider", plan.Settings.Provider, "model", plan.Settings.Model, "mcp_servers", len(plan.MCPServers))

	home, workspace := filepath.Join(dataDir, "freehand"), filepath.Join(dataDir, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return fmt.Errorf("prepare workspace: %w", err)
	}
	if err := plan.WriteHome(home); err != nil {
		return fmt.Errorf("write FreeHand settings: %w", err)
	}
	if check {
		return nil
	}

	store, err := continuation.New(filepath.Join(dataDir, "adapter"), "freehand", freehand.ValidateSessionID)
	if err != nil {
		return err
	}
	runner := &freehand.Runner{
		Executable: executable, Home: home, Workspace: workspace, Environment: os.Environ(),
		MCPServers: plan.MCPServers, CancelGrace: 15 * time.Second, Logger: logger, ReapUserProcesses: true,
	}
	// BYO runtimes have no kagent.runtime identity of their own, so spans carry none.
	executor, err := runtimea2a.New(runner, store, tracing.RuntimeTelemetry{})
	if err != nil {
		return err
	}
	application, err := app.New(app.AppConfig{
		AgentCard: card, Port: fmt.Sprint(cmp.Or(process.GetPort(), 80)), AppName: cmp.Or(process.GetName(), card.Name),
		ControlPlaneURL: process.GetControlPlaneUrl(), MaxContentLength: process.MaxContentLength,
		Logger: logger,
	}, executor)
	if err != nil {
		return fmt.Errorf("construct private A2A app: %w", err)
	}
	return application.Run()
}

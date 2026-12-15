package agentrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/owainlewis/machinist/internal/config"
	"github.com/owainlewis/machinist/internal/runner"
	"github.com/owainlewis/machinist/internal/tartrunner"
)

// Tart runs each job in its own ephemeral macOS VM managed by `tart`.
type Tart struct {
	connector     tartrunner.Connector
	dataDirectory string
}

// NewTart validates the Tart configuration, verifies every configured env
// variable is present on the host, and checks that `tart` and the configured
// local base VM image are ready.
func NewTart(ctx context.Context, runnerConfig config.Runner, log io.Writer) (*Tart, error) {
	if runnerConfig.Tart == nil {
		return nil, errors.New("this runner has no tart configuration")
	}
	cfg := runnerConfig.Tart.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	effectiveEnv := runnerConfig.EffectiveEnv()
	for _, name := range effectiveEnv {
		if os.Getenv(name) == "" {
			return nil, fmt.Errorf("env: %s is not set", name)
		}
	}
	connector := tartrunner.Connector{
		Config:   cfg,
		Env:      effectiveEnv,
		RunnerID: tartrunner.RunnerID(runnerConfig.DataDirectory),
		Slots:    runnerConfig.Slots,
	}
	if err := connector.CheckRuntime(ctx, log); err != nil {
		return nil, err
	}
	return &Tart{
		connector:     connector,
		dataDirectory: runnerConfig.DataDirectory,
	}, nil
}

func (t *Tart) Execute(ctx context.Context, request runner.RunRequest) runner.RunResult {
	return t.connector.Execute(ctx, request, t.dataDirectory)
}

func (t *Tart) ProbeHarnesses(ctx context.Context) ([]string, error) {
	return t.connector.ProbeHarnesses(ctx)
}

// SweepOrphans removes Tart VMs left behind by a prior crashed daemon sharing
// this runner's data directory.
func (t *Tart) SweepOrphans(ctx context.Context, log io.Writer) error {
	_, err := t.connector.SweepOrphans(ctx, log)
	return err
}

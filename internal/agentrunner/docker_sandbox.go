package agentrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/owainlewis/machinist/internal/config"
	"github.com/owainlewis/machinist/internal/dockersandboxrunner"
	"github.com/owainlewis/machinist/internal/runner"
)

// DockerSandbox runs each job in its own ephemeral Docker Sandbox via `sbx`.
type DockerSandbox struct {
	connector     dockersandboxrunner.Connector
	dataDirectory string
}

// NewDockerSandbox validates the Docker Sandbox configuration, verifies every
// configured env variable is present on the host, and checks that `sbx` is ready.
func NewDockerSandbox(ctx context.Context, runnerConfig config.Runner, log io.Writer) (*DockerSandbox, error) {
	if runnerConfig.DockerSandbox == nil {
		return nil, errors.New("this runner has no docker_sandbox configuration")
	}
	cfg := runnerConfig.DockerSandbox.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	effectiveEnv := runnerConfig.EffectiveEnv()
	for _, name := range effectiveEnv {
		if os.Getenv(name) == "" {
			return nil, fmt.Errorf("env: %s is not set", name)
		}
	}
	connector := dockersandboxrunner.Connector{
		Config:   cfg,
		Env:      effectiveEnv,
		RunnerID: dockersandboxrunner.RunnerID(runnerConfig.DataDirectory),
	}
	if err := connector.CheckRuntime(ctx, log); err != nil {
		return nil, err
	}
	return &DockerSandbox{
		connector:     connector,
		dataDirectory: runnerConfig.DataDirectory,
	}, nil
}

func (d *DockerSandbox) Execute(ctx context.Context, request runner.RunRequest) runner.RunResult {
	return d.connector.Execute(ctx, request, d.dataDirectory)
}

func (d *DockerSandbox) ProbeHarnesses(ctx context.Context) ([]string, error) {
	return d.connector.ProbeHarnesses(ctx)
}

// SweepOrphans removes Docker Sandboxes left behind by a prior crashed daemon
// sharing this runner's data directory.
func (d *DockerSandbox) SweepOrphans(ctx context.Context, log io.Writer) error {
	_, err := d.connector.SweepOrphans(ctx, log)
	return err
}

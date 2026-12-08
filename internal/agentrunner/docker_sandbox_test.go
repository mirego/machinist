package agentrunner

import (
	"io"
	"strings"
	"testing"

	"github.com/owainlewis/machinist/internal/config"
)

func TestNewDockerSandboxValidation(t *testing.T) {
	if _, err := NewDockerSandbox(t.Context(), config.Runner{}, io.Discard); err == nil || !strings.Contains(err.Error(), "docker_sandbox") {
		t.Fatalf("expected docker_sandbox error, got %v", err)
	}

	cfg := config.Runner{
		ControlPlane:  "http://127.0.0.1:7331",
		DataDirectory: t.TempDir(),
		Env:           []string{"MACHINIST_MISSING_TEST_ENV_VAR"},
		DockerSandbox: &config.DockerSandbox{Agent: "shell"},
	}
	if _, err := NewDockerSandbox(t.Context(), cfg, io.Discard); err == nil || !strings.Contains(err.Error(), "MACHINIST_MISSING_TEST_ENV_VAR") {
		t.Fatalf("expected missing env error, got %v", err)
	}
}

package agentrunner

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/owainlewis/machinist/internal/config"
)

func TestNewTartValidation(t *testing.T) {
	if _, err := NewTart(t.Context(), config.Runner{}, io.Discard); err == nil || !strings.Contains(err.Error(), "tart") {
		t.Fatalf("expected tart error, got %v", err)
	}

	cfg := config.Runner{
		ControlPlane:  "http://127.0.0.1:7331",
		DataDirectory: t.TempDir(),
		Env:           []string{"MACHINIST_MISSING_TART_TEST_ENV_VAR"},
		Tart:          &config.Tart{Image: "machinist-base"},
	}
	if _, err := NewTart(t.Context(), cfg, io.Discard); err == nil || !strings.Contains(err.Error(), "MACHINIST_MISSING_TART_TEST_ENV_VAR") {
		t.Fatalf("expected missing env error, got %v", err)
	}

	if runtime.GOOS != "darwin" {
		return
	}

	fake := filepath.Join(t.TempDir(), "tart")
	script := "#!/bin/sh\necho '[{\"Source\":\"local\",\"Name\":\"machinist-base\",\"State\":\"stopped\"}]'\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MACHINIST_TART_TEST_OK_ENV", "present")
	validCfg := config.Runner{
		ControlPlane:  "http://127.0.0.1:7331",
		DataDirectory: t.TempDir(),
		Slots:         2,
		Env:           []string{"MACHINIST_TART_TEST_OK_ENV"},
		Tart:          &config.Tart{Image: "machinist-base", Binary: fake},
	}
	if _, err := NewTart(t.Context(), validCfg, io.Discard); err != nil {
		t.Fatalf("NewTart valid config: %v", err)
	}
}

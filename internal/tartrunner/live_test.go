package tartrunner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/config"
	"github.com/owainlewis/machinist/internal/runner"
)

// TestLiveTart executes a real step inside a macOS Tart VM. Opt-in via
// MACHINIST_LIVE_TART=1 and MACHINIST_TART_IMAGE=<local-base-image>.
func TestLiveTart(t *testing.T) {
	if os.Getenv("MACHINIST_LIVE_TART") != "1" {
		t.Skip("set MACHINIST_LIVE_TART=1 to run live Tart VM integration test")
	}
	image := strings.TrimSpace(os.Getenv("MACHINIST_TART_IMAGE"))
	if image == "" {
		t.Skip("set MACHINIST_TART_IMAGE to a local Tart base VM image name")
	}

	// Build a darwin/arm64 machinist binary to stage into the VM exchange mount.
	binPath := filepath.Join(t.TempDir(), "machinist")
	build := exec.Command("go", "build", "-o", binPath, "../../cmd/machinist")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build machinist binary: %v\n%s", err, out)
	}

	dataDir := t.TempDir()
	conn := Connector{
		Config: config.Tart{
			Image:           image,
			MachinistBinary: binPath,
		},
		RunnerID: RunnerID(dataDir),
	}
	if err := conn.CheckRuntime(t.Context(), nil); err != nil {
		t.Fatalf("CheckRuntime: %v", err)
	}

	req := runner.RunRequest{
		RunID:         "run_0123456789abcdef01234567",
		TicketID:      "t_live",
		Preset:        "default",
		Repository:    "owner/repo",
		Branch:        "machinist/t_live",
		TimeoutMillis: (5 * time.Minute).Milliseconds(),
		Steps: []runner.Step{
			{
				Name: "verify-macos",
				Run:  `test "$(uname -s)" = "Darwin" && echo "Live Tart OK" > "$MACHINIST_DIR/result.md"`,
			},
		},
	}

	result := conn.Execute(t.Context(), req, dataDir)
	if result.State != runner.StateSucceeded {
		t.Fatalf("Execute result = %+v", result)
	}
	if result.Report == nil || result.Report.Summary != "Live Tart OK" {
		t.Fatalf("Report = %+v, want Summary=Live Tart OK", result.Report)
	}

	// Verify the cloned VM was deleted.
	vms, err := conn.listVMs(t.Context())
	if err != nil {
		t.Fatalf("listVMs: %v", err)
	}
	vmName := VMName(conn.RunnerID, req.RunID)
	for _, vm := range vms {
		if vm.Name == vmName {
			t.Fatalf("expected cloned VM %s to be deleted after Execute", vmName)
		}
	}
}

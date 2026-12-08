package dockersandboxrunner

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/config"
	"github.com/owainlewis/machinist/internal/runner"
)

// TestLiveDockerSandbox executes a real per-run Docker Sandbox on this machine
// using `sbx` and the bundled deploy/sbx-kit workload (Node, Python, Bash, Pi
// with Forra and Gilfoyle providers). Run with:
//
//	MACHINIST_LIVE_SBX=1 go test -v ./internal/dockersandboxrunner -run TestLiveDockerSandbox
func TestLiveDockerSandbox(t *testing.T) {
	if os.Getenv("MACHINIST_LIVE_SBX") != "1" {
		t.Skip("set MACHINIST_LIVE_SBX=1 to run live sbx integration test")
	}
	if _, err := exec.LookPath("sbx"); err != nil {
		t.Skipf("sbx not installed: %v", err)
	}

	kitPath, err := filepath.Abs(filepath.Join("..", "..", "deploy", "sbx-kit"))
	if err != nil {
		t.Fatalf("resolve kit path: %v", err)
	}

	// Build a Linux machinist binary matching the sandbox guest architecture.
	guestArch := runtime.GOARCH
	binPath := filepath.Join(t.TempDir(), "machinist-linux")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binPath, "../../cmd/machinist")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+guestArch, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("cross-compile linux machinist: %v\n%s", err, string(out))
	}

	dataDir := t.TempDir()
	c := Connector{
		Config: config.DockerSandbox{
			Agent:           kitPath,
			MachinistBinary: binPath,
		},
		RunnerID: RunnerID(dataDir),
	}

	var logBuf bytes.Buffer
	if err := c.CheckRuntime(t.Context(), &logBuf); err != nil {
		t.Fatalf("CheckRuntime: %v", err)
	}

	harnesses, err := c.ProbeHarnesses(t.Context())
	if err != nil {
		t.Fatalf("ProbeHarnesses: %v", err)
	}
	if !strings.Contains(strings.Join(harnesses, ","), "pi") {
		t.Fatalf("expected pi harness to be discovered, got %v", harnesses)
	}

	req := runner.RunRequest{
		RunID:         "run_abcdef0123456789abcdef01",
		Repository:    "owner/repo",
		Branch:        "machinist/live-sbx-1",
		Prompt:        "verify live docker sandbox execution",
		GitHubToken:   "live-test-token",
		TimeoutMillis: int64((3 * time.Minute).Milliseconds()),
		Steps: []runner.Step{
			{
				Name: "verify-env",
				Run: `set -e
uname -s
pwd
node -v
python3 --version
bash --version | head -n 1
pi --version
pi --list-models | grep -q "forra"
pi --list-models | grep -q "gilfoyle"
echo "hello from live docker sandbox"
test -f "$MACHINIST_DIR/prompt.md"
echo "Live sandbox passed on $(uname -s)/$(uname -m)" > "$MACHINIST_DIR/result.md"`,
			},
		},
	}

	res := c.Execute(t.Context(), req, dataDir)
	if res.State != runner.StateSucceeded {
		t.Fatalf("live Execute state = %q, error = %q", res.State, res.Error)
	}
	if res.Report == nil || !strings.Contains(res.Report.Summary, "Live sandbox passed on Linux/") {
		t.Fatalf("unexpected Report = %+v", res.Report)
	}

	eventsPath := filepath.Join(dataDir, "runs", "run_abcdef0123456789abcdef01", "events.jsonl")
	rawEvents, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	var stdout strings.Builder
	for _, line := range strings.Split(strings.TrimSpace(string(rawEvents)), "\n") {
		var ev struct {
			Type     string `json:"type"`
			Encoding string `json:"encoding"`
			Data     string `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid event json: %v (%s)", err, line)
		}
		if ev.Type == "process.output" && ev.Encoding == "base64" {
			decoded, err := base64.StdEncoding.DecodeString(ev.Data)
			if err != nil {
				t.Fatalf("decode event output: %v", err)
			}
			stdout.Write(decoded)
		}
	}
	if !strings.Contains(stdout.String(), "hello from live docker sandbox") {
		t.Fatalf("expected step output in decoded events, got:\n%s", stdout.String())
	}

	// Verify the ephemeral sandbox was removed after execution.
	lsOut, err := exec.CommandContext(t.Context(), "sbx", "ls", "-q").CombinedOutput()
	if err != nil {
		t.Fatalf("sbx ls -q: %v (%s)", err, string(lsOut))
	}
	sbxName := SandboxName(c.RunnerID, req.RunID)
	if strings.Contains(string(lsOut), sbxName) {
		t.Fatalf("sandbox %q was not cleaned up; sbx ls -q:\n%s", sbxName, string(lsOut))
	}
}

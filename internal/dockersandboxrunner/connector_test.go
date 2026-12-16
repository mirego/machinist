package dockersandboxrunner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/config"
	"github.com/owainlewis/machinist/internal/dockerrunner"
	"github.com/owainlewis/machinist/internal/runner"
)

func TestCheckRuntime(t *testing.T) {
	okConnector := Connector{
		Config: config.DockerSandbox{Agent: "shell"},
		runCmd: func(_ context.Context, _ []string, _ int, args ...string) ([]byte, error) {
			if strings.Join(args, " ") != "diagnose --json" {
				t.Fatalf("unexpected args: %v", args)
			}
			return []byte(`{"summary":{"fail":0},"checks":[{"name":"Daemon","status":"pass","message":"healthy"}]}`), nil
		},
	}
	if err := okConnector.CheckRuntime(t.Context(), &bytes.Buffer{}); err != nil {
		t.Fatalf("CheckRuntime failed: %v", err)
	}

	failConnector := Connector{
		Config: config.DockerSandbox{Agent: "shell"},
		runCmd: func(_ context.Context, _ []string, _ int, _ ...string) ([]byte, error) {
			return []byte(`{"summary":{"fail":1},"checks":[{"name":"Daemon","status":"fail","message":"not running"}]}`), nil
		},
	}
	if err := failConnector.CheckRuntime(t.Context(), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("expected diagnose failure, got %v", err)
	}
}

func TestBuildCreateAndExecArgs(t *testing.T) {
	c := Connector{
		Config: config.DockerSandbox{
			Agent:    "claude",
			Template: "ghcr.io/example/sbx:latest",
			Kits:     []string{"./mixin-a", "./mixin-b"},
			CPUs:     4,
			Memory:   "8g",
		},
		Env: []string{"ANTHROPIC_API_KEY", "EMPTY_VAR"},
		getenv: func(name string) string {
			if name == "ANTHROPIC_API_KEY" {
				return "secret-key"
			}
			return ""
		},
		hostEnv: func() []string { return []string{"PATH=/usr/bin"} },
	}
	dirs := RunDirs{
		Root:      "/tmp/run/work",
		Workspace: "/tmp/run/work/workspace",
		Control:   "/tmp/run/work/control",
		Home:      "/tmp/run/home",
		Exchange:  "/tmp/run/exchange",
	}

	createArgs := c.BuildCreateArgs("machinist-sbx-abc-run1", dirs)
	wantCreate := []string{
		"create", "--name", "machinist-sbx-abc-run1", "--no-progress",
		"--template", "ghcr.io/example/sbx:latest",
		"--cpus", "4",
		"--memory", "8g",
		"--kit", "./mixin-a",
		"--kit", "./mixin-b",
		"claude",
		"/tmp/run/work/workspace",
		"/tmp/run/work:/work",
		"/tmp/run/home:/home/agent",
		"/tmp/run/exchange:/exchange",
	}
	if !slices.Equal(createArgs, wantCreate) {
		t.Fatalf("BuildCreateArgs:\n got: %v\nwant: %v", createArgs, wantCreate)
	}

	execArgs, cmdEnv := c.BuildExecArgs("machinist-sbx-abc-run1", dirs, "gh-tok", true)
	joined := strings.Join(execArgs, " ")
	if !strings.Contains(joined, "-e GH_TOKEN") || !strings.Contains(joined, "-e ANTHROPIC_API_KEY") {
		t.Fatalf("expected bare -e flags for secrets, got: %v", execArgs)
	}
	if strings.Contains(joined, "secret-key") || strings.Contains(joined, "gh-tok") {
		t.Fatalf("secret values must not appear in argv: %v", execArgs)
	}
	if !strings.Contains(joined, "/exchange/machinist") {
		t.Fatalf("expected mounted machinist binary in exec command, got: %v", execArgs)
	}
	if !slices.Contains(cmdEnv, "GH_TOKEN=gh-tok") || !slices.Contains(cmdEnv, "ANTHROPIC_API_KEY=secret-key") {
		t.Fatalf("expected secret values in process env, got: %v", cmdEnv)
	}
}

func TestProbeHarnesses(t *testing.T) {
	var created, removed string
	c := Connector{
		Config:   config.DockerSandbox{Agent: "shell"},
		RunnerID: "abcd1234",
		runCmd: func(_ context.Context, _ []string, _ int, args ...string) ([]byte, error) {
			switch args[0] {
			case "create":
				created = args[2]
				return nil, nil
			case "exec":
				return []byte("codex\nclaude\nunknown\nclaude\n"), nil
			case "rm":
				removed = args[len(args)-1]
				return nil, nil
			default:
				t.Fatalf("unexpected sbx command: %v", args)
				return nil, nil
			}
		},
	}
	got, err := c.ProbeHarnesses(t.Context())
	if err != nil {
		t.Fatalf("ProbeHarnesses: %v", err)
	}
	if strings.Join(got, ",") != "claude,codex" {
		t.Fatalf("got %v, want [claude codex]", got)
	}
	if created == "" || created != removed {
		t.Fatalf("probe sandbox not cleaned up: created=%q removed=%q", created, removed)
	}
}

func TestSweepOrphans(t *testing.T) {
	var removed []string
	c := Connector{
		Config:   config.DockerSandbox{Agent: "shell"},
		RunnerID: "a1b2c3d4",
		runCmd: func(_ context.Context, _ []string, _ int, args ...string) ([]byte, error) {
			switch args[0] {
			case "ls":
				return []byte("machinist-sbx-a1b2c3d4-run1\nmachinist-sbx-other000-run2\nmy-dev-sandbox\nmachinist-sbx-a1b2c3d4-run3\n"), nil
			case "rm":
				removed = append(removed, args[len(args)-1])
				return nil, nil
			default:
				return nil, errors.New("unexpected command")
			}
		},
	}
	got, err := c.SweepOrphans(t.Context(), &bytes.Buffer{})
	if err != nil {
		t.Fatalf("SweepOrphans: %v", err)
	}
	want := []string{"machinist-sbx-a1b2c3d4-run1", "machinist-sbx-a1b2c3d4-run3"}
	if !slices.Equal(got, want) || !slices.Equal(removed, want) {
		t.Fatalf("got=%v removed=%v want=%v", got, removed, want)
	}
}

type fakeProc struct {
	run    func() error
	stderr string
}

func (f *fakeProc) Wait() error    { return f.run() }
func (f *fakeProc) Kill() error    { return nil }
func (f *fakeProc) Stderr() string { return f.stderr }

func TestExecuteStreamsEventsAndReadsResult(t *testing.T) {
	dataDir := t.TempDir()
	var createdName, removedName string

	c := Connector{
		Config:       config.DockerSandbox{Agent: "shell"},
		RunnerID:     RunnerID(dataDir),
		tailInterval: 10 * time.Millisecond,
		getenv: func(name string) string {
			if name == "GH_TOKEN" {
				return "test-token"
			}
			return ""
		},
		runCmd: func(_ context.Context, _ []string, _ int, args ...string) ([]byte, error) {
			switch args[0] {
			case "create":
				createdName = args[2]
				return nil, nil
			case "rm":
				removedName = args[len(args)-1]
				return nil, nil
			default:
				return nil, errors.New("unexpected sbx command: " + strings.Join(args, " "))
			}
		},
		startExec: func(env []string, args ...string) (sandboxProcess, error) {
			return &fakeProc{
				run: func() error {
					// Simulate `machinist sandbox docker` running inside the sandbox against
					// the mounted host directories.
					runRoot := filepath.Join(dataDir, "work", "run_0123456789abcdef01234567")
					if resolved, err := filepath.EvalSymlinks(runRoot); err == nil {
						runRoot = resolved
					}
					exchange := filepath.Join(runRoot, "exchange")
					workRoot := filepath.Join(runRoot, "work")
					home := filepath.Join(runRoot, "home")
					return dockerrunner.Sandbox(context.Background(), exchange, workRoot, home)
				},
			}, nil
		},
	}

	req := runner.RunRequest{
		RunID:         "run_0123456789abcdef01234567",
		Repository:    "owner/repo",
		Branch:        "machinist/test-1",
		Prompt:        "say hello",
		GitHubToken:   "test-token",
		TimeoutMillis: int64((5 * time.Minute).Milliseconds()),
		Steps: []runner.Step{
			{
				Name: "greet",
				Run:  `echo "hello from sandbox"; echo "All done." > "$MACHINIST_DIR/result.md"`,
			},
		},
	}
	t.Setenv("GH_TOKEN", "test-token")

	res := c.Execute(t.Context(), req, dataDir)
	if res.State != runner.StateSucceeded {
		t.Fatalf("Execute state = %q, error = %q", res.State, res.Error)
	}
	if res.Report == nil || strings.TrimSpace(res.Report.Summary) != "All done." {
		t.Fatalf("Report = %+v, want summary %q", res.Report, "All done.")
	}
	if createdName == "" || createdName != removedName {
		t.Fatalf("sandbox lifecycle mismatch: created=%q removed=%q", createdName, removedName)
	}
	eventsPath := filepath.Join(dataDir, "runs", "run_0123456789abcdef01234567", "events.jsonl")
	rawEvents, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatalf("read forwarded events: %v", err)
	}
	wantB64 := base64.StdEncoding.EncodeToString([]byte("hello from sandbox\n"))
	if !strings.Contains(string(rawEvents), wantB64) {
		t.Fatalf("expected step output %q in forwarded events, got:\n%s", wantB64, string(rawEvents))
	}
	// Verify every forwarded line is valid JSON.
	for _, line := range strings.Split(strings.TrimSpace(string(rawEvents)), "\n") {
		if !json.Valid([]byte(line)) {
			t.Fatalf("invalid json line in events.jsonl: %s", line)
		}
	}
}

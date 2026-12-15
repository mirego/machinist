package tartrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/config"
	"github.com/owainlewis/machinist/internal/runner"
)

const testRunID = "run_0123456789abcdef01234567"

func writeFakeTartScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tart")
	script := "#!/bin/sh\nset -eu\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBuildArgs(t *testing.T) {
	disabled := false
	conn := Connector{
		Config: config.Tart{
			Image:      "machinist-base",
			CPUs:       4,
			Memory:     8192,
			DiskSize:   80,
			NetSoftnet: true,
			NoGraphics: &disabled,
		},
	}

	if got, want := conn.BuildSetArgs("vm-1"), []string{"set", "vm-1", "--cpu", "4", "--memory", "8192", "--disk-size", "80"}; !slices.Equal(got, want) {
		t.Fatalf("BuildSetArgs = %v, want %v", got, want)
	}

	emptySet := (Connector{Config: config.Tart{Image: "machinist-base"}}).BuildSetArgs("vm-1")
	if len(emptySet) != 0 {
		t.Fatalf("expected empty BuildSetArgs, got %v", emptySet)
	}

	if got, want := conn.BuildRunArgs("vm-1", "/tmp/ex"), []string{"run", "--net-softnet", "--dir=exchange:/tmp/ex", "vm-1"}; !slices.Equal(got, want) {
		t.Fatalf("BuildRunArgs = %v, want %v", got, want)
	}

	defaultRun := (Connector{Config: config.Tart{Image: "machinist-base"}}).BuildRunArgs("vm-1", "/tmp/ex")
	if want := []string{"run", "--no-graphics", "--dir=exchange:/tmp/ex", "vm-1"}; !slices.Equal(defaultRun, want) {
		t.Fatalf("default BuildRunArgs = %v, want %v", defaultRun, want)
	}

	if got, want := conn.BuildExecArgs("vm-1", false), []string{
		"exec", "-i", "vm-1",
		"machinist", "sandbox", "tart",
		"--exchange", DefaultExchangeDirectory,
		"--work", DefaultWorkDirectory,
		"--home", DefaultHomeDirectory,
	}; !slices.Equal(got, want) {
		t.Fatalf("BuildExecArgs(unstaged) = %v, want %v", got, want)
	}

	if got, want := conn.BuildExecArgs("vm-1", true), []string{
		"exec", "-i", "vm-1",
		DefaultExchangeDirectory + "/machinist", "sandbox", "tart",
		"--exchange", DefaultExchangeDirectory,
		"--work", DefaultWorkDirectory,
		"--home", DefaultHomeDirectory,
	}; !slices.Equal(got, want) {
		t.Fatalf("BuildExecArgs(staged) = %v, want %v", got, want)
	}
}

func TestCheckRuntime(t *testing.T) {
	t.Run("non-darwin fails fast", func(t *testing.T) {
		conn := Connector{Config: config.Tart{Image: "machinist-base"}, goos: "linux"}
		if err := conn.CheckRuntime(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "requires macOS") {
			t.Fatalf("expected darwin error, got %v", err)
		}
	})

	t.Run("missing binary fails", func(t *testing.T) {
		conn := Connector{Config: config.Tart{Image: "machinist-base", Binary: "/nonexistent/tart-bin"}, goos: "darwin"}
		if err := conn.CheckRuntime(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not found error, got %v", err)
		}
	})

	t.Run("missing machinist_binary fails", func(t *testing.T) {
		fake := writeFakeTartScript(t, `echo '[{"Source":"local","Name":"machinist-base","State":"stopped"}]'`)
		conn := Connector{
			Config: config.Tart{
				Image:           "machinist-base",
				Binary:          fake,
				MachinistBinary: filepath.Join(t.TempDir(), "missing-machinist"),
			},
			goos: "darwin",
		}
		if err := conn.CheckRuntime(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "machinist_binary") {
			t.Fatalf("expected machinist_binary error, got %v", err)
		}
	})

	t.Run("missing local image fails", func(t *testing.T) {
		fake := writeFakeTartScript(t, `echo '[{"Source":"oci","Name":"machinist-base","State":"stopped"},{"Source":"local","Name":"other","State":"stopped"}]'`)
		conn := Connector{Config: config.Tart{Image: "machinist-base", Binary: fake}, goos: "darwin"}
		if err := conn.CheckRuntime(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "not found in local Tart storage") {
			t.Fatalf("expected missing base image error, got %v", err)
		}
	})

	t.Run("slots > 2 logs warning without failing", func(t *testing.T) {
		fake := writeFakeTartScript(t, `echo '[{"Source":"local","Name":"machinist-base","State":"stopped"}]'`)
		conn := Connector{Config: config.Tart{Image: "machinist-base", Binary: fake}, Slots: 3, goos: "darwin"}
		var log bytes.Buffer
		if err := conn.CheckRuntime(t.Context(), &log); err != nil {
			t.Fatalf("CheckRuntime() = %v", err)
		}
		if !strings.Contains(log.String(), "slots=3") || !strings.Contains(log.String(), "2 per host") {
			t.Fatalf("expected slots warning, got %q", log.String())
		}
	})
}

func TestSweepOrphansOnlyRemovesMatchingLocalVMs(t *testing.T) {
	stateDir := t.TempDir()
	logFile := filepath.Join(stateDir, "calls.log")
	runnerID := "aabbccdd"
	prefix := VMPrefix(runnerID)

	fake := writeFakeTartScript(t, fmt.Sprintf(`
case "$1" in
  list)
    cat <<'EOF'
[
  {"Source":"local","Name":"machinist-base","State":"stopped"},
  {"Source":"local","Name":"%srun1","State":"running"},
  {"Source":"local","Name":"%srun2","State":"stopped"},
  {"Source":"local","Name":"machinist-tart-11223344-other","State":"running"},
  {"Source":"oci","Name":"%sremote","State":"stopped"}
]
EOF
    ;;
  stop|delete)
    printf '%%s %%s\n' "$1" "$2" >> %q
    ;;
esac
`, prefix, prefix, prefix, logFile))

	conn := Connector{
		Config:   config.Tart{Image: "machinist-base", Binary: fake},
		RunnerID: runnerID,
	}
	var log bytes.Buffer
	removed, err := conn.SweepOrphans(t.Context(), &log)
	if err != nil {
		t.Fatalf("SweepOrphans = %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	calls, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	wantLines := []string{
		"stop " + prefix + "run1",
		"delete " + prefix + "run1",
		"delete " + prefix + "run2",
	}
	gotLines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if !slices.Equal(gotLines, wantLines) {
		t.Fatalf("calls = %v, want %v", gotLines, wantLines)
	}
}

func TestProbeHarnesses(t *testing.T) {
	stateDir := t.TempDir()
	logFile := filepath.Join(stateDir, "calls.log")

	fake := writeFakeTartScript(t, fmt.Sprintf(`
cmd="$1"
shift
printf '%%s %%s\n' "$cmd" "$*" >> %q
case "$cmd" in
  clone)
    ;;
  run)
    vm=""
    for a in "$@"; do vm="$a"; done
    touch %q/"$vm.running"
    while [ -f %q/"$vm.running" ]; do sleep 0.02; done
    ;;
  stop)
    rm -f %q/"$1.running"
    ;;
  delete)
    rm -f %q/"$1.running"
    ;;
  exec)
    vm="$1"
    shift
    if [ "$1" = "/usr/bin/true" ]; then
      exit 0
    fi
    printf 'codex\nclaude\ncodex\nunknown-tool\n'
    ;;
esac
`, logFile, stateDir, stateDir, stateDir, stateDir))

	conn := Connector{
		Config:       config.Tart{Image: "machinist-base", Binary: fake},
		RunnerID:     "abcd1234",
		pollInterval: 10 * time.Millisecond,
	}
	harnesses, err := conn.ProbeHarnesses(t.Context())
	if err != nil {
		t.Fatalf("ProbeHarnesses = %v", err)
	}
	if want := []string{"claude", "codex"}; !slices.Equal(harnesses, want) {
		t.Fatalf("harnesses = %v, want %v", harnesses, want)
	}
	callsBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(callsBytes)
	if !strings.Contains(calls, "clone machinist-base ") || !strings.Contains(calls, "delete ") {
		t.Fatalf("expected clone and delete in calls:\n%s", calls)
	}
}

func TestExecuteSecretIsolationReadinessAndResult(t *testing.T) {
	stateDir := t.TempDir()
	stdinDump := filepath.Join(stateDir, "stdin.json")
	argsDump := filepath.Join(stateDir, "exec-args.txt")
	reqCopy := filepath.Join(stateDir, "request-copy.json")
	attemptsFile := filepath.Join(stateDir, "ready-attempts")

	fake := writeFakeTartScript(t, fmt.Sprintf(`
cmd="$1"
shift
case "$cmd" in
  clone|set)
    ;;
  run)
    ex=""
    vm=""
    for a in "$@"; do
      case "$a" in
        --dir=exchange:*) ex="${a#--dir=exchange:}" ;;
      esac
      vm="$a"
    done
    printf '%%s' "$ex" > %q/exchange-path
    touch %q/"$vm.running"
    while [ -f %q/"$vm.running" ]; do sleep 0.02; done
    ;;
  stop|delete)
    rm -f %q/"$1.running"
    ;;
  exec)
    if [ "$1" = "-i" ]; then
      printf '%%s\n' "$@" > %q
      cat > %q
      ex="$(cat %q/exchange-path)"
      cp "$ex/request.json" %q
      printf '{"state":"succeeded","stages":[]}' > "$ex/result.json"
      exit 0
    fi
    # Simulate 2 failed readiness polls before succeeding.
    count=0
    if [ -f %q ]; then count=$(cat %q); fi
    count=$((count + 1))
    printf '%%s' "$count" > %q
    if [ "$count" -lt 3 ]; then exit 1; fi
    exit 0
    ;;
esac
`, stateDir, stateDir, stateDir, stateDir, argsDump, stdinDump, stateDir, reqCopy, attemptsFile, attemptsFile, attemptsFile))

	conn := Connector{
		Config:       config.Tart{Image: "machinist-base", Binary: fake},
		Env:          []string{"ANTHROPIC_API_KEY"},
		RunnerID:     "abcd1234",
		pollInterval: 10 * time.Millisecond,
		getenv: func(k string) string {
			switch k {
			case "GH_TOKEN":
				return "super-secret-gh"
			case "ANTHROPIC_API_KEY":
				return "super-secret-anthropic"
			}
			return ""
		},
	}

	req := runner.RunRequest{
		RunID:         testRunID,
		TicketID:      "t_1",
		Preset:        "default",
		Repository:    "owner/repo",
		Branch:        "machinist/t_1",
		GitHubToken:   "app-secret-token",
		TimeoutMillis: time.Minute.Milliseconds(),
		Steps:         []runner.Step{{Name: "ok", Run: "true"}},
	}

	result := conn.Execute(t.Context(), req, t.TempDir())
	if result.State != runner.StateSucceeded {
		t.Fatalf("result = %+v", result)
	}

	// Verify secrets were delivered via stdin JSON envelope.
	stdinBytes, err := os.ReadFile(stdinDump)
	if err != nil {
		t.Fatal(err)
	}
	var env SecretEnvelope
	if err := json.Unmarshal(stdinBytes, &env); err != nil {
		t.Fatalf("unmarshal stdin envelope: %v", err)
	}
	if env.Env["GH_TOKEN"] != "app-secret-token" {
		t.Fatalf("GH_TOKEN = %q, want app-secret-token", env.Env["GH_TOKEN"])
	}
	if env.Env["ANTHROPIC_API_KEY"] != "super-secret-anthropic" {
		t.Fatalf("ANTHROPIC_API_KEY = %q, want super-secret-anthropic", env.Env["ANTHROPIC_API_KEY"])
	}

	// Verify secrets never appeared in CLI args or request.json.
	argsText, _ := os.ReadFile(argsDump)
	reqText, _ := os.ReadFile(reqCopy)
	for _, secret := range []string{"app-secret-token", "super-secret-gh", "super-secret-anthropic"} {
		if strings.Contains(string(argsText), secret) {
			t.Fatalf("secret %q leaked into exec args: %s", secret, argsText)
		}
		if strings.Contains(string(reqText), secret) {
			t.Fatalf("secret %q leaked into request.json: %s", secret, reqText)
		}
	}
}

func TestExecuteFailsFastWhenVMCrashesDuringBoot(t *testing.T) {
	fake := writeFakeTartScript(t, `
case "$1" in
  clone|stop|delete) exit 0 ;;
  run)
    echo "virtualization failed" >&2
    exit 1
    ;;
  exec)
    exit 1
    ;;
esac
`)

	conn := Connector{
		Config:       config.Tart{Image: "machinist-base", Binary: fake},
		pollInterval: 10 * time.Millisecond,
		bootTimeout:  10 * time.Second,
		getenv:       func(string) string { return "tok" },
	}
	start := time.Now()
	result := conn.Execute(t.Context(), runner.RunRequest{
		RunID:         testRunID,
		TimeoutMillis: time.Minute.Milliseconds(),
		Steps:         []runner.Step{{Name: "ok", Run: "true"}},
	}, t.TempDir())
	if time.Since(start) > 5*time.Second {
		t.Fatalf("expected fast failure on VM crash, took %s", time.Since(start))
	}
	if result.State != runner.StateFailed || !strings.Contains(result.Error, "exited before guest agent became ready") {
		t.Fatalf("result = %+v", result)
	}
}

func TestExecuteCancellationAndTimeoutStopAndDeleteVM(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cancel    bool
		wantState runner.State
	}{
		{name: "cancel", cancel: true, wantState: runner.StateCancelled},
		{name: "timeout", cancel: false, wantState: runner.StateTimedOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			callsFile := filepath.Join(stateDir, "calls.log")
			execStarted := filepath.Join(stateDir, "exec-started")

			fake := writeFakeTartScript(t, fmt.Sprintf(`
cmd="$1"
shift
printf '%%s %%s\n' "$cmd" "$*" >> %q
case "$cmd" in
  clone) ;;
  run)
    vm=""
    for a in "$@"; do vm="$a"; done
    touch %q/"$vm.running"
    while [ -f %q/"$vm.running" ]; do sleep 0.02; done
    ;;
  stop|delete)
    rm -f %q/"$1.running"
    ;;
  exec)
    if [ "$1" = "-i" ]; then
      touch %q
      cat >/dev/null
      vm="$2"
      while [ -f %q/"$vm.running" ]; do sleep 0.02; done
      exit 1
    fi
    exit 0
    ;;
esac
`, callsFile, stateDir, stateDir, stateDir, execStarted, stateDir))

			conn := Connector{
				Config:         config.Tart{Image: "machinist-base", Binary: fake},
				RunnerID:       "abcd1234",
				pollInterval:   10 * time.Millisecond,
				setupAllowance: 150 * time.Millisecond,
				cancelGrace:    500 * time.Millisecond,
				getenv:         func(string) string { return "tok" },
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			req := runner.RunRequest{
				RunID:         testRunID,
				TimeoutMillis: 150,
				Steps:         []runner.Step{{Name: "wait", Run: "sleep 30"}},
			}
			if tc.cancel {
				req.TimeoutMillis = time.Minute.Milliseconds()
			}

			done := make(chan runner.RunResult, 1)
			go func() {
				done <- conn.Execute(ctx, req, t.TempDir())
			}()

			if tc.cancel {
				for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					if _, err := os.Stat(execStarted); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("exec never started")
					}
				}
				cancel()
			}

			var result runner.RunResult
			select {
			case result = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Execute did not return")
			}

			if result.State != tc.wantState {
				t.Fatalf("result = %+v, want state %s", result, tc.wantState)
			}
			callsBytes, err := os.ReadFile(callsFile)
			if err != nil {
				t.Fatal(err)
			}
			calls := string(callsBytes)
			if !strings.Contains(calls, "stop ") || !strings.Contains(calls, "delete ") {
				t.Fatalf("expected stop and delete calls:\n%s", calls)
			}
		})
	}
}

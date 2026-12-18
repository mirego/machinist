package tartrunner

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/runner"
)

func TestSandboxReadsSecretEnvelopeAndWritesResultAtomic(t *testing.T) {
	dir := t.TempDir()
	exchange := filepath.Join(dir, "exchange")
	work := filepath.Join(dir, "work")
	home := filepath.Join(dir, "home")
	out := filepath.Join(dir, "out")
	for _, d := range []string{exchange, work, home, out} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	req := runner.RunRequest{
		RunID:         "run_0123456789abcdef01234567",
		TicketID:      "t_1",
		Preset:        "default",
		Repository:    "owner/repo",
		Branch:        "machinist/t_1",
		TimeoutMillis: time.Minute.Milliseconds(),
		Steps: []runner.Step{
			{
				Name: "env-check",
				Run:  "env > " + filepath.Join(out, "env.txt") + " && echo ok > \"$MACHINIST_DIR/result.md\"",
			},
		},
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(exchange, "request.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}

	envelope, err := json.Marshal(SecretEnvelope{
		Env: map[string]string{
			"GH_TOKEN":          "secret-gh-token",
			"ANTHROPIC_API_KEY": "secret-anthropic-key",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := Sandbox(t.Context(), bytes.NewReader(envelope), exchange, work, home); err != nil {
		t.Fatalf("Sandbox() = %v", err)
	}

	// Ensure temporary atomic write file was renamed away.
	if _, err := os.Stat(filepath.Join(exchange, "result.json.tmp")); !os.IsNotExist(err) {
		t.Fatalf("expected result.json.tmp to be removed, stat err = %v", err)
	}

	resultBytes, err := os.ReadFile(filepath.Join(exchange, "result.json"))
	if err != nil {
		t.Fatalf("read result.json: %v", err)
	}
	var result runner.RunResult
	if err := json.Unmarshal(resultBytes, &result); err != nil {
		t.Fatalf("unmarshal result.json: %v", err)
	}
	if result.State != runner.StateSucceeded {
		t.Fatalf("result.State = %q, error = %q", result.State, result.Error)
	}

	envOutput, err := os.ReadFile(filepath.Join(out, "env.txt"))
	if err != nil {
		t.Fatalf("read env.txt: %v", err)
	}
	envText := string(envOutput)
	for _, want := range []string{
		"GH_TOKEN=secret-gh-token",
		"ANTHROPIC_API_KEY=secret-anthropic-key",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"CODEX_HOME=" + filepath.Join(home, ".codex"),
	} {
		if !strings.Contains(envText, want) {
			t.Fatalf("expected %q in step environment:\n%s", want, envText)
		}
	}
	var pathLine string
	for _, line := range strings.Split(envText, "\n") {
		if strings.HasPrefix(line, "PATH=") {
			pathLine = strings.TrimPrefix(line, "PATH=")
			break
		}
	}
	for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if !strings.Contains(pathLine, dir) {
			t.Fatalf("expected %q in PATH=%q", dir, pathLine)
		}
	}
}

func TestReadSecretEnvelope(t *testing.T) {
	t.Run("empty stdin allowed", func(t *testing.T) {
		env, err := readSecretEnvelope(strings.NewReader("   \n"))
		if err != nil {
			t.Fatalf("readSecretEnvelope: %v", err)
		}
		if len(env.Env) != 0 {
			t.Fatalf("Env = %v, want empty", env.Env)
		}
	})

	t.Run("nil stdin allowed", func(t *testing.T) {
		env, err := readSecretEnvelope(nil)
		if err != nil {
			t.Fatalf("readSecretEnvelope: %v", err)
		}
		if len(env.Env) != 0 {
			t.Fatalf("Env = %v, want empty", env.Env)
		}
	})

	t.Run("oversized envelope rejected", func(t *testing.T) {
		oversized := `{"env":{"K":"` + strings.Repeat("a", maxSecretEnvelopeBytes) + `"}}`
		if _, err := readSecretEnvelope(strings.NewReader(oversized)); err == nil || !strings.Contains(err.Error(), "size limit") {
			t.Fatalf("expected size limit error, got %v", err)
		}
	})

	t.Run("malformed JSON rejected", func(t *testing.T) {
		if _, err := readSecretEnvelope(strings.NewReader("{bad json")); err == nil || !strings.Contains(err.Error(), "decode secret envelope") {
			t.Fatalf("expected decode error, got %v", err)
		}
	})
}

func TestAugmentPathNoDuplicates(t *testing.T) {
	got := augmentPath("/usr/bin:/opt/homebrew/bin:/bin:/usr/bin", "/opt/homebrew/bin", "/usr/local/bin")
	want := "/usr/local/bin:/usr/bin:/opt/homebrew/bin:/bin"
	if got != want {
		t.Fatalf("augmentPath = %q, want %q", got, want)
	}
}

type fakeSyncer struct {
	err error
}

func (f fakeSyncer) Sync() error {
	return f.err
}

func TestSyncExchangeFileToleratesFilesystemsWithoutFsync(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ENOTTY, syscall.ENOTSUP, syscall.EINVAL} {
		err := &os.PathError{Op: "sync", Path: DefaultExchangeDirectory + "/result.json.tmp", Err: errno}
		if got := syncExchangeFile(fakeSyncer{err: err}); got != nil {
			t.Fatalf("%v: got %v, want nil", errno, got)
		}
	}
}

func TestSyncExchangeFileReportsRealFailures(t *testing.T) {
	for _, failure := range []error{
		&os.PathError{Op: "sync", Path: "result.json.tmp", Err: syscall.EIO},
		&os.PathError{Op: "sync", Path: "result.json.tmp", Err: syscall.ENOSPC},
		errors.New("disk on fire"),
	} {
		if got := syncExchangeFile(fakeSyncer{err: failure}); !errors.Is(got, failure) {
			t.Fatalf("got %v, want %v", got, failure)
		}
	}
}

func TestSyncExchangeFileSyncsARealFile(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "result.json.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syncExchangeFile(file); err != nil {
		t.Fatal(err)
	}
}

func TestWriteResultAtomicPublishesWhenFsyncIsUnsupported(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "result.json")
	if err := writeResultAtomic(path, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "{}" {
		t.Fatalf("result = %q, %v", body, err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temporary result left behind: %v", err)
	}
}

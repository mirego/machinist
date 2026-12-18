// Package tartrunner runs the steps of one job per ephemeral macOS VM managed
// by the `tart` CLI.
package tartrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/owainlewis/machinist/internal/runner"
)

const (
	// DefaultExchangeDirectory is the VirtioFS mount point for `--dir=exchange:...`
	// inside a macOS Tart guest.
	DefaultExchangeDirectory = "/Volumes/My Shared Files/exchange"
	// DefaultWorkDirectory holds the per-run workspace and control directories on
	// the guest's local APFS disk.
	DefaultWorkDirectory = "/tmp/machinist/work"
	// DefaultHomeDirectory is the isolated per-run home directory on guest APFS.
	DefaultHomeDirectory = "/tmp/machinist/home"

	// maxRequestBytes bounds request.json inside the sandbox: 4 MiB of factory
	// files plus a 4 MiB raw checkpoint (~5.33 MiB base64 in JSON) and headroom.
	maxRequestBytes = 16 << 20
	// maxSecretEnvelopeBytes bounds the JSON secret envelope delivered over stdin.
	maxSecretEnvelopeBytes = 256 << 10
)

var guestExtraPathEntries = []string{"/opt/homebrew/bin", "/usr/local/bin"}

// SecretEnvelope carries runtime secrets (GH_TOKEN and forwarded host env vars)
// from the host connector to `machinist sandbox tart` over stdin so secrets
// never appear in request.json, VirtioFS files, or command-line arguments.
type SecretEnvelope struct {
	Env map[string]string `json:"env,omitempty"`
}

// Sandbox executes one run inside an ephemeral Tart macOS VM. It reads an
// optional JSON SecretEnvelope from stdin, reads request.json from exchange,
// runs all steps in work with an isolated home, writes result.json atomically,
// and returns so `tart exec` exits cleanly.
func Sandbox(ctx context.Context, stdin io.Reader, exchange, work, home string) error {
	envelope, err := readSecretEnvelope(stdin)
	if err != nil {
		return err
	}
	request, err := readRequest(exchange)
	if err != nil {
		return err
	}
	result := runRequest(ctx, request, envelope, exchange, work, home)
	body, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode sandbox result: %w", err)
	}
	return writeResultAtomic(filepath.Join(exchange, "result.json"), body)
}

func readSecretEnvelope(input io.Reader) (SecretEnvelope, error) {
	if input == nil {
		return SecretEnvelope{}, nil
	}
	body, err := io.ReadAll(io.LimitReader(input, maxSecretEnvelopeBytes+1))
	if err != nil {
		return SecretEnvelope{}, fmt.Errorf("read secret envelope: %w", err)
	}
	if len(body) > maxSecretEnvelopeBytes {
		return SecretEnvelope{}, errors.New("secret envelope exceeds size limit")
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return SecretEnvelope{}, nil
	}
	var envelope SecretEnvelope
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return SecretEnvelope{}, fmt.Errorf("decode secret envelope: %w", err)
	}
	return envelope, nil
}

func readRequest(exchange string) (runner.RunRequest, error) {
	file, err := os.Open(filepath.Join(exchange, "request.json"))
	if err != nil {
		return runner.RunRequest{}, fmt.Errorf("read sandbox request: %w", err)
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxRequestBytes+1))
	if err != nil {
		return runner.RunRequest{}, fmt.Errorf("read sandbox request: %w", err)
	}
	if len(body) > maxRequestBytes {
		return runner.RunRequest{}, errors.New("sandbox request exceeds size limit")
	}
	var request runner.RunRequest
	if err := json.Unmarshal(body, &request); err != nil {
		return runner.RunRequest{}, fmt.Errorf("decode sandbox request: %w", err)
	}
	return request, nil
}

func runRequest(ctx context.Context, request runner.RunRequest, envelope SecretEnvelope, exchange, work, home string) runner.RunResult {
	failure := func(err error) runner.RunResult {
		state := runner.StateFailed
		if ctx.Err() != nil {
			state = runner.StateCancelled
		}
		return runner.RunResult{State: state, Error: err.Error()}
	}
	merged := mergeEnvironment(os.Environ(), envelope.Env)
	token, err := runner.RunToken(request, envValue(merged, "GH_TOKEN"))
	if err != nil {
		return failure(err)
	}
	workspace, err := runner.PrepareWorkspace(runner.WorkspaceOptions{
		Request:     request,
		Root:        work,
		GitHubToken: token,
		Environment: stepEnvironment(merged, home),
		Home:        home,
	})
	if err != nil {
		return failure(err)
	}
	return runner.RunSteps(ctx, request, workspace, filepath.Join(exchange, "runtime"))
}

func mergeEnvironment(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return append([]string(nil), base...)
	}
	env := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		if _, replaced := overrides[name]; replaced {
			continue
		}
		env = append(env, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		env = append(env, k+"="+overrides[k])
	}
	return env
}

func envValue(environ []string, name string) string {
	prefix := name + "="
	for i := len(environ) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(environ[i], prefix); ok {
			return value
		}
	}
	return ""
}

// stepEnvironment sanitizes the guest environment, ensures Homebrew and
// /usr/local/bin are present on PATH, and sets isolated git and Codex defaults.
func stepEnvironment(environ []string, home string) []string {
	skip := map[string]struct{}{
		"HOME":                {},
		"GH_TOKEN":            {},
		"GITHUB_TOKEN":        {},
		"GIT_CONFIG_GLOBAL":   {},
		"GIT_CONFIG_NOSYSTEM": {},
		"GIT_TERMINAL_PROMPT": {},
		"CODEX_HOME":          {},
	}
	kept := make([]string, 0, len(environ)+5)
	var currentPath string
	hasPath := false
	for _, entry := range runner.SanitizedEnvironment(environ) {
		name, value, _ := strings.Cut(entry, "=")
		if _, unwanted := skip[name]; unwanted {
			continue
		}
		if name == "PATH" {
			currentPath = value
			hasPath = true
			continue
		}
		kept = append(kept, entry)
	}
	if !hasPath {
		currentPath = ""
	}
	kept = append(kept,
		"PATH="+augmentPath(currentPath, guestExtraPathEntries...),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"CODEX_HOME="+filepath.Join(home, ".codex"),
	)
	return kept
}

// augmentPath prepends extra directories to pathValue without duplicating
// entries that are already present.
func augmentPath(pathValue string, extra ...string) string {
	existing := []string{}
	seen := map[string]struct{}{}
	for _, part := range filepath.SplitList(pathValue) {
		if part == "" {
			continue
		}
		if _, dup := seen[part]; dup {
			continue
		}
		seen[part] = struct{}{}
		existing = append(existing, part)
	}
	result := make([]string, 0, len(extra)+len(existing))
	for _, dir := range extra {
		if dir == "" {
			continue
		}
		if _, dup := seen[dir]; dup {
			continue
		}
		seen[dir] = struct{}{}
		result = append(result, dir)
	}
	result = append(result, existing...)
	return strings.Join(result, string(os.PathListSeparator))
}

type syncer interface {
	Sync() error
}

func syncExchangeFile(file *os.File) error {
	return syncWithFallback(file, func() error {
		return syscall.Fsync(int(file.Fd()))
	})
}

func syncWithFallback(file syncer, fsync func() error) error {
	err := file.Sync()
	if errors.Is(err, syscall.ENOTTY) {
		err = fsync()
	}
	if errors.Is(err, syscall.ENOTTY) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}

func writeResultAtomic(path string, body []byte) error {
	temporary := path + ".tmp"
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create sandbox result: %w", err)
	}
	_, writeErr := file.Write(body)
	syncErr := syncExchangeFile(file)
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = os.Remove(temporary)
		return fmt.Errorf("write sandbox result: %w", err)
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return fmt.Errorf("publish sandbox result: %w", err)
	}
	return nil
}

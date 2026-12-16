// Package dockersandboxrunner runs the steps of one job per ephemeral Docker
// Sandbox managed by the `sbx` CLI.
package dockersandboxrunner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/owainlewis/machinist/internal/config"
	"github.com/owainlewis/machinist/internal/dockerrunner"
	"github.com/owainlewis/machinist/internal/githubapp"
	"github.com/owainlewis/machinist/internal/harness"
	"github.com/owainlewis/machinist/internal/protocol"
	"github.com/owainlewis/machinist/internal/runner"
)

const (
	defaultSetupAllowance = 2 * time.Minute
	defaultCancelGrace    = 5 * time.Second
	cleanupTimeout        = 30 * time.Second
	runtimeCheckTimeout   = 30 * time.Second
	probeTimeout          = 2 * time.Minute
	createTimeout         = 2 * time.Minute
	defaultTailInterval   = 100 * time.Millisecond
	maxResultBytes        = 1<<20 + 3*protocol.MaxPatchBytes
	maxEventLineBytes     = 1 << 20
	maxDiagnosticBytes    = 4096
	sandboxNamePrefix     = "machinist-sbx-"
	mountedBinaryName     = "machinist"
)

// RunDirs holds the isolated per-run host directories mounted into a sandbox.
type RunDirs struct {
	Root      string
	Workspace string
	Control   string
	Home      string
	Exchange  string
}

type sandboxProcess interface {
	Wait() error
	Kill() error
	Stderr() string
}

type execProcess struct {
	cmd    *exec.Cmd
	stderr *cappedBuffer
}

func (p *execProcess) Wait() error { return p.cmd.Wait() }

func (p *execProcess) Kill() error {
	if p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

func (p *execProcess) Stderr() string { return strings.TrimSpace(p.stderr.String()) }

// Connector runs each job in its own ephemeral Docker Sandbox via `sbx`.
type Connector struct {
	Config config.DockerSandbox
	// Env names the host environment variables forwarded into each sandbox.
	Env []string
	// RunnerID scopes sandbox names and startup orphan sweeps to this runner
	// instance so co-located runners never affect each other's sandboxes.
	RunnerID string

	// Test hooks. Production code leaves these nil.
	runCmd         func(ctx context.Context, env []string, limit int, args ...string) ([]byte, error)
	startExec      func(env []string, args ...string) (sandboxProcess, error)
	getenv         func(string) string
	hostEnv        func() []string
	tailInterval   time.Duration
	setupAllowance time.Duration
	cancelGrace    time.Duration
}

func (c Connector) binary() string {
	if b := strings.TrimSpace(c.Config.Binary); b != "" {
		return b
	}
	return "sbx"
}

func (c Connector) getEnv(name string) string {
	if c.getenv != nil {
		return c.getenv(name)
	}
	return os.Getenv(name)
}

func (c Connector) baseEnv() []string {
	if c.hostEnv != nil {
		return c.hostEnv()
	}
	return os.Environ()
}

func (c Connector) command(ctx context.Context, env []string, limit int, args ...string) ([]byte, error) {
	if c.runCmd != nil {
		return c.runCmd(ctx, env, limit, args...)
	}
	cmd := exec.CommandContext(ctx, c.binary(), args...)
	if env != nil {
		cmd.Env = env
	}
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{writer: &out, remaining: limit}
	var stderr cappedBuffer
	stderr.limit = maxDiagnosticBytes
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("sbx command interrupted: %w", ctx.Err())
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(out.String())
		}
		if detail != "" {
			return nil, fmt.Errorf("%w: %s", err, detail)
		}
		return nil, err
	}
	return out.Bytes(), nil
}

func (c Connector) startCommand(env []string, args ...string) (sandboxProcess, error) {
	if c.startExec != nil {
		return c.startExec(env, args...)
	}
	cmd := exec.Command(c.binary(), args...)
	cmd.Env = env
	stderr := &cappedBuffer{limit: maxDiagnosticBytes}
	cmd.Stdout = io.Discard
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execProcess{cmd: cmd, stderr: stderr}, nil
}

// RunnerID derives a short, deterministic, host-local identifier for a Docker
// Sandbox runner from its data directory.
func RunnerID(dataDirectory string) string {
	trimmed := strings.TrimSpace(dataDirectory)
	if trimmed == "" {
		return ""
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		trimmed = abs
	} else {
		trimmed = filepath.Clean(trimmed)
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:4])
}

// SandboxPrefix returns the name prefix for sandboxes owned by runnerID.
func SandboxPrefix(runnerID string) string {
	id := strings.TrimSpace(runnerID)
	if id == "" {
		return sandboxNamePrefix
	}
	return sandboxNamePrefix + id + "-"
}

// SandboxName returns a deterministic, sbx-safe sandbox name for a run ID.
// sbx sandbox names allow letters, numbers, hyphens, and periods.
func SandboxName(runnerID, runID string) string {
	sanitized := sanitizeName(runID)
	return SandboxPrefix(runnerID) + sanitized
}

func sanitizeName(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "run"
	}
	return out
}

type diagnoseReport struct {
	Summary struct {
		Fail int `json:"fail"`
	} `json:"summary"`
	Checks []struct {
		Name    string `json:"name"`
		Status  string `json:"status"`
		Message string `json:"message"`
	} `json:"checks"`
}

// CheckRuntime verifies that the `sbx` CLI is installed and its daemon is healthy.
func (c Connector) CheckRuntime(ctx context.Context, _ io.Writer) error {
	cfg := c.Config.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return err
	}
	if cfg.MachinistBinary != "" {
		info, err := os.Stat(cfg.MachinistBinary)
		if err != nil {
			return fmt.Errorf("docker_sandbox.machinist_binary: %w", err)
		}
		if info.IsDir() {
			return fmt.Errorf("docker_sandbox.machinist_binary: %q is a directory", cfg.MachinistBinary)
		}
	}
	checkCtx, cancel := context.WithTimeout(ctx, runtimeCheckTimeout)
	defer cancel()
	out, err := c.command(checkCtx, nil, 1<<20, "diagnose", "--json")
	if err != nil {
		return fmt.Errorf("sbx is not ready: %w (ensure Docker Sandboxes is installed and running)", err)
	}
	var report diagnoseReport
	if err := json.Unmarshal(bytes.TrimSpace(out), &report); err != nil {
		return fmt.Errorf("parse sbx diagnose output: %w", err)
	}
	var failures []string
	for _, check := range report.Checks {
		if strings.EqualFold(check.Status, "fail") {
			failures = append(failures, fmt.Sprintf("%s: %s", check.Name, check.Message))
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("sbx diagnose reported failures: %s", strings.Join(failures, "; "))
	}
	return nil
}

// ProbeHarnesses boots a short-lived sandbox to discover which supported coding
// harnesses are installed on PATH inside the configured agent/template.
func (c Connector) ProbeHarnesses(ctx context.Context) ([]string, error) {
	cfg := c.Config.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	probeName := SandboxPrefix(c.RunnerID) + "probe-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	createArgs := c.buildCreateArgs(probeName, nil)
	if _, err := c.command(probeCtx, nil, 64<<10, createArgs...); err != nil {
		return nil, fmt.Errorf("create probe sandbox: %w", err)
	}
	defer func() {
		_, _ = c.removeSandbox(probeName)
	}()

	names := harness.Names()
	script := fmt.Sprintf(`for h in %s; do if command -v "$h" >/dev/null 2>&1; then printf '%%s\n' "$h"; fi; done`, strings.Join(names, " "))
	out, err := c.command(probeCtx, nil, 64<<10, "exec", probeName, "sh", "-c", script)
	if err != nil {
		return nil, fmt.Errorf("probe harnesses in sandbox: %w", err)
	}
	seen := make(map[string]struct{})
	found := []string{}
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if _, ok := harness.Find(name); !ok {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		found = append(found, name)
	}
	slices.Sort(found)
	return found, nil
}

// BuildCreateArgs assembles the `sbx create` arguments for a run sandbox.
// The primary workspace directory is mounted at its host path (required by sbx),
// and the run root (containing workspace/ and control/), home, and exchange are
// mounted at deterministic container paths.
func (c Connector) BuildCreateArgs(sandboxName string, dirs RunDirs) []string {
	mounts := []string{
		dirs.Workspace,
		dirs.Root + ":" + dockerrunner.WorkDirectory,
		dirs.Home + ":" + dockerrunner.HomeDirectory,
		dirs.Exchange + ":" + dockerrunner.ExchangeDirectory,
	}
	return c.buildCreateArgs(sandboxName, mounts)
}

func (c Connector) buildCreateArgs(sandboxName string, mounts []string) []string {
	cfg := c.Config.WithDefaults()
	args := []string{"create", "--name", sandboxName, "--no-progress"}
	if cfg.Template != "" {
		args = append(args, "--template", cfg.Template)
	}
	if cfg.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(cfg.CPUs))
	}
	if cfg.Memory != "" {
		args = append(args, "--memory", cfg.Memory)
	}
	for _, kit := range cfg.Kits {
		args = append(args, "--kit", kit)
	}
	args = append(args, cfg.Agent)
	args = append(args, mounts...)
	return args
}

// BuildExecArgs assembles the `sbx exec` arguments and process environment to
// run `machinist sandbox docker` inside the created sandbox.
func (c Connector) BuildExecArgs(sandboxName string, _ RunDirs, token string, hasMountedBinary bool) ([]string, []string) {
	args := []string{
		"exec",
		"-w", dockerrunner.WorkDirectory + "/workspace",
		"-e", "HOME=" + dockerrunner.HomeDirectory,
		"-e", "CODEX_HOME=" + dockerrunner.HomeDirectory + "/.codex",
		"-e", "GIT_CONFIG_GLOBAL=/dev/null",
		"-e", "GIT_CONFIG_NOSYSTEM=1",
		"-e", "GIT_TERMINAL_PROMPT=0",
	}

	overrides := map[string]string{}
	if token != "" {
		args = append(args, "-e", "GH_TOKEN")
		overrides["GH_TOKEN"] = token
	}
	seenEnv := map[string]struct{}{"GH_TOKEN": {}, "GITHUB_TOKEN": {}}
	for _, name := range c.Env {
		if _, dup := seenEnv[name]; dup {
			continue
		}
		seenEnv[name] = struct{}{}
		if value := c.getEnv(name); value != "" {
			args = append(args, "-e", name)
			overrides[name] = value
		}
	}

	machinistBin := "machinist"
	if hasMountedBinary {
		machinistBin = path.Join(dockerrunner.ExchangeDirectory, mountedBinaryName)
	}
	args = append(args, sandboxName, machinistBin, "sandbox", "docker")
	return args, mergeEnv(c.baseEnv(), overrides)
}

func mergeEnv(base []string, overrides map[string]string) []string {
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

func stateFor(ctx context.Context) runner.State {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return runner.StateCancelled
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return runner.StateTimedOut
	}
	return runner.StateFailed
}

// Execute runs one request in a fresh ephemeral Docker Sandbox, streams live
// events from the mounted exchange directory to dataDirectory/runs/<id>, and
// removes both the sandbox and isolated per-run host directories on completion.
func (c Connector) Execute(ctx context.Context, request runner.RunRequest, dataDirectory string) runner.RunResult {
	failure := func(err error) runner.RunResult {
		return runner.RunResult{State: stateFor(ctx), Error: err.Error()}
	}
	if !runner.ValidRunID(request.RunID) {
		return failure(fmt.Errorf("invalid run ID %q", request.RunID))
	}
	cfg := c.Config.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return failure(err)
	}
	timeout := time.Duration(request.TimeoutMillis) * time.Millisecond
	if timeout <= 0 {
		timeout = time.Hour
	}
	if request.GitHubToken != "" && timeout > githubapp.TokenLifetime {
		return failure(fmt.Errorf("the run timeout of %s is longer than the one GitHub App token a Docker Sandbox run keeps, which lasts %s; set the preset's timeout or run_timeout to %s or less", timeout, githubapp.TokenLifetime, githubapp.TokenLifetime))
	}
	token, err := runner.RunToken(request, c.getEnv("GH_TOKEN"))
	if err != nil {
		return failure(err)
	}
	if ctx.Err() != nil {
		return failure(ctx.Err())
	}

	root := filepath.Join(dataDirectory, "work", request.RunID)
	dirs, err := prepareRunDirs(root)
	if err != nil {
		return failure(err)
	}
	defer os.RemoveAll(root)

	hasMountedBinary := false
	if cfg.MachinistBinary != "" {
		dst := filepath.Join(dirs.Exchange, mountedBinaryName)
		if err := copyExecutable(cfg.MachinistBinary, dst); err != nil {
			return failure(fmt.Errorf("stage machinist binary: %w", err))
		}
		hasMountedBinary = true
	}

	exchangeRoot, err := os.OpenRoot(dirs.Exchange)
	if err != nil {
		return failure(fmt.Errorf("open exchange root: %w", err))
	}
	defer exchangeRoot.Close()

	// Strip GitHubToken before writing request.json so tokens never touch disk.
	storedRequest := request
	storedRequest.GitHubToken = ""
	requestBody, err := json.Marshal(storedRequest)
	if err != nil {
		return failure(fmt.Errorf("encode run request: %w", err))
	}
	if err := os.WriteFile(filepath.Join(dirs.Exchange, "request.json"), requestBody, 0o600); err != nil {
		return failure(fmt.Errorf("write run request: %w", err))
	}

	allowance := c.setupAllowance
	if allowance <= 0 {
		allowance = defaultSetupAllowance
	}
	cancelGrace := c.cancelGrace
	if cancelGrace <= 0 {
		cancelGrace = defaultCancelGrace
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout+allowance)
	defer cancel()

	runConnector := c
	if strings.TrimSpace(runConnector.RunnerID) == "" && dataDirectory != "" {
		runConnector.RunnerID = RunnerID(dataDirectory)
	}
	sandboxName := SandboxName(runConnector.RunnerID, request.RunID)

	createCtx, createCancel := context.WithTimeout(runCtx, createTimeout)
	createArgs := runConnector.BuildCreateArgs(sandboxName, dirs)
	_, createErr := runConnector.command(createCtx, nil, 64<<10, createArgs...)
	createCancel()
	if createErr != nil {
		_, _ = runConnector.removeSandbox(sandboxName)
		return runner.RunResult{State: stateFor(runCtx), Error: fmt.Sprintf("create docker sandbox: %v", createErr)}
	}
	defer func() {
		_, _ = runConnector.removeSandbox(sandboxName)
	}()

	relEvents := path.Join("runtime", "runs", request.RunID, "events.jsonl")
	dstEvents := filepath.Join(dataDirectory, "runs", request.RunID, "events.jsonl")
	stopTail := runConnector.startEventTailer(exchangeRoot, relEvents, dstEvents)

	execArgs, cmdEnv := runConnector.BuildExecArgs(sandboxName, dirs, token, hasMountedBinary)
	proc, err := runConnector.startCommand(cmdEnv, execArgs...)
	if err != nil {
		stopTail()
		return failure(fmt.Errorf("start docker sandbox exec: %w", err))
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- proc.Wait()
	}()

	var waitErr error
	select {
	case waitErr = <-waitDone:
	case <-runCtx.Done():
		_, rmErr := runConnector.removeSandbox(sandboxName)
		select {
		case <-waitDone:
		case <-time.After(cancelGrace):
			_ = proc.Kill()
			<-waitDone
		}
		stopTail()
		errText := runCtx.Err().Error()
		if errors.Is(runCtx.Err(), context.Canceled) {
			errText = "run cancelled"
		} else if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			errText = fmt.Sprintf("docker sandbox exceeded timeout %s", timeout+allowance)
		}
		if rmErr != nil {
			errText = strings.TrimSpace(errText + " " + rmErr.Error())
		}
		return runner.RunResult{State: stateFor(runCtx), Error: errText}
	}

	stopTail()

	result, readErr := readResultFile(exchangeRoot, "result.json")
	if readErr == nil {
		return result
	}
	var parts []string
	if waitErr != nil {
		parts = append(parts, fmt.Sprintf("docker sandbox exec failed: %v", waitErr))
	} else {
		parts = append(parts, fmt.Sprintf("read sandbox result: %v", readErr))
	}
	if detail := proc.Stderr(); detail != "" {
		parts = append(parts, detail)
	}
	return runner.RunResult{State: stateFor(runCtx), Error: strings.Join(parts, ": ")}
}

func prepareRunDirs(root string) (RunDirs, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return RunDirs{}, fmt.Errorf("resolve run root: %w", err)
	}
	if err := os.MkdirAll(absRoot, 0o700); err != nil {
		return RunDirs{}, fmt.Errorf("create run root: %w", err)
	}
	// Resolve symlinks (e.g. /var -> /private/var on macOS) so host path matches
	// what sbx mounts inside the sandbox.
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}
	workRoot := filepath.Join(absRoot, "work")
	dirs := RunDirs{
		Root:      workRoot,
		Workspace: filepath.Join(workRoot, "workspace"),
		Control:   filepath.Join(workRoot, "control"),
		Home:      filepath.Join(absRoot, "home"),
		Exchange:  filepath.Join(absRoot, "exchange"),
	}
	for _, dir := range []string{dirs.Root, dirs.Workspace, dirs.Control, dirs.Home, dirs.Exchange} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return RunDirs{}, fmt.Errorf("create run directory %q: %w", dir, err)
		}
	}
	return dirs, nil
}

func copyExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	return errors.Join(copyErr, closeErr)
}

// SweepOrphans removes Docker Sandboxes left behind by a previous crashed
// instance of this runner. Only sandboxes matching this runner's prefix are removed.
func (c Connector) SweepOrphans(ctx context.Context, log io.Writer) ([]string, error) {
	runnerID := strings.TrimSpace(c.RunnerID)
	if runnerID == "" {
		return nil, nil
	}
	prefix := SandboxPrefix(runnerID)
	listCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	out, err := c.command(listCtx, nil, 1<<20, "ls", "-q")
	if err != nil {
		return nil, fmt.Errorf("list orphaned docker sandboxes: %w", err)
	}
	seen := make(map[string]struct{})
	var candidates []string
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if !strings.HasPrefix(name, prefix) || strings.ContainsAny(name, " \t\r\n") {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		candidates = append(candidates, name)
	}
	var removed []string
	var errs []error
	for _, name := range candidates {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		didRemove, rmErr := c.removeSandboxContext(ctx, name)
		if rmErr != nil {
			errs = append(errs, rmErr)
			continue
		}
		if didRemove {
			removed = append(removed, name)
			if log != nil {
				fmt.Fprintf(log, "machinist: removed orphaned docker sandbox %s\n", name)
			}
		}
	}
	return removed, errors.Join(errs...)
}

func (c Connector) removeSandbox(name string) (bool, error) {
	return c.removeSandboxContext(context.Background(), name)
}

func (c Connector) removeSandboxContext(ctx context.Context, name string) (bool, error) {
	cleanup, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	_, err := c.command(cleanup, nil, 64<<10, "rm", "--force", name)
	if err == nil {
		return true, nil
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "not found") || strings.Contains(lower, "no such sandbox") || strings.Contains(lower, "does not exist") {
		return false, nil
	}
	return false, fmt.Errorf("docker sandbox %s may still be running; remove it with sbx rm --force %s", name, name)
}

func openRegularFileInRoot(root *os.Root, relPath string) (*os.File, os.FileInfo, error) {
	file, err := root.OpenFile(relPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	fInfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !fInfo.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, fmt.Errorf("%s is not a regular file", relPath)
	}
	parts := strings.Split(relPath, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		info, err := root.Lstat(prefix)
		if err != nil {
			_ = file.Close()
			return nil, nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			_ = file.Close()
			return nil, nil, fmt.Errorf("%s traverses a symbolic link", relPath)
		}
		if i < len(parts)-1 {
			if !info.IsDir() {
				_ = file.Close()
				return nil, nil, fmt.Errorf("%s parent is not a directory", relPath)
			}
		} else {
			if !info.Mode().IsRegular() || !os.SameFile(info, fInfo) {
				_ = file.Close()
				return nil, nil, fmt.Errorf("%s changed or is not a regular file", relPath)
			}
		}
	}
	return file, fInfo, nil
}

func readResultFile(exchangeRoot *os.Root, relPath string) (runner.RunResult, error) {
	file, _, err := openRegularFileInRoot(exchangeRoot, relPath)
	if err != nil {
		return runner.RunResult{}, err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxResultBytes+1))
	if err != nil {
		return runner.RunResult{}, err
	}
	if len(body) > maxResultBytes {
		return runner.RunResult{}, errors.New("sandbox result exceeds size limit")
	}
	var result runner.RunResult
	if err := json.Unmarshal(body, &result); err != nil {
		return runner.RunResult{}, err
	}
	return result, nil
}

func (c Connector) startEventTailer(exchangeRoot *os.Root, relSrc, dst string) func() {
	interval := c.tailInterval
	if interval <= 0 {
		interval = defaultTailInterval
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	var offset, written int64
	drain := func() {
		forwardEventsWithLimit(exchangeRoot, relSrc, dst, &offset, &written, runner.MaxEventLogBytes, maxEventLineBytes)
	}
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				drain()
				return
			case <-ticker.C:
				drain()
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
		})
	}
}

func forwardEventsWithLimit(exchangeRoot *os.Root, relSrc, dst string, offset, written *int64, maxBytes, maxLine int64) {
	if *written >= maxBytes {
		return
	}
	file, info, err := openRegularFileInRoot(exchangeRoot, relSrc)
	if err != nil {
		return
	}
	defer file.Close()
	if info.Size() <= *offset {
		return
	}
	if _, err := file.Seek(*offset, io.SeekStart); err != nil {
		return
	}
	remaining := maxBytes - *written
	limited := io.LimitReader(file, remaining+1)
	reader := bufio.NewReaderSize(limited, 64<<10)
	var batch bytes.Buffer
	nextOffset := *offset
	nextWritten := *written
	capped := false
	for {
		lineBudget := maxBytes - nextWritten
		if lineBudget <= 0 {
			capped = true
			break
		}
		if maxLine > 0 && lineBudget > maxLine {
			lineBudget = maxLine
		}
		line, complete, exceeded := readBoundedLine(reader, lineBudget)
		if exceeded {
			capped = true
			break
		}
		if !complete {
			break
		}
		if !json.Valid(line) {
			nextOffset += int64(len(line))
			continue
		}
		if nextWritten+int64(len(line)) > maxBytes {
			capped = true
			break
		}
		batch.Write(line)
		nextOffset += int64(len(line))
		nextWritten += int64(len(line))
		if nextWritten >= maxBytes {
			capped = true
			break
		}
	}
	if batch.Len() == 0 {
		*offset = nextOffset
		if capped {
			*written = maxBytes
		}
		return
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	n, writeErr := out.Write(batch.Bytes())
	closeErr := out.Close()
	if writeErr == nil && closeErr == nil && n == batch.Len() {
		*offset = nextOffset
		if capped {
			*written = maxBytes
		} else {
			*written = nextWritten
		}
	}
}

func readBoundedLine(r *bufio.Reader, maxLen int64) (line []byte, complete bool, exceeded bool) {
	for {
		frag, err := r.ReadSlice('\n')
		if int64(len(line))+int64(len(frag)) > maxLen {
			return nil, false, true
		}
		line = append(line, frag...)
		switch {
		case err == nil:
			return line, true, false
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return line, false, false
		}
	}
}

type limitedWriter struct {
	writer    io.Writer
	remaining int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, errors.New("sbx output limit exceeded")
	}
	n, err := w.writer.Write(p)
	w.remaining -= n
	return n, err
}

type cappedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.limit {
		take := min(len(p), b.limit-b.buf.Len())
		b.buf.Write(p[:take])
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

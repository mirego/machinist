package tartrunner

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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/owainlewis/machinist/internal/config"
	"github.com/owainlewis/machinist/internal/githubapp"
	"github.com/owainlewis/machinist/internal/harness"
	"github.com/owainlewis/machinist/internal/protocol"
	"github.com/owainlewis/machinist/internal/runner"
)

const (
	defaultCloneTimeout   = 2 * time.Minute
	defaultBootTimeout    = 2 * time.Minute
	defaultPollInterval   = 500 * time.Millisecond
	defaultSetupAllowance = 3 * time.Minute
	defaultCancelGrace    = 5 * time.Second
	defaultProbeTimeout   = 2 * time.Minute
	cleanupTimeout        = 30 * time.Second
	runtimeCheckTimeout   = 30 * time.Second
	defaultTailInterval   = 100 * time.Millisecond
	maxResultBytes        = 1<<20 + 3*protocol.MaxPatchBytes
	maxEventLineBytes     = 1 << 20
	maxDiagnosticBytes    = 4096
	vmNamePrefix          = "machinist-tart-"
	mountedBinaryName     = "machinist"
)

type tartVM struct {
	Source string `json:"Source"`
	Name   string `json:"Name"`
	State  string `json:"State"`
}

type managedProcess struct {
	cmd    *exec.Cmd
	stderr *cappedBuffer
}

func (p *managedProcess) Wait() error { return p.cmd.Wait() }

func (p *managedProcess) Kill() error {
	if p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

func (p *managedProcess) Stderr() string { return strings.TrimSpace(p.stderr.String()) }

// Connector runs each job in its own ephemeral macOS VM managed by `tart`.
type Connector struct {
	Config config.Tart
	// Env names the host environment variables forwarded into each VM via stdin.
	Env []string
	// RunnerID scopes VM names and startup orphan sweeps to this runner instance
	// so co-located runners never affect each other's VMs.
	RunnerID string
	// Slots is the runner's configured concurrency; CheckRuntime warns if > 2.
	Slots int

	// Injectable test hooks and tunables. Production code leaves these zero.
	goos           string
	getenv         func(string) string
	cloneTimeout   time.Duration
	bootTimeout    time.Duration
	pollInterval   time.Duration
	setupAllowance time.Duration
	cancelGrace    time.Duration
	probeTimeout   time.Duration
	tailInterval   time.Duration
}

func (c Connector) binary() string {
	if b := strings.TrimSpace(c.Config.Binary); b != "" {
		return b
	}
	return "tart"
}

func (c Connector) targetOS() string {
	if c.goos != "" {
		return c.goos
	}
	return runtime.GOOS
}

func (c Connector) getEnv(name string) string {
	if c.getenv != nil {
		return c.getenv(name)
	}
	return os.Getenv(name)
}

func (c Connector) effectiveCloneTimeout() time.Duration {
	if c.cloneTimeout > 0 {
		return c.cloneTimeout
	}
	return defaultCloneTimeout
}

func (c Connector) effectiveBootTimeout() time.Duration {
	if c.bootTimeout > 0 {
		return c.bootTimeout
	}
	return defaultBootTimeout
}

func (c Connector) effectivePollInterval() time.Duration {
	if c.pollInterval > 0 {
		return c.pollInterval
	}
	return defaultPollInterval
}

func (c Connector) effectiveSetupAllowance() time.Duration {
	if c.setupAllowance > 0 {
		return c.setupAllowance
	}
	return defaultSetupAllowance
}

func (c Connector) effectiveCancelGrace() time.Duration {
	if c.cancelGrace > 0 {
		return c.cancelGrace
	}
	return defaultCancelGrace
}

func (c Connector) effectiveProbeTimeout() time.Duration {
	if c.probeTimeout > 0 {
		return c.probeTimeout
	}
	return defaultProbeTimeout
}

// RunnerID derives a short, deterministic, host-local identifier for a Tart
// runner from its data directory.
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

// VMPrefix returns the VM name prefix for clones owned by runnerID.
func VMPrefix(runnerID string) string {
	id := strings.TrimSpace(runnerID)
	if id == "" {
		return vmNamePrefix
	}
	return vmNamePrefix + id + "-"
}

// VMName returns a deterministic, Tart-safe VM name for a run ID.
func VMName(runnerID, runID string) string {
	return VMPrefix(runnerID) + sanitizeName(runID)
}

func sanitizeName(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-._")
	if out == "" {
		return "run"
	}
	return out
}

func (c Connector) command(ctx context.Context, limit int, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.binary(), args...)
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{writer: &out, remaining: limit}
	var stderr cappedBuffer
	stderr.limit = maxDiagnosticBytes
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("tart command interrupted: %w", ctx.Err())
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

func (c Connector) startProcess(stdin io.Reader, args ...string) (*managedProcess, error) {
	cmd := exec.Command(c.binary(), args...)
	cmd.Stdin = stdin
	stderr := &cappedBuffer{limit: maxDiagnosticBytes}
	cmd.Stdout = io.Discard
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &managedProcess{cmd: cmd, stderr: stderr}, nil
}

func (c Connector) listVMs(ctx context.Context) ([]tartVM, error) {
	out, err := c.command(ctx, 1<<20, "list", "--format", "json")
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var vms []tartVM
	if err := json.Unmarshal(trimmed, &vms); err != nil {
		return nil, fmt.Errorf("parse tart list output: %w", err)
	}
	return vms, nil
}

// CheckRuntime verifies that the host is macOS, `tart` is installed, the
// optional staged machinist binary exists, and the configured local base VM
// image is present in Tart's storage.
func (c Connector) CheckRuntime(ctx context.Context, log io.Writer) error {
	if c.targetOS() != "darwin" {
		return fmt.Errorf("tart runner requires macOS (darwin), got %s", c.targetOS())
	}
	cfg := c.Config.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return err
	}
	if _, err := exec.LookPath(c.binary()); err != nil {
		return fmt.Errorf("tart CLI %q not found: %w (install with `brew install cirruslabs/cli/tart`)", c.binary(), err)
	}
	if cfg.MachinistBinary != "" {
		info, err := os.Stat(cfg.MachinistBinary)
		if err != nil {
			return fmt.Errorf("tart.machinist_binary: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("tart.machinist_binary: %q is not a regular file", cfg.MachinistBinary)
		}
	}
	checkCtx, cancel := context.WithTimeout(ctx, runtimeCheckTimeout)
	defer cancel()
	vms, err := c.listVMs(checkCtx)
	if err != nil {
		return fmt.Errorf("list tart VMs: %w", err)
	}
	found := false
	for _, vm := range vms {
		if strings.EqualFold(vm.Source, "local") && vm.Name == cfg.Image {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("tart base image %q not found in local Tart storage (clone or pull it first, e.g. `tart clone <oci-ref> %s`)", cfg.Image, cfg.Image)
	}
	if c.Slots > 2 && log != nil {
		fmt.Fprintf(log, "machinist: warning: tart runner is configured with slots=%d, but Apple Virtualization.framework limits concurrent macOS VMs to 2 per host\n", c.Slots)
	}
	return nil
}

// SweepOrphans stops and deletes local Tart VMs left behind by a previous
// crashed instance of this runner. Only VMs matching this runner's prefix are
// touched.
func (c Connector) SweepOrphans(ctx context.Context, log io.Writer) (int, error) {
	runnerID := strings.TrimSpace(c.RunnerID)
	if runnerID == "" {
		return 0, nil
	}
	prefix := VMPrefix(runnerID)
	listCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	vms, err := c.listVMs(listCtx)
	cancel()
	if err != nil {
		return 0, fmt.Errorf("list orphaned tart VMs: %w", err)
	}
	removed := 0
	var errs []error
	for _, vm := range vms {
		if !strings.EqualFold(vm.Source, "local") || !strings.HasPrefix(vm.Name, prefix) {
			continue
		}
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if strings.EqualFold(vm.State, "running") {
			c.stopVMContext(ctx, vm.Name)
		}
		if rmErr := c.deleteVMContext(ctx, vm.Name); rmErr != nil {
			errs = append(errs, rmErr)
			continue
		}
		removed++
		if log != nil {
			fmt.Fprintf(log, "machinist: removed orphaned tart VM %s\n", vm.Name)
		}
	}
	return removed, errors.Join(errs...)
}

// BuildSetArgs builds `tart set` arguments for optional VM resource overrides.
// Returns nil when no overrides are configured.
func (c Connector) BuildSetArgs(vmName string) []string {
	cfg := c.Config.WithDefaults()
	var args []string
	if cfg.CPUs > 0 {
		args = append(args, "--cpu", strconv.Itoa(cfg.CPUs))
	}
	if cfg.Memory > 0 {
		args = append(args, "--memory", strconv.Itoa(cfg.Memory))
	}
	if cfg.DiskSize > 0 {
		args = append(args, "--disk-size", strconv.Itoa(cfg.DiskSize))
	}
	if len(args) == 0 {
		return nil
	}
	return append([]string{"set", vmName}, args...)
}

// BuildRunArgs builds `tart run` arguments for booting a cloned VM.
func (c Connector) BuildRunArgs(vmName, exchangeDir string) []string {
	cfg := c.Config.WithDefaults()
	args := []string{"run"}
	if cfg.NoGraphicsEnabled() {
		args = append(args, "--no-graphics")
	}
	if cfg.NetSoftnet {
		args = append(args, "--net-softnet")
	}
	if exchangeDir != "" {
		args = append(args, "--dir=exchange:"+exchangeDir)
	}
	args = append(args, vmName)
	return args
}

// BuildExecArgs builds `tart exec -i` arguments for running `machinist sandbox tart`.
func (c Connector) BuildExecArgs(vmName string, hasStagedBinary bool) []string {
	machinistBin := "machinist"
	if hasStagedBinary {
		machinistBin = path.Join(DefaultExchangeDirectory, mountedBinaryName)
	}
	return []string{
		"exec", "-i", vmName,
		machinistBin, "sandbox", "tart",
		"--exchange", DefaultExchangeDirectory,
		"--work", DefaultWorkDirectory,
		"--home", DefaultHomeDirectory,
	}
}

func (c Connector) buildSecretEnvelope(token string) SecretEnvelope {
	env := make(map[string]string)
	if token != "" {
		env["GH_TOKEN"] = token
	}
	seen := map[string]struct{}{"GH_TOKEN": {}, "GITHUB_TOKEN": {}}
	for _, name := range c.Env {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		if value := c.getEnv(name); value != "" {
			env[name] = value
		}
	}
	return SecretEnvelope{Env: env}
}

func (c Connector) waitGuestReady(ctx context.Context, vmName string, vmDone <-chan struct{}, vmExitErr func() error) error {
	bootCtx, cancel := context.WithTimeout(ctx, c.effectiveBootTimeout())
	defer cancel()

	interval := c.effectivePollInterval()
	for {
		select {
		case <-vmDone:
			if err := vmExitErr(); err != nil {
				return fmt.Errorf("tart VM exited before guest agent became ready: %w", err)
			}
			return errors.New("tart VM exited before guest agent became ready")
		case <-bootCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("timed out waiting for tart-guest-agent in VM %s (ensure tart-guest-agent is running in the base image)", vmName)
		default:
		}

		pollCtx, pollCancel := context.WithTimeout(bootCtx, 5*time.Second)
		_, err := c.command(pollCtx, 16<<10, "exec", vmName, "/usr/bin/true")
		pollCancel()
		if err == nil {
			return nil
		}

		select {
		case <-vmDone:
			if exitErr := vmExitErr(); exitErr != nil {
				return fmt.Errorf("tart VM exited before guest agent became ready: %w", exitErr)
			}
			return errors.New("tart VM exited before guest agent became ready")
		case <-bootCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("timed out waiting for tart-guest-agent in VM %s (ensure tart-guest-agent is running in the base image)", vmName)
		case <-time.After(interval):
		}
	}
}

// ProbeHarnesses boots a short-lived clone of Config.Image to discover which
// supported coding harnesses are installed inside the guest VM.
func (c Connector) ProbeHarnesses(ctx context.Context) ([]string, error) {
	cfg := c.Config.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, c.effectiveProbeTimeout())
	defer cancel()

	probeName := VMPrefix(c.RunnerID) + "probe-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := c.command(probeCtx, 64<<10, "clone", cfg.Image, probeName); err != nil {
		return nil, fmt.Errorf("clone probe VM: %w", err)
	}
	defer c.cleanupVM(probeName)

	runArgs := []string{"run", "--no-graphics"}
	if cfg.NetSoftnet {
		runArgs = append(runArgs, "--net-softnet")
	}
	runArgs = append(runArgs, probeName)

	vmProc, err := c.startProcess(nil, runArgs...)
	if err != nil {
		return nil, fmt.Errorf("boot probe VM: %w", err)
	}
	vmDone := make(chan struct{})
	var vmExitErr error
	go func() {
		vmExitErr = vmProc.Wait()
		close(vmDone)
	}()
	defer func() {
		select {
		case <-vmDone:
			return
		default:
		}
		c.stopVMContext(context.Background(), probeName)
		select {
		case <-vmDone:
		case <-time.After(c.effectiveCancelGrace()):
			_ = vmProc.Kill()
			<-vmDone
		}
	}()

	if err := c.waitGuestReady(probeCtx, probeName, vmDone, func() error { return vmExitErr }); err != nil {
		if detail := vmProc.Stderr(); detail != "" {
			return nil, fmt.Errorf("probe VM readiness: %w: %s", err, detail)
		}
		return nil, fmt.Errorf("probe VM readiness: %w", err)
	}

	names := harness.Names()
	script := fmt.Sprintf(`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; for h in %s; do if command -v "$h" >/dev/null 2>&1; then printf '%%s\n' "$h"; fi; done`, strings.Join(names, " "))
	out, err := c.command(probeCtx, 64<<10, "exec", probeName, "/bin/sh", "-c", script)
	if err != nil {
		return nil, fmt.Errorf("probe harnesses in tart VM: %w", err)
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

func stateFor(ctx context.Context) runner.State {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return runner.StateCancelled
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return runner.StateTimedOut
	}
	return runner.StateFailed
}

// Execute runs one request in a fresh ephemeral Tart VM clone, streams live
// events from the mounted exchange directory to dataDirectory/runs/<id>, and
// deletes the VM and host exchange directory on completion.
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
		return failure(fmt.Errorf("the run timeout of %s is longer than the one GitHub App token a Tart run keeps, which lasts %s; set the preset's timeout or run_timeout to %s or less", timeout, githubapp.TokenLifetime, githubapp.TokenLifetime))
	}
	token, err := runner.RunToken(request, c.getEnv("GH_TOKEN"))
	if err != nil {
		return failure(err)
	}
	if ctx.Err() != nil {
		return failure(ctx.Err())
	}

	root := filepath.Join(dataDirectory, "work", request.RunID)
	exchangeDir, err := prepareExchangeDir(root)
	if err != nil {
		return failure(err)
	}
	defer os.RemoveAll(root)

	hasStagedBinary := false
	if cfg.MachinistBinary != "" {
		dst := filepath.Join(exchangeDir, mountedBinaryName)
		if err := copyExecutable(cfg.MachinistBinary, dst); err != nil {
			return failure(fmt.Errorf("stage machinist binary: %w", err))
		}
		hasStagedBinary = true
	}

	exchangeRoot, err := os.OpenRoot(exchangeDir)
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
	if err := os.WriteFile(filepath.Join(exchangeDir, "request.json"), requestBody, 0o600); err != nil {
		return failure(fmt.Errorf("write run request: %w", err))
	}

	allowance := c.effectiveSetupAllowance()
	cancelGrace := c.effectiveCancelGrace()
	runCtx, cancel := context.WithTimeout(ctx, timeout+allowance)
	defer cancel()

	runConnector := c
	if strings.TrimSpace(runConnector.RunnerID) == "" && dataDirectory != "" {
		runConnector.RunnerID = RunnerID(dataDirectory)
	}
	vmName := VMName(runConnector.RunnerID, request.RunID)

	cloneCtx, cloneCancel := context.WithTimeout(runCtx, runConnector.effectiveCloneTimeout())
	_, cloneErr := runConnector.command(cloneCtx, 64<<10, "clone", cfg.Image, vmName)
	cloneCancel()
	if cloneErr != nil {
		runConnector.cleanupVM(vmName)
		return runner.RunResult{State: stateFor(runCtx), Error: fmt.Sprintf("clone tart VM: %v", cloneErr)}
	}
	defer runConnector.cleanupVM(vmName)

	if setArgs := runConnector.BuildSetArgs(vmName); len(setArgs) > 0 {
		setCtx, setCancel := context.WithTimeout(runCtx, cleanupTimeout)
		_, setErr := runConnector.command(setCtx, 64<<10, setArgs...)
		setCancel()
		if setErr != nil {
			return runner.RunResult{State: stateFor(runCtx), Error: fmt.Sprintf("configure tart VM: %v", setErr)}
		}
	}

	runArgs := runConnector.BuildRunArgs(vmName, exchangeDir)
	vmProc, err := runConnector.startProcess(nil, runArgs...)
	if err != nil {
		return failure(fmt.Errorf("start tart VM: %w", err))
	}
	vmDone := make(chan struct{})
	var vmExitErr error
	go func() {
		vmExitErr = vmProc.Wait()
		close(vmDone)
	}()
	stopVMProc := func() {
		select {
		case <-vmDone:
			return
		default:
		}
		runConnector.stopVMContext(context.Background(), vmName)
		select {
		case <-vmDone:
		case <-time.After(cancelGrace):
			_ = vmProc.Kill()
			<-vmDone
		}
	}
	defer stopVMProc()

	if err := runConnector.waitGuestReady(runCtx, vmName, vmDone, func() error { return vmExitErr }); err != nil {
		detail := vmProc.Stderr()
		if detail != "" {
			return runner.RunResult{State: stateFor(runCtx), Error: fmt.Sprintf("%v: %s", err, detail)}
		}
		return runner.RunResult{State: stateFor(runCtx), Error: err.Error()}
	}

	relEvents := path.Join("runtime", "runs", request.RunID, "events.jsonl")
	dstEvents := filepath.Join(dataDirectory, "runs", request.RunID, "events.jsonl")
	stopTail := runConnector.startEventTailer(exchangeRoot, relEvents, dstEvents)

	envelopeBody, err := json.Marshal(runConnector.buildSecretEnvelope(token))
	if err != nil {
		stopTail()
		return failure(fmt.Errorf("encode secret envelope: %w", err))
	}

	execArgs := runConnector.BuildExecArgs(vmName, hasStagedBinary)
	execProc, err := runConnector.startProcess(bytes.NewReader(envelopeBody), execArgs...)
	if err != nil {
		stopTail()
		return failure(fmt.Errorf("start tart exec: %w", err))
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- execProc.Wait()
	}()

	var waitErr error
	select {
	case waitErr = <-waitDone:
	case <-runCtx.Done():
		runConnector.stopVMContext(context.Background(), vmName)
		select {
		case <-waitDone:
		case <-time.After(cancelGrace):
			_ = execProc.Kill()
			<-waitDone
		}
		stopTail()
		errText := runCtx.Err().Error()
		if errors.Is(runCtx.Err(), context.Canceled) {
			errText = "run cancelled"
		} else if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			errText = fmt.Sprintf("tart VM exceeded timeout %s", timeout+allowance)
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
		parts = append(parts, fmt.Sprintf("tart exec failed: %v", waitErr))
	} else {
		parts = append(parts, fmt.Sprintf("read sandbox result: %v", readErr))
	}
	if detail := execProc.Stderr(); detail != "" {
		parts = append(parts, detail)
	}
	return runner.RunResult{State: stateFor(runCtx), Error: strings.Join(parts, ": ")}
}

func prepareExchangeDir(root string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve run root: %w", err)
	}
	if err := os.MkdirAll(absRoot, 0o700); err != nil {
		return "", fmt.Errorf("create run root: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}
	exchangeDir := filepath.Join(absRoot, "exchange")
	if err := os.MkdirAll(exchangeDir, 0o700); err != nil {
		return "", fmt.Errorf("create exchange directory: %w", err)
	}
	return exchangeDir, nil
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

func (c Connector) cleanupVM(name string) {
	c.stopVMContext(context.Background(), name)
	_ = c.deleteVMContext(context.Background(), name)
}

func (c Connector) stopVMContext(ctx context.Context, name string) {
	stopCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	_, _ = c.command(stopCtx, 64<<10, "stop", name)
}

func (c Connector) deleteVMContext(ctx context.Context, name string) error {
	delCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	_, err := c.command(delCtx, 64<<10, "delete", name)
	if err == nil {
		return nil
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "does not exist") || strings.Contains(lower, "not found") || strings.Contains(lower, "no such") {
		return nil
	}
	return fmt.Errorf("delete tart VM %s: %w", name, err)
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
		return 0, errors.New("tart output limit exceeded")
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

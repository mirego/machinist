# Tart VM Runner for Isolated macOS Jobs

*   **Status:** Proposed
*   **Date:** 2026-12-09
*   **Related Docs:** [Runners](../runners.md), [Credentials](../credentials.md), [Security](../../SECURITY.md), [Architecture](../../ARCHITECTURE.md)

--------------------------------------------------------------------------------

## Problem Statement

Machinist currently supports four runner backends: `local`, `docker`, `docker-sandbox`, and `kubernetes`. All three sandboxed backends (`docker`, `docker-sandbox`, and `kubernetes`) run Linux guests—including Docker Sandboxes (`sbx`), which boots Linux microVMs. None of them can run macOS jobs that require Xcode, Swift toolchains, or iOS/macOS simulators inside an isolated, ephemeral boundary.

Operators who run macOS jobs today must use the `local` runner, which executes untrusted agent commands directly on the host macOS machine without VM isolation or ephemeral disk rollback.

This design adds a **Tart VM runner** (`tart`) that runs each job inside an ephemeral macOS virtual machine on Apple Silicon using [Tart](https://tart.run/) and Apple's `Virtualization.framework`. Each job clones a pre-built local base VM via APFS copy-on-write, boots it headless with an isolated VirtioFS exchange mount, executes steps inside the guest via `tart exec` (Tart Guest Agent), streams live events back to the host, and deletes the cloned VM when the job finishes or is cancelled.

No control-plane API, database schema, or scheduling changes are required: `runners.kind` is an opaque string (`"tart"`), and pipelines already target macOS hosts using `labels` (`runs_on`) and `harnesses`.

--------------------------------------------------------------------------------

## Goals and Non-Goals

### Goals

- **Ephemeral VM isolation per job:** Every run gets a fresh APFS clone of an operator-managed base VM, destroyed on completion, cancellation, timeout, or startup orphan sweep.
- **No SSH setup required:** Execute commands inside the guest over Tart's built-in `tart exec` (Tart Guest Agent control socket) with no SSH keys, passwords, `sshpass`, or DHCP IP polling.
- **Secrets off disk and off CLI args:** Deliver `GH_TOKEN` and forwarded `env` variables to the guest process over `tart exec -i` stdin—never in `request.json`, never in VirtioFS files, and never in `argv`.
- **Native APFS speed for workspaces:** Keep `workspace`, `control`, and `home` on the guest's local APFS disk (`/tmp/machinist/...`) and mount only `exchange` over VirtioFS, avoiding slow VirtioFS I/O and spaces in `/Volumes/My Shared Files/...`.
- **Fast fail on missing prerequisites:** Verify `darwin`, `tart`, `machinist_binary` (if set), and the configured local base VM at startup; image pulling and provisioning remain operator responsibilities.
- **Full parity with existing runners:** Support `machinist runner check`, `machinist runner start`, live event streaming, cancellation, timeouts, harness probing (with optional static override), orphan sweeping, and Runners UI display.

### Non-Goals

- **Automatic image pulling or VM provisioning:** Machinist assumes `tart.image` already exists locally in Tart's storage (`tart list`). It will not run `tart pull` or build images.
- **SSH transport fallback:** v1 targets images with `tart-guest-agent` running (included by default in all non-vanilla Cirrus Labs macOS images). SSH fallback can be added later if a concrete need arises.
- **Exceeding Apple's VM concurrency limit:** Apple's `Virtualization.framework` caps concurrent macOS VMs at 2 per host. Operators configure `slots: 1` or `slots: 2`.
- **`login: true` support:** Like `docker`, `docker-sandbox`, and `kubernetes`, `tart` runners reject `login: true`.
- **Custom egress proxy / network firewalling in v1:** Operators can pass Tart network flags (such as `net_softnet: true`), but Machinist does not manage a host-side credential-injection proxy for Tart in v1.

--------------------------------------------------------------------------------

## Proposed Architecture

### Component Layout and Data Flow

```text
Control Plane
     │ (poll / events / complete)
     ▼
Host: machinist runner daemon (agentrunner.Tart → tartrunner.Connector)
     │
     ├── Host exchange dir: <data_directory>/work/<runID>/exchange
     │     ├── request.json (GitHubToken stripped)
     │     ├── machinist    (optional staged darwin/arm64 binary)
     │     ├── runtime/runs/<id>/events.jsonl  ──► host event tailer ──► Control Plane
     │     └── result.json                     ──► host reads result ──► Control Plane
     │
     ├── tart clone / tart set / tart run --dir=exchange:<host-dir>
     └── tart exec -i <vm> <machinist> sandbox tart
           │ (stdin: bounded JSON secret envelope { "env": { ... } })
           ▼
Guest macOS VM (tart-guest-agent)
     ├── /Volumes/My Shared Files/exchange  (VirtioFS)
     ├── /tmp/machinist/work                (local APFS: workspace/ + control/)
     └── /tmp/machinist/home                (local APFS: isolated $HOME)
```

### 1. Guest Execution: `tart exec -i` + Stdin Secret Envelope

Tart provides `tart exec [-i] <vm> <command...>` backed by `tart-guest-agent` over a host Unix domain socket. Using `tart exec` instead of SSH eliminates `tart ip` polling, SSH credentials, `StrictHostKeyChecking`, and host-to-guest network dependencies.

Because `tart exec` does not expose Docker-style `-e` environment flags, secrets (`GH_TOKEN` and forwarded host environment variables) must not be passed in `command` arguments (visible in `ps`) or written to `request.json` on VirtioFS. Instead:

1. The host writes `request.json` (with `GitHubToken` stripped) into the mounted `exchange` directory.
2. The host launches `tart exec -i <vm> <machinist> sandbox tart --exchange "/Volumes/My Shared Files/exchange" --work /tmp/machinist/work --home /tmp/machinist/home`.
3. The host writes a bounded JSON secret envelope (`{"env": {"GH_TOKEN": "...", ...}}`) to the process's stdin and closes stdin.
4. Inside the guest, `machinist sandbox tart` reads the JSON envelope from stdin (bounded to 256 KiB), merges those variables into the step environment in memory without writing them to disk, reads `request.json` from `--exchange`, executes `runner.PrepareWorkspace` and `runner.RunSteps`, and atomically writes `result.json` to `--exchange`.

This matches the security model of the Kubernetes runner (stdin secret handoff) and the Docker runner (exchange directory for request, events, and result).

### 2. Mount Layout: VirtioFS for `exchange` Only

Tart mounts `--dir=exchange:<host-dir>` inside macOS guests at `/Volumes/My Shared Files/exchange`.

Mounting `workspace` or `home` over VirtioFS introduces three issues on macOS:
1. Slow small-file I/O for `git`, Xcode `DerivedData`, SwiftPM, and `node_modules`.
2. Extended-attribute (`xattr`) and file-locking quirks across VirtioFS.
3. Spaces in `/Volumes/My Shared Files/...`, which break unquoted `$PWD` / `$HOME` references in build scripts.

Therefore, only `exchange` is shared via VirtioFS:

| Directory | Location | Shared with host? | Purpose |
| --- | --- | --- | --- |
| `exchange` | Host `<data_directory>/work/<runID>/exchange` → Guest `/Volumes/My Shared Files/exchange` | Yes (VirtioFS) | `request.json`, `result.json`, `runtime/runs/<id>/events.jsonl`, optional staged `machinist` binary |
| `work` | Guest `/tmp/machinist/work` (`workspace/` + `control/`) | No (local APFS) | Repository checkout, build artifacts, `prompt.md`, factory scripts |
| `home` | Guest `/tmp/machinist/home` | No (local APFS) | Isolated per-run `$HOME` (`CODEX_HOME`, caches, etc.) |

The host never needs direct access to `workspace` or `home`; everything in the guest VM is discarded when `tart delete` runs.

### 3. Guest `PATH` Handling

Commands started by `tart-guest-agent` inherit launchd's minimal `PATH` (`/usr/bin:/bin:/usr/sbin:/sbin`) and omit Homebrew (`/opt/homebrew/bin`) and `/usr/local/bin`, where `claude`, `codex`, `pi`, `gh`, and `git` are installed.

Both startup harness probing and `machinist sandbox tart` ensure `/opt/homebrew/bin` and `/usr/local/bin` are included on `PATH` (preserving existing entries without duplicating them) so agent harnesses and tools resolve reliably without requiring interactive shell profiles.

### 4. Base Image Ownership and Fast Failure

Operators pull or build the base VM image outside Machinist (for example, `tart clone ghcr.io/cirruslabs/macos-sequoia-xcode:latest machinist-base`). At startup, Machinist verifies via `tart list --format json` that `tart.image` exists in local Tart storage and fails fast with a clear message if it is missing.

### 5. Concurrency, Orphan Sweeping, and Startup Probing

- **Slots:** macOS `Virtualization.framework` limits a host to 2 concurrent macOS VMs. Startup checks log a warning if `slots > 2` (rather than hard-failing, in case an operator runs Linux Tart VMs).
- **VM isolation per runner daemon:** Cloned VMs are named with a runner-specific prefix derived from the runner's `data_directory`. Startup orphan sweeping stops and deletes only VMs matching that runner's prefix so co-located daemons with distinct `data_directory` paths do not interfere with each other.
- **Harness probing:** Booting a macOS VM takes ~15–30 seconds. Startup probing boots a short-lived clone with a 2-minute timeout, checks installed harnesses with Homebrew on `PATH`, and deletes the clone. Operators can set `tart.harnesses: [claude, ...]` in `runner.yaml` to skip startup probing.

### 6. Configuration Schema (`runner.yaml`)

```yaml
control_plane: http://10.0.0.5:7331
token_file: .machinist/runner.token
data_directory: .machinist/runner
slots: 2
labels: [macos, arm64]
env: [ANTHROPIC_API_KEY]

tart:
  image: machinist-base               # required; must exist in `tart list`
  cpus: 4                             # optional; passed to `tart set --cpu` (0 = image default)
  memory: 8192                        # optional; memory in MiB passed to `tart set --memory` (0 = image default)
  disk_size: 0                        # optional; disk size in GB passed to `tart set --disk-size` (0 = image default)
  net_softnet: false                  # optional; pass `--net-softnet` to `tart run`
  no_graphics: true                   # default true; pass `--no-graphics` to `tart run`
  machinist_binary: ""                # optional; host path to darwin/arm64 machinist binary to stage into exchange
  binary: tart                        # optional; path to `tart` CLI (default "tart")
  env: []                             # optional; additional host env var names to forward
  harnesses: [claude]                 # optional; skip startup VM boot probe when set
```

`tart` is mutually exclusive with `docker`, `docker_sandbox`, and `kubernetes`, and rejects `login: true`.

--------------------------------------------------------------------------------

## Alternatives Considered

### 1. SSH Transport (`tart ip` + `ssh`) Instead of `tart exec`

- **Option:** Boot the VM, poll `tart ip <vm>` until DHCP assigns an IP, then connect over SSH to execute `machinist sandbox tart`.
- **Rejected because:** Requires managing SSH credentials or keys in every base VM image, configuring host key checking, and depending on host-to-guest networking (which breaks or complicates restricted network modes like `--net-softnet`). `tart exec` communicates over Tart Guest Agent's host Unix socket with zero credentials and zero network setup.

### 2. Passing Secrets via `request.json` or Environment Arguments

- **Option:** Keep `GitHubToken` and forwarded env vars in `exchange/request.json` or pass them via `env KEY=VAL` on the `tart exec` command line.
- **Rejected because:** CLI arguments are visible to any host user via `ps`, and writing secrets to `exchange/request.json` persists credentials to host disk and VirtioFS. Delivering secrets over `tart exec -i` stdin keeps them in memory only and aligns with `kuberunner.ReceiveToken`.

### 3. Mounting `workspace` and `home` Over VirtioFS

- **Option:** Share the host's run workspace and home directories into the guest via additional `--dir` mounts, matching Docker bind mounts.
- **Rejected because:** macOS VirtioFS has poor small-file performance for Xcode/SwiftPM/git workloads, exhibits `xattr` and file-locking issues, and mounts under `/Volumes/My Shared Files/...` (paths containing spaces that break unquoted build scripts). Keeping `workspace` and `home` on guest APFS eliminates all three issues while preserving full isolation.

### 4. Extracting Shared Exchange Helpers into a New Package Now

- **Option:** Refactor `internal/dockerrunner` and `internal/dockersandboxrunner` in this change to share `openRegularFileInRoot`, `readResultFile`, `startEventTailer`, `forwardEventsWithLimit`, `RunnerID`, and `cappedBuffer` via a new `internal/sandboxexchange` package.
- **Rejected for this change:** Expanding scope to modify two existing, stable runners increases review surface and regression risk without delivering user-facing value for Tart. Keeping `internal/tartrunner` self-contained keeps the change isolated; deduplication can be done as a dedicated follow-up refactor.

--------------------------------------------------------------------------------

## Risks and Mitigations

| Risk | Impact | Mitigation |
| --- | --- | --- |
| **Apple 2-VM macOS concurrency limit** | Configuring `slots > 2` causes `tart run` to fail when a third macOS VM tries to boot. | Document `slots: 1` or `slots: 2` in runner docs and emit a startup warning when `slots > 2`. |
| **Orphaned VM disks after host crash or SIGKILL** | Cloned VMs consume APFS space and hold VM slots after an ungraceful daemon exit. | Prefix every VM name with a runner-specific ID derived from `data_directory` and sweep matching VMs (`tart stop` + `tart delete`) on daemon startup. |
| **Guest malicious symlink attacks on `exchange`** | A compromised guest could replace `result.json` or `events.jsonl` with a symlink to read or overwrite host files. | Host reads `result.json` and tails `events.jsonl` exclusively through `os.OpenRoot` (`os.Root`) with strict byte caps (`maxResultBytes` and bounded event lines). |
| **Base VM missing `tart-guest-agent` or `machinist`** | Boot readiness polling hangs until timeout, or `tart exec` fails with command-not-found. | Monitor `tart run` exit concurrently with `tart exec /usr/bin/true` polling (2-minute boot timeout) for fast failure on VM crash; support `tart.machinist_binary` to stage the host binary into `exchange/machinist`. |
| **No host-side egress firewall / credential proxy in v1** | Guest steps receive `GH_TOKEN` and configured `env` vars directly and can make outbound network requests permitted by the VM network. | Document this as a v1 non-goal; support `net_softnet: true` for Tart network isolation and enforce `timeout <= githubapp.TokenLifetime` (1 hour) when GitHub App tokens are used. |
| **Slow startup from VM boot during harness probing** | `machinist runner start` waits 15–30 seconds to boot a probe VM on every restart. | Bound probe timeout to 2 minutes, always delete the probe clone, and support static `tart.harnesses` configuration to bypass startup probing. |

--------------------------------------------------------------------------------

## Detailed Implementation Plan

### Target Scope and File Boundary

**Files to create:**
- `internal/config/tart.go`
- `internal/config/tart_test.go`
- `internal/tartrunner/sandbox.go`
- `internal/tartrunner/sandbox_test.go`
- `internal/tartrunner/connector.go`
- `internal/tartrunner/connector_test.go`
- `internal/tartrunner/live_test.go`
- `internal/agentrunner/tart.go`
- `internal/agentrunner/tart_test.go`

**Files to modify:**
- `internal/config/runner.go`
- `internal/cli/kubernetes.go`
- `internal/cli/runner.go`
- `internal/agentrunner/daemon.go`
- `internal/agentrunner/conformance_test.go`
- `internal/controlplane/web/src/runners.jsx`
- `internal/controlplane/web/src/runners.test.js`
- `internal/controlplane/web/dist/*` (rebuilt web bundle)
- `docs/runners.md`
- `ARCHITECTURE.md`

**Explicitly excluded:**
- `internal/dockerrunner/*` and `internal/dockersandboxrunner/*` (no shared-helper extraction in this change; `internal/tartrunner` remains self-contained).
- Control-plane API, database schema, and scheduler packages.

### Phase 1: Config and Guest Sandbox Command

Leaves the codebase buildable and unit-tested with `config.Tart`, `config.Runner` integration, and the hidden `machinist sandbox tart` CLI subcommand.

1. **Create `internal/config/tart.go`:**
   - Define `Tart` struct with YAML tags:
     - `Image string` (`yaml:"image"`)
     - `CPUs int` (`yaml:"cpus"`)
     - `Memory int` (`yaml:"memory"`)
     - `DiskSize int` (`yaml:"disk_size"`)
     - `NetSoftnet bool` (`yaml:"net_softnet"`)
     - `NoGraphics *bool` (`yaml:"no_graphics"`)
     - `MachinistBinary string` (`yaml:"machinist_binary"`)
     - `Binary string` (`yaml:"binary"`)
     - `Env []string` (`yaml:"env"`)
     - `Harnesses []string` (`yaml:"harnesses"`)
   - Implement `WithDefaults() Tart` and `applyDefaults()`:
     - Trim whitespace on string fields (`Image`, `MachinistBinary`, `Binary`).
     - Default `NoGraphics` to `true` when `nil`.
     - Trim, deduplicate, and sort `Harnesses`.
   - Implement `Validate() error`:
     - `Image`: required; must match `^[A-Za-z0-9][A-Za-z0-9._-]*$` (rejects leading `-` and whitespace).
     - `CPUs`, `Memory`, `DiskSize`: must be `>= 0`.
     - `Env`: every entry must match `environmentName` (`^[A-Za-z_][A-Za-z0-9_]*$`).
     - `Harnesses`: every entry must exist in `harness.Find`.
   - Implement helper `NoGraphicsEnabled() bool` returning `true` when `NoGraphics == nil || *NoGraphics`.

2. **Modify `internal/config/runner.go`:**
   - Add `Tart *Tart` (`yaml:"tart"`) to `Runner`.
   - Update `Runner.Kind()` to return `"tart"` when `r.Tart != nil`.
   - Update `Runner.EffectiveEnv()` to merge `r.Tart.Env` when `r.Tart != nil`.
   - Update `applyRunnerDefaults()`:
     - Reject configuring `tart` alongside `docker`, `docker_sandbox`, or `kubernetes` (generalize mutual-exclusion check so at most one backend is non-nil).
     - Reject `login: true` when `runner.Tart != nil` (`"login: Tart runners do not support login"`).
     - Call `runner.Tart.applyDefaults()`, resolve `runner.Tart.MachinistBinary` relative to `runner.configDir` when non-empty, and call `runner.Tart.Validate()`.

3. **Create `internal/tartrunner/sandbox.go`:**
   - Define constants:
     - `DefaultExchangeDirectory = "/Volumes/My Shared Files/exchange"`
     - `DefaultWorkDirectory = "/tmp/machinist/work"`
     - `DefaultHomeDirectory = "/tmp/machinist/home"`
     - `maxRequestBytes = 16 << 20`
     - `maxSecretEnvelopeBytes = 256 << 10`
   - Define `SecretEnvelope` struct: `Env map[string]string` (`json:"env"`).
   - Implement `Sandbox(ctx context.Context, stdin io.Reader, exchange, work, home string) error`:
     - Read optional stdin JSON `SecretEnvelope` bounded to `maxSecretEnvelopeBytes` (empty stdin is allowed and yields empty env map; oversized or malformed JSON returns an error).
     - Read and unmarshal `<exchange>/request.json` bounded to `maxRequestBytes`.
     - Merge `os.Environ()` with `SecretEnvelope.Env` (envelope overrides host/guest defaults) in memory only.
     - Resolve `GH_TOKEN` from merged env via `runner.RunToken`.
     - Build sanitized step environment: strip `HOME`, `GH_TOKEN`, `GITHUB_TOKEN`; ensure `/opt/homebrew/bin` and `/usr/local/bin` are present on `PATH` without duplicating existing entries; set `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_TERMINAL_PROMPT=0`, and `CODEX_HOME=<home>/.codex`.
     - Run `runner.PrepareWorkspace` with `Root: work`, `Home: home`, `GitHubToken: token`, `Environment: env`.
     - Run `runner.RunSteps(ctx, request, workspace, filepath.Join(exchange, "runtime"))`.
     - Marshal `runner.RunResult` and write `<exchange>/result.json` atomically (`result.json.tmp` + `Sync` + `Close` + `Rename`, mode `0o600`).

4. **Modify `internal/cli/kubernetes.go`:**
   - Under `newSandboxCommand`, add hidden subcommand `tart` (`Args: cobra.NoArgs`) with flags:
     - `--exchange` (default `tartrunner.DefaultExchangeDirectory`)
     - `--work` (default `tartrunner.DefaultWorkDirectory`)
     - `--home` (default `tartrunner.DefaultHomeDirectory`)
   - Invoke `tartrunner.Sandbox(cmd.Context(), options.stdin, exchange, work, home)`.

5. **Phase 1 Tests (`internal/config/tart_test.go`, `internal/tartrunner/sandbox_test.go`):**
   - Config tests: defaults (`no_graphics: true`, trimming, harness deduplication/sorting), explicit `no_graphics: false`, invalid/missing `image`, negative `cpus`/`memory`/`disk_size`, unknown harness, invalid env var name, mutual exclusion with `docker` / `docker_sandbox` / `kubernetes`, rejection of `login: true`, relative `machinist_binary` path resolution.
   - Sandbox tests: valid stdin secret envelope injection, empty stdin handling, envelope exceeding 256 KiB rejected, malformed JSON rejected, `PATH` augmentation with `/opt/homebrew/bin` and `/usr/local/bin` without duplicates, atomic `result.json` output, git/codex env defaults set.

### Phase 2: Tart Connector

Leaves the codebase buildable and unit-tested with full VM lifecycle management in `internal/tartrunner/connector.go`.

1. **Create `internal/tartrunner/connector.go`:**
   - Define `Connector` struct:
     - `Config config.Tart`
     - `Env []string`
     - `RunnerID string`
     - `Slots int` (used by `CheckRuntime` to warn when `Slots > 2`)
     - Injectable test hooks / tunables (defaulted in helper methods): `goos` (default `runtime.GOOS`), `cloneTimeout` (2m), `bootTimeout` (2m), `pollInterval` (500ms), `setupAllowance` (3m), `cancelGrace` (5s), `probeTimeout` (2m).
   - **Naming helpers:**
     - `RunnerID(dataDirectory string) string`: first 4 bytes of `SHA-256(abs(dataDirectory))` hex-encoded (8 hex chars).
     - `VMPrefix(runnerID string) string`: `"machinist-tart-" + runnerID + "-"` (or `"machinist-tart-"` if empty).
     - `VMName(runnerID, runID string) string`: `VMPrefix(runnerID) + sanitizeName(runID)`.
   - **`CheckRuntime(ctx context.Context, log io.Writer) error`:**
     - Verify `goos == "darwin"` (fail fast on non-macOS hosts).
     - Resolve `tart` binary (`Config.Binary` or `"tart"`) via `exec.LookPath`.
     - If `Config.MachinistBinary != ""`, verify the file exists and is a regular file.
     - Run `tart list --format json`, parse JSON entries (`Name`, `Source`, `State`), and verify an entry with `Source == "local"` and `Name == Config.Image` exists.
     - If `Slots > 2`, log a warning to `log` noting Apple's 2-VM macOS limit.
   - **`SweepOrphans(ctx context.Context, log io.Writer) (int, error)`:**
     - Run `tart list --format json`.
     - For each VM where `Source == "local"` and `strings.HasPrefix(Name, VMPrefix(RunnerID))`:
       - If `State == "running"`, run `tart stop <name>` (best effort).
       - Run `tart delete <name>`.
     - Return count of removed VMs and any error.
   - **`ProbeHarnesses(ctx context.Context) ([]string, error)`:**
     - Clone `Config.Image` to a temporary VM name (`VMPrefix(RunnerID) + "probe-" + <short-random>`), defer `tart stop` + `tart delete`.
     - Boot VM with `--no-graphics` (and `--net-softnet` if configured), wait for Guest Agent readiness within `probeTimeout` (2m).
     - Run `tart exec <vm> /bin/sh -c 'PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; for h in ...; do command -v "$h" >/dev/null 2>&1 && printf "%s\n" "$h"; done'` for `harness.Names()`.
     - Parse, deduplicate, and return discovered harness names.
   - **`Execute(ctx context.Context, request runner.RunRequest, dataDirectory string) runner.RunResult`:**
     1. Validate `request.RunID`, `Config`, and `timeout <= githubapp.TokenLifetime` when `request.GitHubToken != ""`. Resolve `GH_TOKEN` via `runner.RunToken`.
     2. Create `<dataDirectory>/work/<runID>/exchange` (`0o700`), resolve symlinks (`filepath.EvalSymlinks`), `defer os.RemoveAll(root)`, open `exchangeRoot` via `os.OpenRoot`.
     3. If `Config.MachinistBinary != ""`, copy it to `exchange/machinist` (`0o755`). Determine guest binary path: `/Volumes/My Shared Files/exchange/machinist` when staged, otherwise `machinist`.
     4. Strip `GitHubToken` from a copy of `request` and write `exchange/request.json` (`0o600`).
     5. Run `tart clone <image> <vmName>` (bounded by `cloneTimeout`). Register deferred cleanup (`tart stop <vmName>` best effort + `tart delete <vmName>` with bounded cleanup context).
     6. If `CPUs > 0`, `Memory > 0`, or `DiskSize > 0`, run `tart set <vmName>` with `--cpu`, `--memory`, `--disk-size` flags.
     7. Start `tart run [--no-graphics] [--net-softnet] --dir=exchange:<exchangeDir> <vmName>` in background and monitor its exit channel concurrently.
     8. Poll `tart exec <vmName> /usr/bin/true` every `pollInterval` up to `bootTimeout` until exit code 0, `runCtx.Done()`, or `tart run` early exit.
     9. Start symlink-safe `os.Root` event tailer forwarding `exchange/runtime/runs/<id>/events.jsonl` to `<dataDirectory>/runs/<id>/events.jsonl`.
     10. Start `tart exec -i <vmName> <machinistBin> sandbox tart --exchange "/Volumes/My Shared Files/exchange" --work /tmp/machinist/work --home /tmp/machinist/home`. Write JSON `SecretEnvelope` (`GH_TOKEN` + `Env` host values) to stdin and close stdin.
     11. Wait for `tart exec` completion or `runCtx.Done()` (budget: `timeout + setupAllowance`).
     12. On `runCtx.Done()`: run `tart stop <vmName>`, wait up to `cancelGrace` (5s) for `tart exec` and `tart run` to exit, kill lingering host processes if needed, stop the event tailer, and return `StateCancelled` or `StateTimedOut`.
     13. On completion: stop event tailer (draining final lines), read `exchange/result.json` via `exchangeRoot` (`maxResultBytes = 1 MiB + 3 * protocol.MaxPatchBytes`), and return `runner.RunResult`.

2. **Phase 2 Tests (`internal/tartrunner/connector_test.go`, `internal/tartrunner/live_test.go`):**
   - Unit tests with fake `tart` command script/binary:
     - `CheckRuntime`: non-darwin error, missing binary error, missing `machinist_binary` error, missing local base image error, `slots > 2` warning logged without failing.
     - Argument builders: `BuildSetArgs`, `BuildRunArgs` (`--no-graphics`, `--net-softnet`, `--dir`), `BuildExecArgs`.
     - Secret isolation: assert `GH_TOKEN` and `Env` values are sent via stdin JSON envelope and never appear in `request.json` or CLI args.
     - Readiness polling: retry until `/usr/bin/true` succeeds; fail fast if `tart run` exits early.
     - Cancellation and timeout: verify `tart stop` and `tart delete` are invoked and state is `StateCancelled` or `StateTimedOut`.
     - `ProbeHarnesses`: verifies clone, readiness, probe parsing, and cleanup.
     - `SweepOrphans`: removes only local VMs matching `VMPrefix(RunnerID)` and ignores other runners' VMs and base images.
   - Opt-in live test (`internal/tartrunner/live_test.go`):
     - Skipped unless `MACHINIST_LIVE_TART=1` and `MACHINIST_TART_IMAGE` are set; executes a minimal step inside a real macOS Tart VM and verifies output and VM deletion.

### Phase 3: Daemon, CLI, Conformance, Web UI, and Docs

Leaves the full feature wired end-to-end, verified by the runner conformance suite and Web UI tests.

1. **Create `internal/agentrunner/tart.go` and `internal/agentrunner/tart_test.go`:**
   - Implement `Tart` adapter mirroring `internal/agentrunner/docker_sandbox.go`:
     - `NewTart(ctx context.Context, runnerConfig config.Runner, log io.Writer) (*Tart, error)`: validate `runnerConfig.Tart != nil`, apply defaults, validate config, verify every `runnerConfig.EffectiveEnv()` variable is set on the host, construct `tartrunner.Connector` (passing `Slots: runnerConfig.Slots`), and call `connector.CheckRuntime(ctx, log)`.
     - Implement `Execute`, `ProbeHarnesses`, and `SweepOrphans`.
   - Unit tests verifying missing config, missing host env var, and valid construction with a fake `tart` binary.

2. **Modify `internal/agentrunner/daemon.go`:**
   - In `NewDaemon`, add switch case `case runnerConfig.Tart != nil && len(runnerConfig.Tart.Harnesses) > 0:` to populate `daemon.installed` from `runnerConfig.Tart.Harnesses` without running `ProbeHarnesses`.

3. **Modify `internal/cli/runner.go`:**
   - In `loadRunner`, add `if runnerConfig.Tart != nil` branch instantiating `agentrunner.NewTart(ctx, runnerConfig, options.stderr)` and running the same non-fatal `ghclient.New().TokenScopes(ctx)` check as `Docker` and `DockerSandbox`.

4. **Modify `internal/agentrunner/conformance_test.go`:**
   - Add `MACHINIST_TEST_ROLE=tart` fake `tart` binary role in `TestMain` executing the real `tartrunner.Connector` + `tartrunner.Sandbox` end-to-end.
   - Register the Tart runner in the conformance test matrix covering: success, failure, cancellation, timeout, live event streaming, secret isolation, and orphan sweep.

5. **Modify `internal/controlplane/web/src/runners.jsx`, `runners.test.js`, and rebuild `internal/controlplane/web/dist/*`:**
   - Add `tart: "Tart"` to the `kinds` map in `runners.jsx`.
   - Add test assertion `runnerKindLabel("tart") === "Tart"` in `runners.test.js`.
   - Rebuild frontend assets into `internal/controlplane/web/dist/` and run frontend tests.

6. **Update `docs/runners.md` and `ARCHITECTURE.md`:**
   - Document the `tart:` runner backend, Apple Silicon / macOS prerequisites, `tart clone` base image setup, `tart-guest-agent` requirement, `slots <= 2` guidance, and `tart.harnesses` startup optimization.

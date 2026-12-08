package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDockerSandboxDefaultsAndValidation(t *testing.T) {
	cfg := (DockerSandbox{}).WithDefaults()
	if cfg.Agent != "shell" {
		t.Fatalf("default agent = %q, want shell", cfg.Agent)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config should be valid: %v", err)
	}

	custom := (DockerSandbox{
		Agent:     "claude",
		Template:  "ghcr.io/example/runner:latest",
		Kits:      []string{"./my-kit"},
		CPUs:      4,
		Memory:    "8g",
		Env:       []string{"ANTHROPIC_API_KEY"},
		Harnesses: []string{"codex", "claude", "claude"},
	}).WithDefaults()
	if err := custom.Validate(); err != nil {
		t.Fatalf("custom config should be valid: %v", err)
	}
	if strings.Join(custom.Harnesses, ",") != "claude,codex" {
		t.Fatalf("harnesses = %v, want [claude codex]", custom.Harnesses)
	}

	invalid := []DockerSandbox{
		{Agent: "--bad"},
		{Agent: "shell", Template: "bad template"},
		{Agent: "shell", Kits: []string{"-bad"}},
		{Agent: "shell", CPUs: -1},
		{Agent: "shell", Memory: "0g"},
		{Agent: "shell", Env: []string{"1BAD"}},
		{Agent: "shell", Harnesses: []string{"unknown"}},
	}
	for i, tc := range invalid {
		if err := tc.WithDefaults().Validate(); err == nil {
			t.Errorf("case %d (%+v): expected validation error", i, tc)
		}
	}
}

func TestLoadRunnerDockerSandbox(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runner.yaml")
	body := `
control_plane: http://127.0.0.1:7331
env: [ANTHROPIC_API_KEY]
docker_sandbox:
  agent: shell
  cpus: 2
  memory: 4g
  machinist_binary: ./bin/machinist-linux
  env: [OPENAI_API_KEY, ANTHROPIC_API_KEY]
  harnesses: [claude]
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := LoadRunner(path)
	if err != nil {
		t.Fatalf("LoadRunner: %v", err)
	}
	if r.Kind() != "docker-sandbox" {
		t.Fatalf("Kind() = %q, want docker-sandbox", r.Kind())
	}
	if got := strings.Join(r.EffectiveEnv(), ","); got != "ANTHROPIC_API_KEY,OPENAI_API_KEY" {
		t.Fatalf("EffectiveEnv() = %q", got)
	}
	wantBin := filepath.Join(dir, "bin", "machinist-linux")
	if r.DockerSandbox.MachinistBinary != wantBin {
		t.Fatalf("MachinistBinary = %q, want %q", r.DockerSandbox.MachinistBinary, wantBin)
	}

	// Reject combining docker and docker_sandbox.
	bothPath := filepath.Join(dir, "both.yaml")
	bothBody := `
control_plane: http://127.0.0.1:7331
docker:
  image: example/img:latest
docker_sandbox:
  agent: shell
`
	if err := os.WriteFile(bothPath, []byte(bothBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRunner(bothPath); err == nil {
		t.Fatal("expected error when both docker and docker_sandbox are configured")
	}

	// Reject login: true with docker_sandbox.
	loginPath := filepath.Join(dir, "login.yaml")
	loginBody := `
control_plane: http://127.0.0.1:7331
login: true
docker_sandbox:
  agent: shell
`
	if err := os.WriteFile(loginPath, []byte(loginBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRunner(loginPath); err == nil {
		t.Fatal("expected error when login: true is set on docker_sandbox")
	}
}

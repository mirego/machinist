package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTartDefaultsAndValidation(t *testing.T) {
	cfg := (Tart{
		Image:           "  machinist-base  ",
		MachinistBinary: "  ./bin/machinist  ",
		Binary:          "  /opt/homebrew/bin/tart  ",
		Harnesses:       []string{" codex ", "claude", "codex"},
	}).WithDefaults()

	if cfg.Image != "machinist-base" {
		t.Fatalf("Image = %q, want machinist-base", cfg.Image)
	}
	if cfg.MachinistBinary != "./bin/machinist" {
		t.Fatalf("MachinistBinary = %q, want ./bin/machinist", cfg.MachinistBinary)
	}
	if cfg.Binary != "/opt/homebrew/bin/tart" {
		t.Fatalf("Binary = %q, want /opt/homebrew/bin/tart", cfg.Binary)
	}
	if !cfg.NoGraphicsEnabled() {
		t.Fatal("expected NoGraphicsEnabled() to default to true")
	}
	if want := []string{"claude", "codex"}; !slices.Equal(cfg.Harnesses, want) {
		t.Fatalf("Harnesses = %v, want %v", cfg.Harnesses, want)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}

	disabled := false
	explicit := (Tart{Image: "machinist-base", NoGraphics: &disabled}).WithDefaults()
	if explicit.NoGraphicsEnabled() {
		t.Fatal("expected NoGraphicsEnabled() to be false when explicitly set to false")
	}
}

func TestTartValidationRejectsInvalidFields(t *testing.T) {
	cases := []struct {
		name string
		cfg  Tart
		want string
	}{
		{name: "missing image", cfg: Tart{}, want: "image is required"},
		{name: "leading dash image", cfg: Tart{Image: "-bad"}, want: "invalid image"},
		{name: "whitespace in image", cfg: Tart{Image: "base image"}, want: "invalid image"},
		{name: "slash in image", cfg: Tart{Image: "ghcr.io/foo/bar"}, want: "invalid image"},
		{name: "negative cpus", cfg: Tart{Image: "base", CPUs: -1}, want: "cpus must be non-negative"},
		{name: "negative memory", cfg: Tart{Image: "base", Memory: -1}, want: "memory must be non-negative"},
		{name: "negative disk_size", cfg: Tart{Image: "base", DiskSize: -1}, want: "disk_size must be non-negative"},
		{name: "invalid env name", cfg: Tart{Image: "base", Env: []string{"1BAD"}}, want: "invalid environment variable name"},
		{name: "unknown harness", cfg: Tart{Image: "base", Harnesses: []string{"nope"}}, want: "unknown harness"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.WithDefaults().Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLoadRunnerTart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runner.yaml")
	body := `control_plane: http://10.0.0.5:7331
token_file: runner.token
slots: 2
env: [ANTHROPIC_API_KEY]
tart:
  image: machinist-base
  cpus: 4
  memory: 8192
  disk_size: 80
  net_softnet: true
  no_graphics: false
  machinist_binary: ./bin/machinist-darwin
  env: [OPENAI_API_KEY, ANTHROPIC_API_KEY]
  harnesses: [codex, claude]
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRunner(path)
	if err != nil {
		t.Fatalf("LoadRunner: %v", err)
	}
	if got.Kind() != "tart" {
		t.Fatalf("Kind() = %q, want tart", got.Kind())
	}
	if got.Tart == nil {
		t.Fatal("Tart is nil")
	}
	if got.Tart.NoGraphicsEnabled() {
		t.Fatal("expected NoGraphicsEnabled() == false")
	}
	wantBin := filepath.Join(dir, "bin", "machinist-darwin")
	if got.Tart.MachinistBinary != wantBin {
		t.Fatalf("MachinistBinary = %q, want %q", got.Tart.MachinistBinary, wantBin)
	}
	if want := []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY"}; !slices.Equal(got.EffectiveEnv(), want) {
		t.Fatalf("EffectiveEnv() = %v, want %v", got.EffectiveEnv(), want)
	}
	if want := []string{"claude", "codex"}; !slices.Equal(got.Tart.Harnesses, want) {
		t.Fatalf("Harnesses = %v, want %v", got.Tart.Harnesses, want)
	}
}

func TestLoadRunnerTartRejectsInvalidCombinations(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "tart and docker",
			yaml: "control_plane: http://10.0.0.5:7331\ntart:\n  image: base\ndocker:\n  image: img:latest\n",
			want: "cannot configure tart",
		},
		{
			name: "tart and docker_sandbox",
			yaml: "control_plane: http://10.0.0.5:7331\ntart:\n  image: base\ndocker_sandbox:\n  agent: shell\n",
			want: "cannot configure tart",
		},
		{
			name: "tart and kubernetes",
			yaml: "control_plane: http://10.0.0.5:7331\ntart:\n  image: base\nkubernetes:\n  secret: s\n",
			want: "cannot configure tart",
		},
		{
			name: "tart with login",
			yaml: "control_plane: http://10.0.0.5:7331\nlogin: true\ntart:\n  image: base\n",
			want: "Tart runners do not support login",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runner.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadRunner(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadRunner = %v, want substring %q", err, tc.want)
			}
		})
	}
}

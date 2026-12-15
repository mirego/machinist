package config

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/owainlewis/machinist/internal/harness"
)

var tartImagePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Tart is operator-owned configuration for running each job in an ephemeral
// macOS virtual machine managed by the `tart` CLI.
type Tart struct {
	// Image is the required local Tart base VM image name (as shown in `tart list`).
	Image string `yaml:"image"`
	// CPUs is the optional vCPU count passed via `tart set --cpu` (0 = image default).
	CPUs int `yaml:"cpus"`
	// Memory is the optional memory size in MiB passed via `tart set --memory` (0 = image default).
	Memory int `yaml:"memory"`
	// DiskSize is the optional disk size in GB passed via `tart set --disk-size` (0 = image default).
	DiskSize int `yaml:"disk_size"`
	// NetSoftnet passes `--net-softnet` to `tart run` when true.
	NetSoftnet bool `yaml:"net_softnet"`
	// NoGraphics passes `--no-graphics` to `tart run`. Defaults to true.
	NoGraphics *bool `yaml:"no_graphics"`
	// MachinistBinary is an optional host path to a darwin/arm64 machinist binary
	// to stage into the exchange mount when `machinist` is not pre-installed in the VM.
	MachinistBinary string `yaml:"machinist_binary"`
	// Binary is the path to the `tart` CLI on the host. Defaults to "tart".
	Binary string `yaml:"binary"`
	// Env names additional host environment variables forwarded into the VM.
	Env []string `yaml:"env"`
	// Harnesses optionally declares which coding harnesses are installed inside
	// the base VM image instead of booting a probe VM at startup.
	Harnesses []string `yaml:"harnesses"`
}

// WithDefaults returns a copy of t with defaults applied and fields trimmed.
func (t Tart) WithDefaults() Tart {
	t.applyDefaults()
	return t
}

func (t *Tart) applyDefaults() {
	t.Image = strings.TrimSpace(t.Image)
	t.MachinistBinary = strings.TrimSpace(t.MachinistBinary)
	t.Binary = strings.TrimSpace(t.Binary)
	if t.NoGraphics == nil {
		enabled := true
		t.NoGraphics = &enabled
	}
	if len(t.Harnesses) > 0 {
		seen := make(map[string]struct{}, len(t.Harnesses))
		unique := make([]string, 0, len(t.Harnesses))
		for _, name := range t.Harnesses {
			name = strings.TrimSpace(name)
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			unique = append(unique, name)
		}
		slices.Sort(unique)
		t.Harnesses = unique
	}
}

// NoGraphicsEnabled reports whether `--no-graphics` should be passed to `tart run`.
func (t Tart) NoGraphicsEnabled() bool {
	return t.NoGraphics == nil || *t.NoGraphics
}

// Validate checks that Tart runner configuration is well-formed.
func (t Tart) Validate() error {
	if t.Image == "" {
		return errors.New("tart: image is required")
	}
	if !tartImagePattern.MatchString(t.Image) {
		return fmt.Errorf("tart: invalid image %q", t.Image)
	}
	if t.CPUs < 0 {
		return errors.New("tart: cpus must be non-negative")
	}
	if t.Memory < 0 {
		return errors.New("tart: memory must be non-negative")
	}
	if t.DiskSize < 0 {
		return errors.New("tart: disk_size must be non-negative")
	}
	for _, name := range t.Env {
		if !environmentName.MatchString(name) {
			return fmt.Errorf("tart.env: invalid environment variable name %q", name)
		}
	}
	for _, name := range t.Harnesses {
		if _, ok := harness.Find(name); !ok {
			return fmt.Errorf("tart.harnesses: unknown harness %q (supported: %s)", name, strings.Join(harness.Names(), ", "))
		}
	}
	return nil
}

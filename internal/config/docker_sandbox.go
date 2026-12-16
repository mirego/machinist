package config

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/owainlewis/machinist/internal/harness"
)

const defaultDockerSandboxAgent = "shell"

var (
	dockerSandboxMemoryPattern   = regexp.MustCompile(`^[1-9][0-9]*([bkmgBKMG][iI]?[bB]?)?$`)
	dockerSandboxTemplatePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)
)

// DockerSandbox is operator-owned configuration for running each job in an
// ephemeral Docker Sandbox (via the `sbx` CLI).
type DockerSandbox struct {
	// Agent is the built-in sbx agent name or sandbox kit reference passed to
	// `sbx create` (for example "shell", "claude", or a kit OCI/path ref).
	// Defaults to "shell".
	Agent string `yaml:"agent"`
	// Template is an optional container image override passed via `sbx create -t`.
	Template string `yaml:"template"`
	// Kits are optional mixin kit references passed via `sbx create --kit`.
	Kits []string `yaml:"kits"`
	// CPUs is the optional vCPU count passed via `sbx create --cpus` (0 = auto).
	CPUs int `yaml:"cpus"`
	// Memory is an optional memory limit passed via `sbx create --memory` (e.g. "4g").
	Memory string `yaml:"memory"`
	// MachinistBinary is an optional host path to a Linux machinist binary to
	// mount into the sandbox when `machinist` is not pre-installed in the image.
	MachinistBinary string `yaml:"machinist_binary"`
	// Binary is the path to the `sbx` CLI on the host. Defaults to "sbx".
	Binary string `yaml:"binary"`
	// Env names additional host environment variables forwarded into the sandbox.
	Env []string `yaml:"env"`
	// Harnesses optionally declares which coding harnesses are installed inside
	// the sandbox instead of probing at startup.
	Harnesses []string `yaml:"harnesses"`
}

// WithDefaults returns a copy of s with defaults applied and fields trimmed.
func (s DockerSandbox) WithDefaults() DockerSandbox {
	s.applyDefaults()
	return s
}

func (s *DockerSandbox) applyDefaults() {
	s.Agent = strings.TrimSpace(s.Agent)
	if s.Agent == "" {
		s.Agent = defaultDockerSandboxAgent
	}
	s.Template = strings.TrimSpace(s.Template)
	s.Memory = strings.TrimSpace(s.Memory)
	s.MachinistBinary = strings.TrimSpace(s.MachinistBinary)
	s.Binary = strings.TrimSpace(s.Binary)
	if len(s.Kits) > 0 {
		trimmed := make([]string, 0, len(s.Kits))
		for _, k := range s.Kits {
			if k = strings.TrimSpace(k); k != "" {
				trimmed = append(trimmed, k)
			}
		}
		s.Kits = trimmed
	}
	if len(s.Harnesses) > 0 {
		seen := make(map[string]struct{}, len(s.Harnesses))
		unique := make([]string, 0, len(s.Harnesses))
		for _, name := range s.Harnesses {
			name = strings.TrimSpace(name)
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			unique = append(unique, name)
		}
		slices.Sort(unique)
		s.Harnesses = unique
	}
}

// Validate checks that DockerSandbox runner configuration is well-formed.
func (s DockerSandbox) Validate() error {
	if s.Agent == "" {
		return errors.New("docker_sandbox: agent is required")
	}
	if strings.HasPrefix(s.Agent, "-") || strings.ContainsAny(s.Agent, " \t\r\n") {
		return fmt.Errorf("docker_sandbox: invalid agent %q", s.Agent)
	}
	if s.Template != "" && !dockerSandboxTemplatePattern.MatchString(s.Template) {
		return fmt.Errorf("docker_sandbox: invalid template %q", s.Template)
	}
	for _, kit := range s.Kits {
		if strings.HasPrefix(kit, "-") || strings.ContainsAny(kit, " \t\r\n") {
			return fmt.Errorf("docker_sandbox.kits: invalid kit %q", kit)
		}
	}
	if s.CPUs < 0 {
		return errors.New("docker_sandbox: cpus must be non-negative")
	}
	if s.Memory != "" && !dockerSandboxMemoryPattern.MatchString(s.Memory) {
		return fmt.Errorf("docker_sandbox: invalid memory limit %q (expected e.g. 4g or 512m)", s.Memory)
	}
	for _, name := range s.Env {
		if !environmentName.MatchString(name) {
			return fmt.Errorf("docker_sandbox.env: invalid environment variable name %q", name)
		}
	}
	for _, name := range s.Harnesses {
		if _, ok := harness.Find(name); !ok {
			return fmt.Errorf("docker_sandbox.harnesses: unknown harness %q (supported: %s)", name, strings.Join(harness.Names(), ", "))
		}
	}
	return nil
}

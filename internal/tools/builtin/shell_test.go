package builtin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"atlas/internal/settings"
)

// The exec backend picks where shell/python commands run. Local must stay the
// default so existing setups see no change; docker must fail fast and clearly
// when docker is missing or stopped, never hang.

func fakeExec(t *testing.T, probe func(context.Context) error, run func(ctx context.Context, timeout time.Duration, dir, name string, args ...string) (string, error)) {
	t.Helper()
	oldRun, oldProbe := execRun, execDockerProbe
	execRun, execDockerProbe = run, probe
	t.Cleanup(func() { execRun, execDockerProbe = oldRun, oldProbe })
}

func setExec(t *testing.T, deps Deps, cfg ExecConfig) {
	t.Helper()
	if err := deps.Settings.Set(t.Context(), settings.KeyExec, cfg); err != nil {
		t.Fatal(err)
	}
}

// An empty settings blob must normalize to the local backend with sane docker
// defaults for the day the user switches over.
func TestExecConfigNormalization(t *testing.T) {
	c := ExecConfig{}.normalized()
	if c.Backend != "local" || c.Image != "debian:stable-slim" || c.MemoryMB != 1024 || c.PidsLimit != 256 {
		t.Fatalf("defaults: %+v", c)
	}
	if got := (ExecConfig{Backend: "docker", Image: "my/img:2", MemoryMB: 512, CPUs: 2, PidsLimit: 64}).normalized(); got.Image != "my/img:2" || got.MemoryMB != 512 || got.CPUs != 2 || got.PidsLimit != 64 {
		t.Fatalf("explicit values must survive: %+v", got)
	}
	if got := (ExecConfig{Backend: "weird"}).normalized(); got.Backend != "local" {
		t.Fatalf("unknown backend must fall back to local: %+v", got)
	}
}

// With no exec settings at all, the shell tool behaves exactly as before: a plain
// host command, docker never invoked.
func TestShellDefaultsToLocalBackend(t *testing.T) {
	reg, _, _, _ := setup(t)
	called := false
	fakeExec(t, nil, func(ctx context.Context, timeout time.Duration, dir, name string, args ...string) (string, error) {
		called = true
		return "", nil
	})
	out, err := run(t, reg, "code_shell", map[string]any{"command": "echo local"})
	if err != nil || !strings.Contains(out, "local") {
		t.Fatalf("shell: %q %v", out, err)
	}
	if called {
		t.Fatal("the exec hook ran — the default backend must be plain runCmd, not the docker path")
	}
}

// The docker backend must arrive at `docker run` with the full sandbox: --rm, a
// name, network off, resource caps, read-only rootfs plus a tmpfs /tmp, the host
// uid, the working directory bind-mounted at its own path, the configured image,
// and the original command unchanged.
func TestDockerBackendBuildsSandboxedCommand(t *testing.T) {
	reg, deps, _, _ := setup(t)
	setExec(t, deps, ExecConfig{Backend: "docker"})
	work := filepath.Join(deps.DataDir, "work")
	var gotName string
	var gotArgs []string
	var gotDir string
	fakeExec(t, func(context.Context) error { return nil },
		func(ctx context.Context, timeout time.Duration, dir, name string, args ...string) (string, error) {
			gotName, gotArgs, gotDir = name, args, dir
			return "hi\n", nil
		})
	out, err := run(t, reg, "code_shell", map[string]any{"command": "echo hi"})
	if err != nil || !strings.Contains(out, "hi") {
		t.Fatalf("shell via docker: %q %v", out, err)
	}
	if gotName != "docker" || gotDir != "" {
		t.Fatalf("expected a docker CLI call without a working dir, got %q dir %q", gotName, gotDir)
	}
	has := func(ss ...string) bool {
	outer:
		for i := 0; i+len(ss) <= len(gotArgs); i++ {
			for j := range ss {
				if gotArgs[i+j] != ss[j] {
					continue outer
				}
			}
			return true
		}
		return false
	}
	if gotArgs[0] != "run" || !has("--rm") {
		t.Fatalf("not a throwaway run: %v", gotArgs)
	}
	if i := indexOf(gotArgs, "--name"); i < 0 || !strings.HasPrefix(gotArgs[i+1], "atlas-sandbox-") {
		t.Fatalf("container not named: %v", gotArgs)
	}
	for _, want := range [][]string{
		{"--network", "none"}, {"--memory", "1024m"}, {"--pids-limit", "256"},
		{"--read-only"}, {"--tmpfs", "/tmp:rw,exec,size=64m"},
		{"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())},
		{"-v", work + ":" + work}, {"-w", work},
		{"debian:stable-slim"}, {"/bin/bash", "-c", "echo hi"},
	} {
		if !has(want...) {
			t.Fatalf("docker args missing %v: %v", want, gotArgs)
		}
	}
}

func indexOf(ss []string, s string) int {
	for i, v := range ss {
		if v == s {
			return i
		}
	}
	return -1
}

// Configured caps replace the defaults, and network is only given when asked for.
func TestDockerBackendHonorsConfig(t *testing.T) {
	reg, deps, _, _ := setup(t)
	setExec(t, deps, ExecConfig{Backend: "docker", Image: "python:3.13-slim", Network: true, MemoryMB: 2048, CPUs: 3, PidsLimit: 512})
	var gotArgs []string
	fakeExec(t, func(context.Context) error { return nil },
		func(ctx context.Context, timeout time.Duration, dir, name string, args ...string) (string, error) {
			gotArgs = args
			return "", nil
		})
	if _, err := run(t, reg, "code_python", map[string]any{"code": "print(1)"}); err != nil {
		t.Fatal(err)
	}
	joined := " " + strings.Join(gotArgs, " ") + " "
	if strings.Contains(joined, " --network") {
		t.Fatalf("network was requested, --network none must be gone: %v", gotArgs)
	}
	for _, want := range []string{" --memory 2048m ", " --cpus 3 ", " --pids-limit 512 ", " python:3.13-slim ", " python3 "} {
		if !strings.Contains(joined, want) {
			t.Fatalf("docker args missing %q: %v", want, gotArgs)
		}
	}
}

// A dead or missing docker must surface as a clear, immediate tool error the
// agent can report — not a hang, and not a wall of CLI noise.
func TestDockerBackendReportsUnavailableDocker(t *testing.T) {
	reg, deps, _, _ := setup(t)
	setExec(t, deps, ExecConfig{Backend: "docker"})
	ran := false
	fakeExec(t, func(context.Context) error { return context.DeadlineExceeded },
		func(ctx context.Context, timeout time.Duration, dir, name string, args ...string) (string, error) {
			ran = true
			return "", nil
		})
	start := time.Now()
	_, err := run(t, reg, "code_shell", map[string]any{"command": "echo hi"})
	if err == nil || !strings.Contains(err.Error(), "sandbox unavailable") {
		t.Fatalf("want a clear sandbox error, got %v", err)
	}
	if ran || time.Since(start) > 5*time.Second {
		t.Fatal("a failed probe must keep docker from running anything, quickly")
	}
}

// Killing the docker CLI (the timeout path) does not stop the container, so the
// backend must follow up with a forced removal of the named container.
func TestDockerBackendRemovesKilledContainer(t *testing.T) {
	reg, deps, _, _ := setup(t)
	setExec(t, deps, ExecConfig{Backend: "docker"})
	var calls [][]string
	fakeExec(t, func(context.Context) error { return nil },
		func(ctx context.Context, timeout time.Duration, dir, name string, args ...string) (string, error) {
			calls = append(calls, append([]string{name}, args...))
			if len(calls) == 1 {
				return "partial\n[timed out after 2m0s]", nil
			}
			return "", nil
		})
	if out, _ := run(t, reg, "code_shell", map[string]any{"command": "sleep 60", "timeout_s": 1}); !strings.Contains(out, "timed out") {
		t.Fatalf("shell: %q", out)
	}
	if len(calls) != 2 {
		t.Fatalf("expected run + cleanup, got %d calls: %v", len(calls), calls)
	}
	second := " " + strings.Join(calls[1], " ") + " "
	if !strings.Contains(second, "rm -f atlas-sandbox-") {
		t.Fatalf("cleanup call was not a forced removal: %v", calls[1])
	}
}

// dockerHere skips when docker is not usable on this machine.
func dockerHere(t *testing.T) {
	t.Helper()
	if err := dockerAvailable(context.Background()); err != nil {
		t.Skipf("docker unavailable here: %v", err)
	}
}

// End to end: a real sandboxed command sees the bind-mounted workspace, cannot
// write outside it (read-only rootfs), and has no network.
func TestDockerSandboxRealRun(t *testing.T) {
	dockerHere(t)
	reg, deps, _, _ := setup(t)
	setExec(t, deps, ExecConfig{Backend: "docker"})
	work := filepath.Join(deps.DataDir, "work")

	out, err := run(t, reg, "code_shell", map[string]any{"command": "echo hi > from-sandbox.txt && cat from-sandbox.txt"})
	if err != nil || !strings.Contains(out, "hi") {
		t.Fatalf("write+read in the mounted workspace: %q %v", out, err)
	}
	if b, err := os.ReadFile(filepath.Join(work, "from-sandbox.txt")); err != nil || strings.TrimSpace(string(b)) != "hi" {
		t.Fatalf("the file must exist on the host too: %q %v", b, err)
	}

	// read-only rootfs: writing outside the mount fails
	if out, _ := run(t, reg, "code_shell", map[string]any{"command": "touch /nope 2>&1; echo exit=$?"}); !strings.Contains(out, "exit=1") {
		t.Fatalf("rootfs must be read-only: %q", out)
	}
	// tmpfs /tmp is writable scratch
	if out, _ := run(t, reg, "code_shell", map[string]any{"command": "echo x > /tmp/f && cat /tmp/f && rm /tmp/f && echo tmp-ok"}); !strings.Contains(out, "tmp-ok") {
		t.Fatalf("tmpfs /tmp must be usable scratch: %q", out)
	}
	// no network: name resolution must fail
	if out, _ := run(t, reg, "code_shell", map[string]any{"command": "getent hosts example.com; echo exit=$?"}); !strings.Contains(out, "exit=2") {
		t.Fatalf("the sandbox must not reach the network by default: %q", out)
	}
}

// A stopped sandbox must not wedge the tool: the probe fails fast and the error
// names the cause (this exercises the real probe error mapping).
func TestDockerProbeErrorIsActionable(t *testing.T) {
	if _, err := os.Stat("/usr/bin/docker"); err != nil {
		t.Skip("no docker binary here")
	}
	err := dockerAvailable(context.Background())
	if err == nil { // docker IS running here — nothing to assert
		t.Skip("docker is running here")
	}
	if !strings.Contains(err.Error(), "docker is not") {
		t.Fatalf("probe error must say what is wrong: %v", err)
	}
}

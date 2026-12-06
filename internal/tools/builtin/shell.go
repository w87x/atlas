package builtin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"atlas/internal/settings"
	"atlas/internal/tools"
)

const maxShellOut = 20000

type capped struct {
	buf       bytes.Buffer
	truncated int
}

func (c *capped) Write(p []byte) (int, error) {
	room := maxShellOut*2 - c.buf.Len()
	if room > 0 {
		if len(p) > room {
			c.buf.Write(p[:room])
			c.truncated += len(p) - room
		} else {
			c.buf.Write(p)
		}
	} else {
		c.truncated += len(p)
	}
	return len(p), nil
}

func (c *capped) String() string {
	s := c.buf.String()
	if len(s) > maxShellOut { // keep head and tail
		s = s[:maxShellOut/2] + "\n…[output truncated]…\n" + s[len(s)-maxShellOut/2:]
	} else if c.truncated > 0 {
		s += "\n…[output truncated]"
	}
	return s
}

func runCmd(ctx context.Context, timeout time.Duration, dir string, name string, args ...string) (string, error) {
	if timeout <= 0 || timeout > 30*time.Minute {
		timeout = 2 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	out := &capped{}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	res := out.String()
	switch {
	case ctx.Err() != nil: // the caller's own deadline or cancellation, not this command's timeout
		return res + "\n[stopped: the tool call was cancelled or hit its overall time limit]", nil
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		return res + fmt.Sprintf("\n[timed out after %s]", timeout), nil
	case err != nil:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return res + fmt.Sprintf("\n[exit status %d]", ee.ExitCode()), nil
		}
		return res, err
	}
	if strings.TrimSpace(res) == "" {
		return "(no output, exit 0)", nil
	}
	return res, nil
}

// ── exec backends ───────────────────────────────────────────────────────────────

// ExecConfig (settings key "exec") chooses where the code_shell and code_python tools run
// their commands: "local" on the host (the default — nothing changes for existing
// setups) or "docker", inside a throwaway sandbox container like Hermes/OpenClaw's:
// the working directory bind-mounted, everything else a read-only rootfs with a
// tmpfs /tmp, no network unless asked for, and CPU/memory/process caps.
type ExecConfig struct {
	Backend string `json:"backend"` // "local" (default) | "docker"
	// Image is the docker image to run. The default debian:stable-slim has bash
	// (code_shell runs /bin/bash -c; alpine does not); for code_python
	// pick an image that also has python3, e.g. python:3.13-slim.
	Image     string `json:"image"`
	Network   bool   `json:"network"`    // give the sandbox network access (default: none)
	MemoryMB  int    `json:"memory_mb"`  // container memory cap; 0 → 1024
	CPUs      int    `json:"cpus"`       // container CPU cap; 0 → unlimited
	PidsLimit int    `json:"pids_limit"` // max processes in the container; 0 → 256
}

// normalized fills in the defaults so a partially-filled settings blob behaves sanely.
func (c ExecConfig) normalized() ExecConfig {
	if c.Backend != "docker" {
		c.Backend = "local"
	}
	if strings.TrimSpace(c.Image) == "" {
		c.Image = "debian:stable-slim"
	}
	if c.MemoryMB <= 0 {
		c.MemoryMB = 1024
	}
	if c.PidsLimit <= 0 {
		c.PidsLimit = 256
	}
	return c
}

// execRun runs one raw command; execDockerProbe reports whether docker is usable.
// Both are swapped out by tests.
var (
	execRun         = runCmd
	execDockerProbe = dockerAvailable
)

// runExec runs a command on the configured exec backend (settings key "exec",
// read at call time like every other tool setting): "local" runs it exactly as
// before, "docker" inside a throwaway sandbox container.
func (d Deps) runExec(ctx context.Context, timeout time.Duration, dir, name string, args ...string) (string, error) {
	cfg := settings.Load(ctx, d.Settings, settings.KeyExec, ExecConfig{}).normalized()
	if cfg.Backend == "docker" {
		return runDocker(ctx, timeout, cfg, dir, name, args...)
	}
	return runCmd(ctx, timeout, dir, name, args...)
}

// dockerState caches the docker liveness probe: it runs before every sandboxed
// command, and a healthy daemon should not be re-queried on each of a run's many
// shell calls.
var dockerState struct {
	mu    sync.Mutex
	at    time.Time
	alive bool
}

// dockerAvailable checks cheaply (docker version, 5s cap) that the docker CLI
// exists and the daemon answers, so a missing or stopped docker fails fast with
// a clear error instead of a hang or a wall of CLI noise the agent cannot act on.
func dockerAvailable(ctx context.Context) error {
	dockerState.mu.Lock()
	fresh := dockerState.alive && time.Since(dockerState.at) < 30*time.Second
	dockerState.mu.Unlock()
	if fresh {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, "docker", "version", "--format", "{{.Server.Version}}")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err := cmd.Run()
	dockerState.mu.Lock()
	dockerState.at, dockerState.alive = time.Now(), err == nil
	dockerState.mu.Unlock()
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return errors.New("docker is not running (cannot connect to the daemon)")
	}
	return errors.New("docker is not installed (or not on PATH)")
}

// randHex is a short random suffix for container names.
func randHex() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

// runDocker runs one command inside a throwaway container (docker run --rm):
// the working directory is bind-mounted at the same path so cwd and the paths the
// agent talks about keep working, the root filesystem is read-only with a tmpfs
// /tmp for scratch, the network is off unless configured on, resource caps
// (memory/cpus/pids) apply, and the container runs as the atlas user's uid/gid so
// files it writes into the mounted workspace belong to the host user, not root.
func runDocker(ctx context.Context, timeout time.Duration, cfg ExecConfig, dir, name string, args ...string) (string, error) {
	if err := execDockerProbe(ctx); err != nil {
		return "", fmt.Errorf("sandbox unavailable: %v — start Docker or switch the exec backend back to local in settings", err)
	}
	cname := fmt.Sprintf("atlas-sandbox-%d-%s", os.Getpid(), randHex())
	dargs := []string{"run", "--rm", "--name", cname}
	if !cfg.Network {
		dargs = append(dargs, "--network", "none")
	}
	if cfg.MemoryMB > 0 {
		dargs = append(dargs, "--memory", fmt.Sprintf("%dm", cfg.MemoryMB))
	}
	if cfg.CPUs > 0 {
		dargs = append(dargs, "--cpus", strconv.Itoa(cfg.CPUs))
	}
	if cfg.PidsLimit > 0 {
		dargs = append(dargs, "--pids-limit", strconv.Itoa(cfg.PidsLimit))
	}
	// (docker's default tmpfs is noexec, which breaks builds that run scripts from /tmp)
	dargs = append(dargs, "--read-only", "--tmpfs", "/tmp:rw,exec,size=64m", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()))
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			if st, err := os.Stat(abs); err == nil && st.IsDir() {
				dargs = append(dargs, "-v", abs+":"+abs, "-w", abs)
			}
		}
	}
	dargs = append(dargs, cfg.Image, name)
	dargs = append(dargs, args...)
	res, err := execRun(ctx, timeout, "", "docker", dargs...)
	// Killing the docker CLI does NOT stop the container, so when the run was cut
	// short by the timeout (or the tool call was cancelled) sweep the container up;
	// a normally finished one removes itself (--rm).
	if err == nil && (strings.Contains(res, "[timed out after") || strings.Contains(res, "[stopped:")) {
		kctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = execRun(kctx, 10*time.Second, "", "docker", "rm", "-f", cname)
	}
	return res, err
}

func registerShell(reg *tools.Registry, d Deps) {
	work := filepath.Join(d.DataDir, "work")
	_ = os.MkdirAll(work, 0o755)
	reg.Register(
		&tools.Tool{
			Name: "code_shell", Category: "code", Risk: tools.RiskExec, Timeout: 31 * time.Minute,
			Description: "Run a quick shell command (bash) and get its output — the right tool for ls, cat, head, grep, wc, small scripts. Default working dir is the atlas workspace. Output is truncated to ~20 KB; commands time out (default 2 min) and block your turn while they run, so for anything long (downloads, builds, transfers) use process_start (or download_start for files and videos) instead of raising the timeout.",
			Params: tools.Obj("command", tools.Str("command", "the command line"), tools.Str("cwd", "working directory (default workspace)"),
				tools.Int("timeout_s", "timeout in seconds (max 1800)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Command  string `json:"command"`
					Cwd      string `json:"cwd"`
					TimeoutS int    `json:"timeout_s"`
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Command) == "" {
					return "", errors.New("empty command")
				}
				dir := work
				if a.Cwd != "" {
					dir = expandHome(a.Cwd)
				}
				return d.runExec(ctx, time.Duration(a.TimeoutS)*time.Second, dir, "/bin/bash", "-c", a.Command)
			},
		},
		&tools.Tool{
			Name: "code_python", Category: "code", Risk: tools.RiskExec, Timeout: 31 * time.Minute,
			Description: "Run a Python 3 script (stdlib and whatever is installed). Use print() for output. Good for data crunching and quick calculations.",
			Params:      tools.Obj("code", tools.Str("code", "python source"), tools.Int("timeout_s", "timeout in seconds")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Code     string `json:"code"`
					TimeoutS int    `json:"timeout_s"`
				}](raw)
				if err != nil {
					return "", err
				}
				f, err := os.CreateTemp(work, "snippet-*.py")
				if err != nil {
					return "", err
				}
				defer os.Remove(f.Name())
				if _, err := f.WriteString(a.Code); err != nil {
					return "", err
				}
				f.Close()
				return d.runExec(ctx, time.Duration(a.TimeoutS)*time.Second, work, "python3", f.Name())
			},
		},
	)
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

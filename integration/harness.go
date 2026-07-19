//go:build integration

// Package integration provides a Harness for end-to-end tests that run the
// real noplin server binary and drive it with the official `joplin` npm CLI
// acting as a sync client.
//
// The harness never touches anything outside t.TempDir() and the repo's
// integration/ directory (for the built binary cache and the joplin CLI in
// node_modules). It never reads or writes files under internal/ or cmd/.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// repoRoot is the absolute path to the repository root (parent of
// integration/), computed from this source file's own path so it works
// regardless of the test binary's working directory.
func repoRoot() string {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		panic("integration: unable to determine source file location")
	}
	// thisFile is .../integration/harness.go
	return filepath.Dir(filepath.Dir(thisFile))
}

var (
	buildOnce sync.Once
	buildErr  error
	builtPath string
)

// buildServerBinary compiles cmd/noplin exactly once per test run (process
// lifetime) into integration/.bin/noplin, and reuses it for every test/Harness
// that calls StartServer afterwards.
func buildServerBinary(t *testing.T) string {
	buildOnce.Do(func() {
		root := repoRoot()
		binDir := filepath.Join(root, "integration", ".bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			buildErr = fmt.Errorf("mkdir %s: %w", binDir, err)
			return
		}
		out := filepath.Join(binDir, "noplin")
		goBin := filepath.Join(root, ".toolchain", "go", "bin", "go")
		if _, err := os.Stat(goBin); err != nil {
			buildErr = fmt.Errorf("go toolchain not found at %s: %w", goBin, err)
			return
		}
		cmd := exec.Command(goBin, "build", "-o", out, "./cmd/noplin")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		var stderr bytes.Buffer
		cmd.Stdout = &stderr
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			buildErr = fmt.Errorf("build noplin binary: %w\n%s", err, stderr.String())
			return
		}
		builtPath = out
	})
	if buildErr != nil {
		t.Fatalf("building noplin server binary: %v", buildErr)
	}
	return builtPath
}

// freePort asks the OS for a free TCP port on 127.0.0.1 by binding to :0 and
// immediately releasing it. The config file format doesn't support
// listen="127.0.0.1:0" (the server would bind to an OS-assigned port that
// we'd then have no way to discover), so we pick the port up front instead.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freePort: %v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// Harness bundles a running noplin server and the paths a test needs to
// drive it and its data.
type Harness struct {
	BinPath    string // path to the built noplin binary
	ConfigPath string // path to the config.toml used to start the server
	DataDir    string // server data_dir
	Addr       string // "127.0.0.1:<port>"
	BaseURL    string // "http://127.0.0.1:<port>"
	StderrPath string // server stderr log, for debugging test failures

	// ExtraConfig, when set before StartServer, is appended verbatim to the
	// generated config.toml (after the [web] section — start it with a section
	// header, e.g. "[features]\n...").
	ExtraConfig string

	cmd *exec.Cmd
}

// StartServer builds the noplin binary (once per test run), writes a fresh
// config.toml into t.TempDir(), starts `noplin serve --config <toml>` with
// stderr teed to a file, waits for /api/ping to respond, and registers
// cleanup to kill the process. It populates h's fields in place.
func (h *Harness) StartServer(t *testing.T) {
	t.Helper()

	bin := buildServerBinary(t)

	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir data dir: %v", err)
	}

	port := freePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	baseURL := "http://" + addr

	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := fmt.Sprintf(`listen = %q
base_url = %q
env = "dev"
data_dir = %q
log_level = "debug"

[web]
enabled = true
# Tests talk plain HTTP to 127.0.0.1; Secure cookies would never be sent.
secure_cookies = false
`, addr, baseURL, dataDir)
	cfgBody += h.ExtraConfig
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	stderrPath := filepath.Join(dir, "server.stderr.log")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatalf("create stderr log: %v", err)
	}

	cmd := exec.Command(bin, "serve", "--config", cfgPath)
	cmd.Stdout = stderrFile
	cmd.Stderr = stderrFile
	if err := cmd.Start(); err != nil {
		stderrFile.Close()
		t.Fatalf("start noplin serve: %v", err)
	}

	h.BinPath = bin
	h.ConfigPath = cfgPath
	h.DataDir = dataDir
	h.Addr = addr
	h.BaseURL = baseURL
	h.StderrPath = stderrPath
	h.cmd = cmd

	t.Cleanup(func() {
		if h.cmd.Process != nil {
			_ = h.cmd.Process.Kill()
			_, _ = h.cmd.Process.Wait()
		}
		stderrFile.Close()
	})

	waitForPing(t, h)
}

// waitForPing polls GET /api/ping until it returns 200 or the process exits
// or 10 seconds elapse.
func waitForPing(t *testing.T, h *Harness) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	client := &http.Client{Timeout: 500 * time.Millisecond}
	var lastErr error
	for time.Now().Before(deadline) {
		if h.cmd.ProcessState != nil && h.cmd.ProcessState.Exited() {
			t.Fatalf("noplin serve exited early (see %s):\n%s", h.StderrPath, readFileOrEmpty(h.StderrPath))
		}
		resp, err := client.Get(h.BaseURL + "/api/ping")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			lastErr = fmt.Errorf("unexpected status %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("server never became ready at %s/api/ping: %v\nstderr log (%s):\n%s",
		h.BaseURL, lastErr, h.StderrPath, readFileOrEmpty(h.StderrPath))
}

func readFileOrEmpty(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("<unreadable: %v>", err)
	}
	return string(b)
}

// CreateUser runs `noplin user add --config <toml> --email <e> --password <p> [--admin]`
// against this harness's server and fails the test on a non-zero exit.
func (h *Harness) CreateUser(t *testing.T, email, password string, admin bool) {
	t.Helper()
	args := []string{"user", "add", "--config", h.ConfigPath, "--email", email, "--password", password}
	if admin {
		args = append(args, "--admin")
	}
	cmd := exec.Command(h.BinPath, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("noplin user add %s failed: %v\n%s", email, err, out)
	}
}

// Ping is a small helper for callers that want to sanity-check
// connectivity/response shape directly (used mostly for debugging, not
// asserted on by tests).
func (h *Harness) Ping(ctx context.Context) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.BaseURL+"/api/ping", nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var v map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// JoplinCLI wraps a single joplin CLI profile directory, driving the
// official `joplin` npm package (installed under integration/node_modules)
// as a Joplin Cloud/sync-server-compatible client.
type JoplinCLI struct {
	ProfileDir string
	binPath    string // absolute path to node_modules/.bin/joplin

	serverURL string
	email     string
	password  string
}

// NewClient creates a fresh joplin CLI profile under t.TempDir(), pointed at
// serverURL with the given credentials (stored for the Configure helper).
// The profile is not configured or synced yet; call Configure and then Sync
// explicitly.
func NewClient(t *testing.T, serverURL, email, password string) *JoplinCLI {
	t.Helper()

	root := repoRoot()
	bin := filepath.Join(root, "integration", "node_modules", ".bin", "joplin")
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("joplin CLI not found at %s (did you run `npm install` in integration/?): %v", bin, err)
	}

	profile := t.TempDir()

	c := &JoplinCLI{
		ProfileDir: profile,
		binPath:    bin,
		serverURL:  serverURL,
		email:      email,
		password:   password,
	}

	// The joplin CLI insists on a locale being set before most commands will
	// run cleanly in a brand-new profile; set it explicitly here (during
	// construction, not as part of Configure) so it's deterministic and
	// non-interactive regardless of which commands the test runs afterwards.
	if out, err := c.Run("config", "locale", "en_US"); err != nil {
		t.Fatalf("joplin config locale: %v\n%s", err, out)
	}

	return c
}

// Run invokes the joplin CLI with --profile <dir> plus the given args and
// returns combined stdout+stderr. All joplin CLI subcommands used by this
// harness (config, mkbook, use, mknote, ls, sync) are one-shot and
// non-interactive; the interactive REPL is never engaged because we always
// pass a command as argv, not bare `joplin` with no args.
func (c *JoplinCLI) Run(args ...string) (string, error) {
	fullArgs := append([]string{"--profile", c.ProfileDir}, args...)
	cmd := exec.Command(c.binPath, fullArgs...)
	// Never let the child inherit our stdin: even in one-shot mode a stray
	// read would hang the test suite instead of failing fast.
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// RunTimeout is like Run but with an explicit timeout, used for commands
// (sync) that can legitimately take a while.
func (c *JoplinCLI) RunTimeout(timeout time.Duration, args ...string) (string, error) {
	fullArgs := append([]string{"--profile", c.ProfileDir}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.binPath, fullArgs...)
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return string(out), fmt.Errorf("joplin %v timed out after %s: %w", args, timeout, ctx.Err())
	}
	return string(out), err
}

// Configure points this profile at sync target 9 (Joplin Server / Noplin
// Server compatible) using the serverURL/email/password given to NewClient.
func (c *JoplinCLI) Configure(t *testing.T) {
	t.Helper()
	steps := [][]string{
		{"config", "sync.target", "9"},
		{"config", "sync.9.path", c.serverURL},
		{"config", "sync.9.username", c.email},
		{"config", "sync.9.password", c.password},
	}
	for _, args := range steps {
		if out, err := c.Run(args...); err != nil {
			t.Fatalf("joplin %v failed: %v\n%s", args, err, out)
		}
	}
}

// Sync runs `joplin sync` with a generous timeout and returns the combined
// stdout+stderr output plus any error (including a non-zero exit).
func (c *JoplinCLI) Sync() (string, error) {
	return c.RunTimeout(120*time.Second, "sync")
}

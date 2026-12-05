package tool

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	fence "github.com/Use-Tusk/fence/pkg/fence"
)

type spyBashOperations struct {
	called  bool
	command string
	cwd     string
	options BashExecOptions
	result  BashExecResult
	err     error
}

func (s *spyBashOperations) Exec(_ context.Context, command string, cwd string, options BashExecOptions) (BashExecResult, error) {
	s.called = true
	s.command = command
	s.cwd = cwd
	s.options = options
	return s.result, s.err
}

func TestFenceConfigDisablesWildcardAndEnforcesNetworkIsolation(t *testing.T) {
	root := t.TempDir()
	ws := WorkspaceConfig{
		Root:           root,
		ReadOnlyPaths:  []string{"AGENTS.md"},
		CommandSandbox: CommandSandboxFence,
	}

	cfg, canonRoot, err := buildFenceConfig(ws)
	if err != nil {
		t.Fatalf("buildFenceConfig() error = %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate() error = %v", err)
	}
	if slices.Contains(cfg.Network.AllowedDomains, "*") {
		t.Fatalf("AllowedDomains must never contain wildcard '*': got %v", cfg.Network.AllowedDomains)
	}
	if len(cfg.Network.AllowedDomains) != 0 {
		t.Fatalf("expected default-deny empty AllowedDomains, got %v", cfg.Network.AllowedDomains)
	}
	if cfg.Network.AllowLocalOutbound == nil || *cfg.Network.AllowLocalOutbound {
		t.Fatalf("expected AllowLocalOutbound = false, got %v", cfg.Network.AllowLocalOutbound)
	}
	if cfg.Network.AllowLocalBinding {
		t.Fatalf("expected AllowLocalBinding = false")
	}
	if cfg.Network.AllowAllUnixSockets || len(cfg.Network.AllowUnixSockets) > 0 {
		t.Fatalf("expected Unix sockets denied, got all=%v list=%v", cfg.Network.AllowAllUnixSockets, cfg.Network.AllowUnixSockets)
	}
	if !cfg.Filesystem.DefaultDenyRead {
		t.Fatalf("expected DefaultDenyRead = true")
	}
	if !slices.Contains(cfg.Filesystem.AllowRead, canonRoot) {
		t.Fatalf("AllowRead = %v, want %q", cfg.Filesystem.AllowRead, canonRoot)
	}
	if !slices.Contains(cfg.Filesystem.AllowWrite, canonRoot) {
		t.Fatalf("AllowWrite = %v, want %q", cfg.Filesystem.AllowWrite, canonRoot)
	}
	wantRO := filepath.Join(canonRoot, "AGENTS.md")
	if !slices.Contains(cfg.Filesystem.DenyWrite, wantRO) {
		t.Fatalf("DenyWrite = %v, want %q", cfg.Filesystem.DenyWrite, wantRO)
	}
}

func TestFenceWrapCommandEnforcesNetworkAndReadOnlyMounts(t *testing.T) {
	if !fence.IsSupported() {
		t.Skip("fence unsupported on this platform")
	}

	root := t.TempDir()
	agentsPath := filepath.Join(root, "AGENTS.md")
	if err := os.WriteFile(agentsPath, []byte("policy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	canonRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		canonRoot = filepath.Clean(root)
	}
	canonAgents := filepath.Join(canonRoot, "AGENTS.md")

	ws := WorkspaceConfig{
		Root:           root,
		ReadOnlyPaths:  []string{"AGENTS.md"},
		CommandSandbox: CommandSandboxFence,
	}

	spy := &spyBashOperations{result: BashExecResult{Output: "ok"}}
	ops := fenceBashOperations{
		workspace: ws,
		local:     spy,
	}

	_, err = ops.Exec(context.Background(), "printf ok", root, BashExecOptions{})
	if err != nil {
		if strings.Contains(err.Error(), "bwrap") || strings.Contains(err.Error(), "socat") {
			t.Skipf("sandbox host dependency missing: %v", err)
		}
		t.Fatalf("Exec() error = %v", err)
	}
	if !spy.called {
		t.Fatal("expected spy local.Exec to be called")
	}

	// BUG-06: host env must never pass sandbox-writable HOME.
	if home, ok := spy.options.Env["HOME"]; ok && home != "" {
		if pathWithin(canonRoot, home) || pathWithin(root, home) {
			t.Fatalf("BUG-06: host env passed sandbox-writable HOME=%q", home)
		}
	}
	// Sandbox env must be exported inside the wrapped command instead.
	wantSandboxHome := filepath.Join(canonRoot, ".home")
	if !strings.Contains(spy.command, "HOME="+shellSingleQuote(wantSandboxHome)) &&
		!strings.Contains(spy.command, wantSandboxHome) {
		t.Fatalf("expected sandbox command to set HOME=%q, wrapped=%q", wantSandboxHome, spy.command)
	}

	switch runtime.GOOS {
	case "linux":
		// BUG-07: if bwrap --unshare-net works on this host, our wrapped command
		// MUST include --unshare-net (whereas wildcard "*" omits it).
		if err := exec.Command("bwrap", "--unshare-net", "--ro-bind", "/", "/", "--", "true").Run(); err == nil {
			if !strings.Contains(spy.command, "--unshare-net") {
				t.Fatalf("BUG-07: expected bwrap command to include --unshare-net, got:\n%s", spy.command)
			}
		}
		bindRoot := "--bind " + canonRoot + " " + canonRoot
		roAgents := "--ro-bind " + canonAgents + " " + canonAgents
		bindIdx := strings.Index(spy.command, bindRoot)
		roIdx := strings.Index(spy.command, roAgents)
		if bindIdx == -1 {
			t.Fatalf("expected bwrap command to bind workspace root %q, got: %s", bindRoot, spy.command)
		}
		if roIdx == -1 {
			t.Fatalf("expected bwrap command to ro-bind read-only path %q, got: %s", roAgents, spy.command)
		}
		if lastBindIdx := strings.LastIndex(spy.command, bindRoot); lastBindIdx > roIdx {
			t.Fatalf("BUG-13: workspace --bind at %d appears AFTER read-only --ro-bind at %d (shadowing DenyWrite):\n%s",
				lastBindIdx, roIdx, spy.command)
		}
	case "darwin":
		if strings.Contains(spy.command, "(allow network*)") {
			t.Fatalf("BUG-07: macOS Seatbelt profile must not emit (allow network*): %s", spy.command)
		}
	}
}

func TestFenceConfigCanonicalizesSymlinkedWorkspaceRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires non-windows")
	}

	realRoot := t.TempDir()
	symlinkRoot := filepath.Join(t.TempDir(), "ws-link")
	if err := os.Symlink(realRoot, symlinkRoot); err != nil {
		t.Fatal(err)
	}
	canonReal, err := filepath.EvalSymlinks(realRoot)
	if err != nil {
		canonReal = filepath.Clean(realRoot)
	}

	cfg, root, err := buildFenceConfig(WorkspaceConfig{
		Root:          symlinkRoot,
		ReadOnlyPaths: []string{"AGENTS.md"},
	})
	if err != nil {
		t.Fatalf("buildFenceConfig() error = %v", err)
	}
	if root != canonReal {
		t.Fatalf("root = %q, want canonical %q", root, canonReal)
	}
	if !slices.Contains(cfg.Filesystem.DenyWrite, filepath.Join(canonReal, "AGENTS.md")) {
		t.Fatalf("DenyWrite = %v, want canonical AGENTS.md", cfg.Filesystem.DenyWrite)
	}
}

func TestFenceCommandPolicyStillBlocksDangerousCommandsWithEnvPreamble(t *testing.T) {
	if !fence.IsSupported() {
		t.Skip("fence unsupported on this platform")
	}

	root := t.TempDir()
	ws := WorkspaceConfig{
		Root:           root,
		CommandSandbox: CommandSandboxFence,
	}
	spy := &spyBashOperations{}
	ops := fenceBashOperations{
		workspace: ws,
		local:     spy,
	}

	_, err := ops.Exec(context.Background(), "reboot", root, BashExecOptions{})
	if err == nil {
		t.Fatal("expected dangerous command 'reboot' to be blocked by fence command policy")
	}
	if spy.called {
		t.Fatal("blocked command must not reach local.Exec")
	}
}

func TestFenceRejectsDisabledWorkspace(t *testing.T) {
	ops := NewFenceBashOperations(WorkspaceConfig{})
	if _, err := ops.Exec(context.Background(), "printf hi", ".", BashExecOptions{}); err == nil {
		t.Fatal("expected error when workspace root is empty")
	}
}

package tool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	fence "github.com/Use-Tusk/fence/pkg/fence"
)

type fenceBashOperations struct {
	workspace WorkspaceConfig
	local     BashOperations
}

func NewFenceBashOperations(workspace WorkspaceConfig) BashOperations {
	return fenceBashOperations{
		workspace: workspace,
		local:     CreateLocalBashOperations(),
	}
}

func (o fenceBashOperations) Exec(ctx context.Context, command string, cwd string, options BashExecOptions) (BashExecResult, error) {
	cfg, root, err := buildFenceConfig(o.workspace)
	if err != nil {
		return BashExecResult{}, err
	}

	sandboxEnv := workspaceEnv(o.workspace)
	if options.Env != nil {
		sandboxEnv = options.Env
	}
	innerCommand := wrapCommandWithEnv(command, sandboxEnv)

	manager := fence.NewManager(cfg, false, false)
	defer manager.Cleanup()
	manager.SetShellOptions("default", false)

	wrapped, err := manager.WrapCommandInDir(innerCommand, root)
	if err != nil {
		return BashExecResult{}, err
	}

	hostOptions := options
	hostOptions.Env = hostFenceEnv()
	return o.local.Exec(ctx, wrapped, root, hostOptions)
}

func buildFenceConfig(workspace WorkspaceConfig) (*fence.Config, string, error) {
	if !workspace.Enabled() {
		return nil, "", fmt.Errorf("fence sandbox requires workspace root")
	}
	rawRoot := workspace.rootClean()
	root := workspace.canonicalRoot()

	cfg := fence.DefaultConfig()
	// Keep AllowedDomains empty (default-deny) and NEVER set "*" — fence treats
	// wildcard "*" as disabling network namespace isolation on Linux and emitting
	// (allow network*) on macOS, which defeats AllowLocalOutbound=false.
	cfg.Network.AllowedDomains = []string{}
	allowLocalOutbound := false
	cfg.Network.AllowLocalOutbound = &allowLocalOutbound
	cfg.Network.AllowLocalBinding = false
	cfg.Network.AllowAllUnixSockets = false
	cfg.Network.AllowUnixSockets = nil

	cfg.Filesystem.DefaultDenyRead = true
	cfg.Filesystem.AllowRead = []string{root}
	cfg.Filesystem.AllowWrite = []string{root}

	seenDeny := make(map[string]bool, len(workspace.ReadOnlyPaths))
	addDenyWrite := func(path string) {
		path = filepath.Clean(path)
		if path == "" || seenDeny[path] {
			return
		}
		seenDeny[path] = true
		cfg.Filesystem.DenyWrite = append(cfg.Filesystem.DenyWrite, path)
	}
	for _, readOnly := range workspace.ReadOnlyPaths {
		roRel, ok := normalizeReadOnlyRel(rawRoot, root, readOnly)
		if !ok {
			continue
		}
		if roRel == "." {
			addDenyWrite(root)
			continue
		}
		addDenyWrite(filepath.Join(root, filepath.FromSlash(roRel)))
		if canonRel, err := walkAndResolveSymlinks(rawRoot, root, roRel, readOnly); err == nil {
			if canonRel == "." {
				addDenyWrite(root)
			} else {
				addDenyWrite(filepath.Join(root, filepath.FromSlash(canonRel)))
			}
		}
	}

	return cfg, root, nil
}

func workspaceEnv(workspace WorkspaceConfig) map[string]string {
	root := workspace.canonicalRoot()
	home := filepath.Join(root, filepath.FromSlash(workspace.homeDir()))
	tmp := filepath.Join(root, filepath.FromSlash(workspace.tempDir()))
	env := map[string]string{
		"HOME":   home,
		"PWD":    root,
		"TMPDIR": tmp,
		"LANG":   "C.UTF-8",
		"TERM":   "dumb",
		"PATH":   "/usr/local/bin:/usr/bin:/bin",
	}
	for key, value := range workspace.Env {
		env[key] = value
	}
	return env
}

// hostFenceEnv returns a minimal host-only environment for launching the
// sandbox wrapper process itself. It intentionally omits sandbox-writable HOME
// and user workspace env variables so the unsandboxed host shell cannot source
// profile files or execute hooks controlled by the sandbox.
func hostFenceEnv() map[string]string {
	pathEnv := strings.TrimSpace(os.Getenv("PATH"))
	if pathEnv == "" {
		pathEnv = "/usr/local/bin:/usr/bin:/bin"
	}
	return map[string]string{
		"PATH": pathEnv,
		"LANG": "C.UTF-8",
		"TERM": "dumb",
	}
}

func wrapCommandWithEnv(command string, env map[string]string) string {
	if len(env) == 0 {
		return command
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		if isValidShellVarName(k) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return command
	}
	slices.Sort(keys)

	var b strings.Builder
	b.WriteString("export")
	for _, k := range keys {
		b.WriteByte(' ')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(shellSingleQuote(env[k]))
	}
	// Terminate with ";" before "\n" so fence's command policy parser splits
	// the export preamble from the user command cleanly.
	b.WriteString(";\n")
	b.WriteString(command)
	return b.String()
}

func isValidShellVarName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

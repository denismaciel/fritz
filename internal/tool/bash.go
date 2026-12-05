package tool

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	DefaultBashOutputMaxBytes = 128 * 1024

	// maxBashTimeoutSeconds caps float timeout conversion well below
	// math.MaxInt64/time.Second (~9.22e9s) to prevent float64->int64 overflow.
	maxBashTimeoutSeconds = 9_000_000_000
	maxBashTimeout        = time.Duration(maxBashTimeoutSeconds) * time.Second
)

type bashTool struct {
	root           string
	operations     BashOperations
	commandPrefix  string
	defaultTimeout time.Duration
	outputMaxBytes int
	spillDir       string
}

type BashExecOptions struct {
	Timeout    time.Duration
	MaxBytes   int
	SpillDir   string
	Env        map[string]string
	OnOutput   func(string) error
	LineBuffer bool
}

type BashExecResult struct {
	Output         string
	ExitCode       int
	Cancelled      bool
	TimedOut       bool
	Truncated      bool
	FullOutputPath string
}

type BashOperations interface {
	Exec(ctx context.Context, command string, cwd string, options BashExecOptions) (BashExecResult, error)
}

type localBashOperations struct{}

type BashToolOption func(*bashTool)

func WithCommandPrefix(prefix string) BashToolOption {
	return func(t *bashTool) {
		t.commandPrefix = prefix
	}
}

func WithBashOperations(operations BashOperations) BashToolOption {
	return func(t *bashTool) {
		t.operations = operations
	}
}

func WithDefaultTimeout(timeout time.Duration) BashToolOption {
	return func(t *bashTool) {
		t.defaultTimeout = timeout
	}
}

func WithOutputMaxBytes(maxBytes int) BashToolOption {
	return func(t *bashTool) {
		t.outputMaxBytes = maxBytes
	}
}

func WithBashSpillDir(spillDir string) BashToolOption {
	return func(t *bashTool) {
		t.spillDir = spillDir
	}
}

func CreateLocalBashOperations() BashOperations {
	return localBashOperations{}
}

func ExecuteBash(ctx context.Context, command string, cwd string, options BashExecOptions) (BashExecResult, error) {
	return localBashOperations{}.Exec(ctx, command, cwd, options)
}

func NewBashTool(root string, options ...BashToolOption) Tool {
	tool := bashTool{
		root:           root,
		operations:     CreateLocalBashOperations(),
		defaultTimeout: 30 * time.Second,
		outputMaxBytes: DefaultBashOutputMaxBytes,
	}
	for _, option := range options {
		option(&tool)
	}
	return tool
}

func (t bashTool) Definition() Definition {
	return Definition{
		Name:          "bash",
		Description:   "Run a shell command in the current working directory.",
		PromptSnippet: "Execute shell commands",
		PromptGuidelines: []string{
			"Prefer rg over grep in shell commands when available.",
		},
		Parameters: Parameters{
			Type: "object",
			Properties: map[string]Property{
				"command": {Type: "string", Description: "Shell command"},
				"timeout": {Type: "number", Description: "Timeout in seconds"},
			},
			Required: []string{"command"},
		},
	}
}

func (t bashTool) Run(ctx context.Context, call Call) (Result, error) {
	command, ok := call.Args["command"].(string)
	if !ok || strings.TrimSpace(command) == "" {
		err := errors.New("missing required arg: command")
		return errorResult(call, err), err
	}

	timeout := resolveBashTimeout(call.Args["timeout"], t.defaultTimeout)

	if t.commandPrefix != "" {
		command = t.commandPrefix + "\n" + command
	}

	execResult, err := t.operations.Exec(ctx, command, t.root, BashExecOptions{
		Timeout:  timeout,
		MaxBytes: t.outputMaxBytes,
		SpillDir: t.resolvedSpillDir(),
	})
	if err != nil {
		result := ErrorTextResult(call, err)
		if execResult.Output != "" {
			result.Parts = []ContentPart{TextPart(strings.TrimRight(execResult.Output, "\n"))}
		}
		result.Details = BashResultDetails{
			ExitCode:       execResult.ExitCode,
			TimedOut:       execResult.TimedOut,
			Cancelled:      execResult.Cancelled,
			Truncated:      execResult.Truncated,
			FullOutputPath: execResult.FullOutputPath,
		}
		return result, err
	}

	content := strings.TrimRight(execResult.Output, "\n")
	if content == "" {
		content = "(no output)"
	}
	return Result{
		CallID: call.ID,
		Name:   call.Name,
		Parts:  []ContentPart{TextPart(content)},
		Details: BashResultDetails{
			ExitCode:       execResult.ExitCode,
			TimedOut:       execResult.TimedOut,
			Cancelled:      execResult.Cancelled,
			Truncated:      execResult.Truncated,
			FullOutputPath: execResult.FullOutputPath,
		},
	}, nil
}

func resolveBashTimeout(raw any, defaultTimeout time.Duration) time.Duration {
	if defaultTimeout < 0 {
		defaultTimeout = 0
	}
	if raw == nil {
		return defaultTimeout
	}
	timeoutSeconds := floatArg(raw)
	if math.IsNaN(timeoutSeconds) || timeoutSeconds <= 0 {
		return defaultTimeout
	}
	if math.IsInf(timeoutSeconds, 1) || timeoutSeconds >= maxBashTimeoutSeconds {
		return maxBashTimeout
	}
	d := time.Duration(timeoutSeconds * float64(time.Second))
	if d <= 0 {
		return time.Nanosecond
	}
	return d
}

func (t bashTool) resolvedSpillDir() string {
	spillDir := strings.TrimSpace(t.spillDir)
	if spillDir != "" {
		return spillDir
	}
	return defaultBashSpillDir(t.root)
}

func defaultBashSpillDir(root string) string {
	spillDir := filepath.Join(os.TempDir(), "fritz-spills")
	if !pathWithin(root, spillDir) {
		return spillDir
	}
	if runtime.GOOS != "windows" {
		return "/tmp/fritz-spills"
	}
	return ""
}

func pathWithin(root string, path string) bool {
	root = strings.TrimSpace(root)
	if root == "" {
		return false
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (o localBashOperations) Exec(ctx context.Context, command string, cwd string, options BashExecOptions) (BashExecResult, error) {
	if _, err := os.Stat(cwd); err != nil {
		return BashExecResult{}, fmt.Errorf("working directory does not exist: %s", cwd)
	}

	timeout := options.Timeout
	if timeout < 0 {
		return BashExecResult{}, fmt.Errorf("invalid negative timeout: %s", timeout)
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		result := BashExecResult{ExitCode: -1}
		if errors.Is(err, context.DeadlineExceeded) {
			result.TimedOut = true
			return result, fmt.Errorf("command timed out after %d seconds", int64(timeout/time.Second))
		}
		result.Cancelled = true
		return result, err
	}

	sink, err := newOutputSink(options.MaxBytes, options.SpillDir)
	if err != nil {
		return BashExecResult{}, err
	}
	defer sink.Close()

	// Use non-login "sh -c" so the host shell never sources $HOME/.profile or
	// /etc/profile before executing the command (or sandbox wrapper).
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = cwd
	if options.Env != nil {
		cmd.Env = envMapToList(options.Env)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return BashExecResult{}, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return BashExecResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return BashExecResult{}, err
	}

	pid := cmd.Process.Pid
	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()

	watchDone := make(chan struct{})
	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		select {
		case <-execCtx.Done():
			_ = killProcessGroupPID(pid)
		case <-watchDone:
		}
	}()

	var onOutputMu sync.Mutex
	stream := func(r io.Reader) error {
		reader := bufio.NewReader(r)
		buf := make([]byte, 4096)
		for {
			n, readErr := reader.Read(buf)
			if n > 0 {
				chunk := string(buf[:n])
				if err := sink.Write(chunk); err != nil {
					return err
				}
				if options.OnOutput != nil {
					onOutputMu.Lock()
					cbErr := options.OnOutput(chunk)
					onOutputMu.Unlock()
					if cbErr != nil {
						return cbErr
					}
				}
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			if readErr != nil {
				return readErr
			}
		}
	}

	var readWG sync.WaitGroup
	errs := make(chan error, 2)
	readPipe := func(r io.Reader) {
		defer readWG.Done()
		if streamErr := stream(r); streamErr != nil {
			errs <- streamErr
			cancelExec()
		}
	}
	readWG.Add(2)
	go readPipe(stdout)
	go readPipe(stderr)

	// Per os/exec contract, wait until all reads from StdoutPipe/StderrPipe
	// have completed BEFORE calling cmd.Wait so read FDs are never closed
	// while buffered output is still being drained.
	readWG.Wait()
	waitErr := cmd.Wait()
	close(watchDone)
	watchWG.Wait()

	close(errs)
	var firstStreamErr error
	for streamErr := range errs {
		if streamErr != nil && firstStreamErr == nil {
			firstStreamErr = streamErr
		}
	}

	result := BashExecResult{
		Output:         sink.Output(),
		ExitCode:       0,
		Truncated:      sink.Truncated(),
		FullOutputPath: sink.FullOutputPath(),
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		result.ExitCode = -1
		result.TimedOut = true
		return result, fmt.Errorf("command timed out after %d seconds", int64(timeout/time.Second))
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		result.ExitCode = -1
		result.Cancelled = true
		return result, context.Canceled
	}
	if firstStreamErr != nil {
		result.ExitCode = -1
		return result, firstStreamErr
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		} else {
			result.ExitCode = -1
		}
		return result, waitErr
	}
	return result, nil
}

func envMapToList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for key, value := range env {
		if key == "" || strings.Contains(key, "=") {
			continue
		}
		out = append(out, key+"="+value)
	}
	return out
}

func killProcessGroup(process *os.Process) error {
	if process == nil {
		return nil
	}
	return killProcessGroupPID(process.Pid)
}

func killProcessGroupPID(pid int) error {
	if pid <= 0 {
		return nil
	}
	return syscall.Kill(-pid, syscall.SIGKILL)
}

type outputSink struct {
	maxBytes int
	spillDir string
	buf      strings.Builder
	file     *os.File
	bytes    int
	mu       sync.Mutex
}

func newOutputSink(maxBytes int, spillDir string) (*outputSink, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultBashOutputMaxBytes
	}
	if spillDir == "" {
		spillDir = os.TempDir()
	}
	if err := os.MkdirAll(spillDir, 0o700); err != nil {
		return nil, err
	}
	return &outputSink{maxBytes: maxBytes, spillDir: spillDir}, nil
}

func (s *outputSink) Write(chunk string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data := []byte(chunk)
	if s.file == nil && s.bytes+len(data) > s.maxBytes {
		file, err := os.CreateTemp(s.spillDir, "fritz-bash-*")
		if err != nil {
			return err
		}
		if _, err := file.WriteString(s.buf.String()); err != nil {
			name := file.Name()
			_ = file.Close()
			_ = os.Remove(name)
			return err
		}
		s.file = file
	}
	if s.file != nil {
		if _, err := s.file.Write(data); err != nil {
			return err
		}
	}
	if s.bytes < s.maxBytes {
		remaining := s.maxBytes - s.bytes
		prefix := truncateUTF8Bytes(data, remaining)
		s.buf.Write(prefix)
	}
	s.bytes += len(data)
	return nil
}

func truncateUTF8Bytes(data []byte, limit int) []byte {
	if limit <= 0 {
		return nil
	}
	if len(data) <= limit {
		return data
	}
	cut := limit
	for cut > 0 && limit-cut < utf8.UTFMax && !utf8.RuneStart(data[cut]) {
		cut--
	}
	if cut < limit && utf8.RuneStart(data[cut]) {
		r, size := utf8.DecodeRune(data[cut:])
		if r != utf8.RuneError && cut+size > limit {
			return data[:cut]
		}
	}
	return data[:limit]
}

func trimIncompleteTrailingUTF8(s string) string {
	b := []byte(s)
	n := len(b)
	for i := 1; i <= utf8.UTFMax && i <= n; i++ {
		start := n - i
		if utf8.RuneStart(b[start]) {
			if !utf8.FullRune(b[start:]) {
				return string(b[:start])
			}
			break
		}
	}
	return s
}

func (s *outputSink) Output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	output := s.buf.String()
	if s.file != nil {
		output = trimIncompleteTrailingUTF8(output)
		output = strings.TrimRight(output, "\n") + "\n\n[output truncated. full output saved to " + s.file.Name() + "]"
	}
	return output
}

func (s *outputSink) Truncated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.file != nil
}

func (s *outputSink) FullOutputPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return ""
	}
	return s.file.Name()
}

func (s *outputSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		return s.file.Close()
	}
	return nil
}

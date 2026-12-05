package app

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"

	"fritz/internal/agent"
	"fritz/internal/chat"
	"fritz/internal/command"
	"fritz/internal/config"
	"fritz/internal/httpapi"
	"fritz/internal/httpx"
	"fritz/internal/model"
	"fritz/internal/prompt"
	"fritz/internal/session"
	"fritz/internal/terminalui"
	"fritz/internal/tool"
	"golang.org/x/term"
)

func newRemoteHTTPClient() *http.Client {
	return httpx.NewStreamingClient(0)
}

func runAgent(
	ctx context.Context,
	out io.Writer,
	cwd string,
	cmd command.Run,
	cfg config.Runtime,
	newClient func(cfg config.Runtime) model.Client,
	registry *tool.Registry,
	profile prompt.Profile,
) error {
	if cmd.Config.ServerURL != "" {
		_, err := httpapi.RenderAGUIRun(ctx, newRemoteHTTPClient(), cmd.Config.ServerURL, httpapi.RunRequest{
			Prompt:         cmd.Prompt,
			Session:        sessionOptions(cmd.Session),
			GatewaySession: cmd.Config.GatewaySession,
		}, out)
		if err != nil {
			return wrapError("model", err)
		}
		return nil
	}
	if cmd.Config.GatewaySession != "" {
		client := httpapi.NewUnixSocketClient(observeSocketPath(cwd, cmd.Config.ObserveSocket))
		_, err := httpapi.RenderAGUIRun(ctx, client, "http://fritz", httpapi.RunRequest{
			Prompt:         cmd.Prompt,
			Session:        sessionOptions(cmd.Session),
			GatewaySession: cmd.Config.GatewaySession,
		}, out)
		if err != nil {
			return wrapError("model", err)
		}
		return nil
	}
	if err := validateProviderAccess(ctx, cwd, cfg); err != nil {
		return wrapError("config", err)
	}
	service := newService(cwd, cfg, newClient, registry, profile)
	runtime, err := service.NewRuntime(ctx, agent.RuntimeOptions{
		Session: session.StartOptions{
			Continue:    cmd.Session.Continue,
			SessionPath: cmd.Session.Session,
			ForkPath:    cmd.Session.Fork,
			NoSession:   cmd.Session.NoSession,
			NewSession:  cmd.Session.NewSession,
		},
	})
	if err != nil {
		return wrapError("session", err)
	}
	handle, err := runtime.Submit(ctx, agent.RunRequest{
		Prompt:      cmd.Prompt,
		ExpandFiles: true,
	})
	if err != nil {
		return wrapError("prompt", err)
	}
	if _, err := renderLocalRun(out, func() { runtime.CancelRun(handle.ID) }, handle); err != nil {
		return wrapError("model", err)
	}
	return nil
}

func runChat(
	ctx context.Context,
	in io.Reader,
	out io.Writer,
	cwd string,
	cmd command.Chat,
	cfg config.Runtime,
	newClient func(cfg config.Runtime) model.Client,
	registry *tool.Registry,
	profile prompt.Profile,
) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	if cmd.Config.ServerURL != "" {
		return runRemoteChat(ctx, scanner, out, cmd)
	}
	if cmd.Config.GatewaySession != "" {
		if isInteractiveTTY(in, out) {
			runtime := newRemoteTerminalRuntime(
				httpapi.NewUnixSocketClient(observeSocketPath(cwd, cmd.Config.ObserveSocket)),
				"http://fritz",
				cmd.Config.GatewaySession,
				cfg.ModelID,
			)
			initialState, err := runtime.InitialState(ctx)
			if err != nil {
				return wrapError("session", err)
			}
			if err := terminalui.RunWithState(ctx, in, out, runtime, initialState); err != nil {
				return wrapError("input", err)
			}
			return nil
		}
		return runRemoteChatWithClient(ctx, scanner, out, cmd, httpapi.NewUnixSocketClient(observeSocketPath(cwd, cmd.Config.ObserveSocket)), "http://fritz")
	}
	if err := validateProviderAccess(ctx, cwd, cfg); err != nil {
		return wrapError("config", err)
	}
	service := newService(cwd, cfg, newClient, registry, profile)
	runtime, err := service.NewRuntime(ctx, agent.RuntimeOptions{
		Session: session.StartOptions{
			Continue:    cmd.Session.Continue,
			SessionPath: cmd.Session.Session,
			ForkPath:    cmd.Session.Fork,
			NoSession:   cmd.Session.NoSession,
			NewSession:  cmd.Session.NewSession,
		},
	})
	if err != nil {
		return wrapError("session", err)
	}
	if isInteractiveTTY(in, out) {
		if err := terminalui.Run(ctx, in, out, runtime); err != nil {
			return wrapError("input", err)
		}
		return nil
	}

	if cfg.Chat.ShowHelpOnStart {
		fmt.Fprintln(out, "chat commands:")
		fmt.Fprintln(out, "  :help")
		fmt.Fprintln(out, "  :reset")
		fmt.Fprintln(out, "  :quit")
	}

	for scanner.Scan() {
		switch input := chat.ParseInput(scanner.Text()); input.Kind {
		case chat.InputEmpty:
			continue
		case chat.InputHelp:
			fmt.Fprintln(out, "chat commands:")
			fmt.Fprintln(out, "  :help")
			fmt.Fprintln(out, "  :reset")
			fmt.Fprintln(out, "  :quit")
		case chat.InputReset:
			runtime.Reset()
			fmt.Fprintln(out, "history cleared")
		case chat.InputQuit:
			return nil
		case chat.InputPrompt:
			handle, err := runtime.Submit(ctx, agent.RunRequest{
				Prompt:      input.Text,
				ExpandFiles: true,
			})
			if err != nil {
				return wrapError("prompt", err)
			}
			if _, err := renderLocalRun(out, func() { runtime.CancelRun(handle.ID) }, handle); err != nil {
				return wrapError("model", err)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return wrapError("input", fmt.Errorf("read local chat input: %w", err))
	}

	return nil
}

func isInteractiveTTY(in io.Reader, out io.Writer) bool {
	inFile, ok := in.(*os.File)
	if !ok {
		return false
	}
	outFile, ok := out.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(inFile.Fd())) && term.IsTerminal(int(outFile.Fd()))
}

func renderLocalRun(out io.Writer, cancel func(), handle agent.RunHandle) (agent.RunResult, error) {
	doneRead := false
	defer func() {
		if !doneRead {
			if cancel != nil {
				cancel()
			}
			if handle.Events != nil {
				for range handle.Events {
				}
			}
			if handle.Done != nil {
				_, _ = <-handle.Done
			}
		}
	}()

	var streamed bool
	for event := range handle.Events {
		switch event.Kind {
		case agent.EventTextDelta:
			streamed = true
			if _, err := io.WriteString(out, event.TextDelta); err != nil {
				return agent.RunResult{}, err
			}
		case agent.EventMessageCompleted:
			text := ""
			if event.Message != nil {
				text = event.Message.Text()
			}
			if streamed {
				if _, err := io.WriteString(out, "\n"); err != nil {
					return agent.RunResult{}, err
				}
				streamed = false
			} else if text != "" {
				if _, err := fmt.Fprintln(out, text); err != nil {
					return agent.RunResult{}, err
				}
			}
		}
	}
	var result agent.RunResult
	if handle.Done != nil {
		result = <-handle.Done
	}
	doneRead = true
	return result, result.Err
}

func runRemoteChat(
	ctx context.Context,
	scanner *bufio.Scanner,
	out io.Writer,
	cmd command.Chat,
) error {
	return runRemoteChatWithClient(ctx, scanner, out, cmd, newRemoteHTTPClient(), cmd.Config.ServerURL)
}

func runRemoteChatWithClient(
	ctx context.Context,
	scanner *bufio.Scanner,
	out io.Writer,
	cmd command.Chat,
	client *http.Client,
	baseURL string,
) error {
	if client == nil {
		client = newRemoteHTTPClient()
	}
	sessionReq := sessionOptions(cmd.Session)
	if baseURL == "" {
		return nil
	}
	if sessionReq.SessionPath == "" && cmd.Session.Session != "" {
		sessionReq.SessionPath = cmd.Session.Session
	}
	if cmd.Config.ChatHelp == nil || *cmd.Config.ChatHelp {
		fmt.Fprintln(out, "chat commands:")
		fmt.Fprintln(out, "  :help")
		fmt.Fprintln(out, "  :reset")
		fmt.Fprintln(out, "  :quit")
	}
	for scanner.Scan() {
		switch input := chat.ParseInput(scanner.Text()); input.Kind {
		case chat.InputEmpty:
			continue
		case chat.InputHelp:
			fmt.Fprintln(out, "chat commands:")
			fmt.Fprintln(out, "  :help")
			fmt.Fprintln(out, "  :reset")
			fmt.Fprintln(out, "  :quit")
		case chat.InputReset:
			sessionReq = sessionOptions(command.SessionOptions{NewSession: true})
			fmt.Fprintln(out, "history cleared")
		case chat.InputQuit:
			return nil
		case chat.InputPrompt:
			summary, err := httpapi.RenderAGUIRun(ctx, client, baseURL, httpapi.RunRequest{
				Prompt:         input.Text,
				Session:        sessionReq,
				GatewaySession: cmd.Config.GatewaySession,
			}, out)
			if err != nil {
				return wrapError("model", err)
			}
			if summary.SessionPath != "" {
				sessionReq = httpapi.SessionStartOptions{SessionPath: summary.SessionPath}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return wrapError("input", fmt.Errorf("read remote chat input: %w", err))
	}
	return nil
}

func sessionOptions(options command.SessionOptions) httpapi.SessionStartOptions {
	return httpapi.SessionStartOptions{
		Continue:    options.Continue,
		SessionPath: options.Session,
		ForkPath:    options.Fork,
		NoSession:   options.NoSession,
		NewSession:  options.NewSession,
	}
}

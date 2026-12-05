package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"fritz/internal/authstore"
	"fritz/internal/command"
	"fritz/internal/config"
	"fritz/internal/openaicodex"
	"fritz/internal/provider"
)

var newAuthStore = func() authstore.Store {
	return authstore.NewGlobalFileStore()
}

var createOpenAICodexAuthorizationFlow = openaicodex.CreateAuthorizationFlow
var openBrowserURL = tryOpenBrowser
var startOpenAICodexCallbackServer = openaicodex.StartCallbackServer
var exchangeOpenAICodexAuthorizationCode = openaicodex.ExchangeAuthorizationCode

func runAuthLogin(ctx context.Context, in io.Reader, out io.Writer, cwd string, cfg config.Runtime, cmd command.AuthLogin) error {
	kind, err := provider.Parse(cmd.Provider)
	if err != nil {
		return wrapError("auth", err)
	}
	switch kind {
	case provider.OpenAICodex:
		return wrapError("auth", runOpenAICodexLogin(ctx, in, out, cwd, cfg))
	default:
		return wrapError("auth", fmt.Errorf("auth login unsupported for provider %q", kind))
	}
}

func runAuthLogout(out io.Writer, cwd string, cfg config.Runtime, cmd command.AuthLogout) error {
	_ = cwd
	_ = cfg
	kind, err := provider.Parse(cmd.Provider)
	if err != nil {
		return wrapError("auth", err)
	}
	deleted, err := newAuthStore().Delete(kind)
	if err != nil {
		return wrapError("auth", err)
	}
	if deleted {
		fmt.Fprintf(out, "auth removed: %s\n", kind)
		return nil
	}
	fmt.Fprintf(out, "auth missing: %s\n", kind)
	return nil
}

func runAuthStatus(out io.Writer, cwd string, cfg config.Runtime, cmd command.AuthStatus) error {
	_ = cwd
	store := newAuthStore()
	if strings.TrimSpace(cmd.Provider) != "" {
		return wrapError("auth", printAuthStatus(out, store, cfg, cmd.Provider))
	}
	entries, err := store.List()
	if err != nil {
		return wrapError("auth", err)
	}
	if len(entries) == 0 {
		fmt.Fprintln(out, "auth: none")
	} else {
		for _, entry := range entries {
			fmt.Fprintf(out, "auth: %s %s\n", entry.Provider, entry.Kind)
		}
	}
	if cfg.HasGeminiAPIKey() {
		fmt.Fprintln(out, "auth: gemini env_api_key")
	}
	return nil
}

func printAuthStatus(out io.Writer, store authstore.Store, cfg config.Runtime, providerName string) error {
	kind, err := provider.Parse(providerName)
	if err != nil {
		return err
	}
	if kind == provider.Gemini && cfg.HasGeminiAPIKey() {
		fmt.Fprintln(out, "provider: gemini")
		fmt.Fprintln(out, "status: env_api_key")
		return nil
	}
	entry, ok, err := store.Get(kind)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "provider: %s\n", kind)
	if !ok {
		fmt.Fprintln(out, "status: missing")
		return nil
	}
	fmt.Fprintf(out, "status: %s\n", authstore.FormatStatus(entry))
	return nil
}

func runOpenAICodexLogin(ctx context.Context, in io.Reader, out io.Writer, cwd string, cfg config.Runtime) error {
	_ = cwd
	if err := ctx.Err(); err != nil {
		return err
	}
	oauthCfg := openaicodex.OAuthConfigFromRuntime(cfg)
	flow, err := createOpenAICodexAuthorizationFlow(oauthCfg)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "open browser or open this url:")
	fmt.Fprintln(out, flow.URL)
	_ = openBrowserURL(ctx, flow.URL)

	var code string
	server, err := startOpenAICodexCallbackServer(oauthCfg, flow.State)
	if err == nil {
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		defer func() {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer closeCancel()
			_ = server.Close(closeCtx)
		}()
		code, err = server.Wait(waitCtx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
		}
	}

	if code == "" {
		if err := ctx.Err(); err != nil {
			return err
		}
		fmt.Fprintln(out, "paste redirect url or auth code:")
		line, err := readLineContext(ctx, in)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		code, err = openaicodex.ValidateAuthorizationInput(openaicodex.ParseAuthorizationInput(line), flow.State)
		if err != nil {
			return err
		}
	}

	creds, err := exchangeOpenAICodexAuthorizationCode(ctx, oauthCfg, code, flow.Verifier)
	if err != nil {
		return err
	}
	if err := newAuthStore().PutOAuth(provider.OpenAICodex, creds); err != nil {
		return err
	}
	fmt.Fprintln(out, "auth stored: openai-codex")
	return nil
}

func readLineContext(ctx context.Context, in io.Reader) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(in).ReadString('\n')
		ch <- result{line: line, err: err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		return res.line, res.err
	}
}

func tryOpenBrowser(ctx context.Context, target string) error {
	candidates := [][]string{
		{"xdg-open", target},
		{"open", target},
	}
	for _, cmd := range candidates {
		path, err := exec.LookPath(cmd[0])
		if err != nil {
			continue
		}
		return exec.CommandContext(ctx, path, cmd[1:]...).Start()
	}
	return errors.New("no browser opener found")
}

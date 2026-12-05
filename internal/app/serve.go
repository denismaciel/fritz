package app

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fritz/internal/command"
	"fritz/internal/config"
	"fritz/internal/engine"
	"fritz/internal/httpapi"
	"fritz/internal/model"
	"fritz/internal/observe"
	"fritz/internal/prompt"
	"fritz/internal/tool"
)

const (
	defaultServeListenAddr    = "127.0.0.1:8080"
	defaultHTTPHeaderTimeout  = 10 * time.Second
	defaultHTTPIdleTimeout    = 60 * time.Second
	defaultShutdownDrainLimit = 5 * time.Second
	httpAuthTokenEnv          = "FRITZ_HTTP_AUTH_TOKEN"
)

func runServe(
	ctx context.Context,
	out io.Writer,
	cwd string,
	cmd command.Serve,
	cfg config.Runtime,
	newClient func(cfg config.Runtime) model.Client,
	registry *tool.Registry,
	profile prompt.Profile,
) error {
	if err := validateProviderAccess(ctx, cwd, cfg); err != nil {
		return wrapError("config", err)
	}
	listen := strings.TrimSpace(cmd.Config.ListenAddr)
	if listen == "" {
		listen = defaultServeListenAddr
	}
	authToken := strings.TrimSpace(os.Getenv(httpAuthTokenEnv))
	if !isLoopbackListenAddr(listen) && authToken == "" {
		return wrapError("config", fmt.Errorf("refusing to bind non-loopback address %q without %s", listen, httpAuthTokenEnv))
	}

	service := newService(cwd, cfg, newClient, registry, profile)
	hub := observe.NewHub(1024, 50)
	observedService := observe.WrapService(engine.WrapService(service), hub)
	handler := httpapi.NewHandlerWithHub(observedService, hub)
	if authToken != "" {
		handler = requireBearerAuth(authToken, handler)
	}

	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return wrapError("serve", err)
	}
	server := &http.Server{
		Addr:              listen,
		Handler:           handler,
		ReadHeaderTimeout: defaultHTTPHeaderTimeout,
		IdleTimeout:       defaultHTTPIdleTimeout,
	}
	fmt.Fprintf(out, "listening on %s\n", listener.Addr().String())
	return wrapError("serve", serveHTTPWithShutdown(ctx, server, listener))
}

func runAttach(ctx context.Context, out io.Writer, cwd string, cmd command.Attach) error {
	socketPath := observeSocketPath(cwd, cmd.Config.ObserveSocket)
	if socketPath == "" {
		return wrapError("observe", errors.New("missing observe socket"))
	}
	client := httpapi.NewUnixSocketClient(socketPath)
	baseURL := "http://fritz"
	runID := strings.TrimSpace(cmd.RunID)
	if runID == "" {
		runs, err := httpapi.ListRuns(ctx, client, baseURL)
		if err != nil {
			return wrapError("observe", err)
		}
		active := make([]observe.RunInfo, 0, len(runs))
		for _, run := range runs {
			if run.Status == observe.StatusRunning {
				active = append(active, run)
			}
		}
		if len(active) == 1 {
			runID = active[0].ID
		} else {
			for _, run := range runs {
				fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", run.ID, run.Status, run.Session.Path, run.Prompt)
			}
			if len(active) == 0 {
				return nil
			}
			return wrapError("observe", fmt.Errorf("multiple active runs; pass a run id"))
		}
	}
	if err := httpapi.AttachRun(ctx, client, baseURL, runID, out); err != nil {
		return wrapError("observe", err)
	}
	return nil
}

func serveObserveSocket(ctx context.Context, socketPath string, service engine.Service, hub *observe.Hub, resolver httpapi.SessionResolver) error {
	parentDir := filepath.Dir(socketPath)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(parentDir); err == nil && info.Mode()&os.ModeSticky == 0 {
		if err := os.Chmod(parentDir, 0o700); err != nil {
			return err
		}
	}
	if info, err := os.Lstat(socketPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("observe socket path %q exists and is not a unix socket", socketPath)
		}
		if err := os.Remove(socketPath); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(socketPath)
		return err
	}

	server := &http.Server{
		Handler:           httpapi.NewHandlerWithOptions(service, hub, resolver),
		ReadHeaderTimeout: defaultHTTPHeaderTimeout,
		IdleTimeout:       defaultHTTPIdleTimeout,
	}
	return serveHTTPWithShutdown(ctx, server, listener)
}

func serveHTTPWithShutdown(ctx context.Context, server *http.Server, listener net.Listener) error {
	serveDone := make(chan struct{})
	shutdownDone := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownDrainLimit)
			defer cancel()
			shutdownDone <- server.Shutdown(shutdownCtx)
		case <-serveDone:
			shutdownDone <- nil
		}
	}()

	err := server.Serve(listener)
	close(serveDone)
	shutdownErr := <-shutdownDone
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return shutdownErr
}

func observeSocketPath(cwd string, override string) string {
	if path := strings.TrimSpace(override); path != "" {
		return path
	}
	if path := strings.TrimSpace(os.Getenv("FRITZ_OBSERVE_SOCKET")); path != "" {
		return path
	}
	return filepath.Join(config.DefaultWorkspaceGatewayRoot(cwd), "observe.sock")
}

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func requireBearerAuth(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := strings.TrimSpace(r.Header.Get("Authorization"))
		scheme, supplied, ok := strings.Cut(header, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || !constantTimeTokenEqual(strings.TrimSpace(supplied), token) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func constantTimeTokenEqual(a string, b string) bool {
	sumA := sha256.Sum256([]byte(a))
	sumB := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(sumA[:], sumB[:]) == 1
}

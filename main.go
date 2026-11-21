package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"chameth.com/dlogd/internal/logs"
	"chameth.com/dlogd/internal/web"
	"chameth.com/x/oidc"
	"github.com/csmith/containuum/v3"
	"github.com/csmith/envflag/v2"
	"github.com/csmith/slogflags"
	"github.com/moby/moby/client"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	address        = flag.String("address", ":8080", "Address to serve the web UI and API on")
	metricsAddress = flag.String("metrics-address", ":9090", "Address to serve Prometheus metrics on")
	patternsPath   = flag.String("patterns", "", "Path to a file or directory of log patterns to count as metrics")

	publicURL = flag.String(
		"url",
		"",
		"Public URL of dlogd: the base of the login callback, and the audience of API tokens",
	)
	oidcIssuer = flag.String(
		"oidc-issuer",
		"https://id.929w.net",
		"OpenID Connect issuer that web logins and API tokens come from",
	)
	oidcClientID     = flag.String("oidc-client-id", "", "OpenID Connect client ID for web logins")
	oidcClientSecret = flag.String("oidc-client-secret", "", "OpenID Connect client secret for web logins")
	oidcSessionKey   = flag.String(
		"oidc-session-key",
		"",
		"Key that signs login session cookies, at least 32 characters; changing it logs everyone out",
	)
	noLogin = flag.Bool("no-login", false, "Serve the web UI and API without requiring a login or token")
)

func main() {
	envflag.Parse()
	_ = slogflags.Logger(slogflags.WithSetDefault(true))

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	var patterns []logs.Pattern
	if *patternsPath != "" {
		var err error
		if patterns, err = logs.LoadPatterns(*patternsPath); err != nil {
			slog.Error("Failed to load patterns", "error", err)
			os.Exit(1)
		}
		slog.Info("Loaded patterns", "count", len(patterns))
	}

	docker, err := client.New(client.FromEnv)
	if err != nil {
		slog.Error("Failed to create docker client", "error", err)
		os.Exit(1)
	}
	defer func() { _ = docker.Close() }()

	server := web.NewServer(docker)
	handler := server.Handler()
	if *noLogin {
		slog.Warn("Serving the web UI and API without a login")
	} else {
		login, err := oidc.NewBrowserLogin(
			oidc.BrowserLoginConfig{
				Issuer:         *oidcIssuer,
				ClientID:       *oidcClientID,
				ClientSecret:   *oidcClientSecret,
				SessionKey:     *oidcSessionKey,
				BaseURL:        *publicURL,
				ExemptPrefixes: []string{"/static"},
				BearerPrefix:   "/api",
			},
		)
		if err != nil {
			slog.Error("Failed to set up login", "error", err)
			os.Exit(1)
		}
		handler = login.Wrap(handler)
	}
	counter := logs.NewCounter(docker, patterns, prometheus.DefaultRegisterer)

	go func() {
		err := containuum.Run(
			ctx,
			func(containers []containuum.Container) {
				server.UpdateContainers(containers)
				counter.UpdateContainers(ctx, containers)
			},
			containuum.WithDockerClient(docker),
			containuum.WithAutoReconnect(time.Second, time.Minute, 0),
		)
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("Container monitoring failed", "error", err)
			os.Exit(1)
		}
	}()

	go serve(ctx, "metrics", *metricsAddress, promhttp.Handler())
	serve(ctx, "web", *address, handler)
}

// serve runs an HTTP server until ctx is done, exiting the process if it fails.
func serve(ctx context.Context, name, address string, handler http.Handler) {
	server := &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	slog.Info("Listening", "server", name, "address", address)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("Server failed", "server", name, "error", err)
		os.Exit(1)
	}
}

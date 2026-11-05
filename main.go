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
	"github.com/csmith/containuum/v3"
	"github.com/csmith/envflag/v2"
	"github.com/csmith/slogflags"
	"github.com/docker/docker/client"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	address      = flag.String("address", ":8080", "Address to listen on")
	patternsPath = flag.String("patterns", "", "Path to a file or directory of log patterns to count as metrics")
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

	docker, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		slog.Error("Failed to create docker client", "error", err)
		os.Exit(1)
	}
	defer func() { _ = docker.Close() }()

	server := web.NewServer(docker)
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

	httpServer := &http.Server{
		Addr:              *address,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	slog.Info("Listening", "address", *address)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("Server failed", "error", err)
		os.Exit(1)
	}
}

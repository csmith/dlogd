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

	"chameth.com/dlogd/internal/web"
	"github.com/csmith/containuum/v2"
	"github.com/csmith/envflag/v2"
	"github.com/csmith/slogflags"
	"github.com/docker/docker/client"
)

var (
	address = flag.String("address", ":8080", "Address to listen on")
)

func main() {
	envflag.Parse()
	_ = slogflags.Logger(slogflags.WithSetDefault(true))

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	docker, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		slog.Error("Failed to create docker client", "error", err)
		os.Exit(1)
	}
	defer func() { _ = docker.Close() }()

	server := web.NewServer(docker)

	go func() {
		err := containuum.Run(
			ctx,
			server.UpdateContainers,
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

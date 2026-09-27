package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Shareed2k/helm-patch-proxy/internal/chartproxy"
)

const usage = `usage:
  helm-patch-proxy serve [-config config.yaml]
  helm-patch-proxy push  [-config config.yaml] -to oci://registry/path [-plain-http]`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 || (args[0] != "serve" && args[0] != "push") {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	configPath := fs.String("config", "config.yaml", "config file")
	to := fs.String("to", "", "push: target registry, oci://host/path")
	plainHTTP := fs.Bool("plain-http", false, "push: use plain HTTP for the target registry")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if args[0] == "push" && *to == "" {
		fmt.Fprintln(os.Stderr, "push: -to is required")
		return 2
	}
	if err := execute(args[0], *configPath, *to, *plainHTTP); err != nil {
		slog.Error(args[0]+" failed", "err", err)
		return 1
	}
	return 0
}

func execute(cmd, configPath, to string, plainHTTP bool) error {
	cfg, err := chartproxy.LoadConfig(configPath)
	if err != nil {
		return err
	}
	arts, err := chartproxy.Build(cfg)
	if err != nil {
		return err
	}
	if cmd == "push" {
		return chartproxy.Push(arts, to, plainHTTP)
	}
	return serve(cfg, arts)
}

func serve(cfg chartproxy.Config, arts []chartproxy.Artifact) error {
	h, err := chartproxy.NewHandler(arts)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: cfg.Listen, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() {
		slog.Info("serving", "addr", cfg.Listen, "charts", len(arts))
		if cfg.TLS.CertFile != "" {
			errc <- srv.ListenAndServeTLS(cfg.TLS.CertFile, cfg.TLS.KeyFile)
			return
		}
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

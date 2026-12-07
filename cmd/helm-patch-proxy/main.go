package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/Shareed2k/helm-patch-proxy/internal/chartproxy"
	_ "gocloud.dev/blob/fileblob"
	_ "gocloud.dev/blob/gcsblob"
	_ "gocloud.dev/blob/s3blob"
)

const usage = `usage:
  helm-patch-proxy serve [-config config.yaml]
  helm-patch-proxy push  [-config config.yaml] -to oci://registry/path [-plain-http]
  helm-patch-proxy check [-config config.yaml]
  helm-patch-proxy edit  -repo oci://host/path -chart name -version x.y.z -patch file.diff [-editor "code --wait"]
  helm-patch-proxy version`

// version is set at build time with -ldflags "-X main.version=...".
var version string

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	// Also keeps Ctrl+C in a terminal editor from killing edit mid-session.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	var cmd func() error
	switch args[0] {
	case "serve", "push", "check":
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
		cmd = func() error { return execute(ctx, args[0], *configPath, *to, *plainHTTP) }
	case "edit":
		var spec chartproxy.ChartSpec
		fs.StringVar(&spec.Repository, "repo", "", "upstream repository, oci://... or https://...")
		fs.StringVar(&spec.Chart, "chart", "", "chart name")
		fs.StringVar(&spec.Version, "version", "", "chart version")
		patch := fs.String("patch", "", "diff file to continue from (if it exists) and to write")
		editor := fs.String("editor", cmp.Or(os.Getenv("VISUAL"), os.Getenv("EDITOR"), "vi"),
			"editor command; the chart directory is appended")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		if spec.Repository == "" || spec.Chart == "" || spec.Version == "" || *patch == "" {
			fmt.Fprintln(os.Stderr, "edit: -repo, -chart, -version and -patch are required")
			return 2
		}
		cmd = func() error {
			return chartproxy.Edit(chartproxy.EditOptions{
				Chart:     spec,
				PatchFile: *patch,
				Editor:    chartproxy.CommandEditor(*editor),
				Out:       os.Stdout,
			})
		}
	case "version":
		cmd = func() error {
			fmt.Println(cmp.Or(version, moduleVersion()))
			return nil
		}
	default:
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	if err := cmd(); err != nil {
		slog.Error(args[0]+" failed", "err", err)
		return 1
	}
	return 0
}

// moduleVersion covers binaries built without ldflags, e.g. by go install
// module@vX.Y.Z.
func moduleVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.Main.Version
	}
	return "unknown"
}

func execute(ctx context.Context, cmd, configPath, to string, plainHTTP bool) error {
	cfg, err := chartproxy.LoadConfig(configPath)
	if err != nil {
		return err
	}
	arts, err := chartproxy.Build(ctx, cfg)
	if err != nil {
		return err
	}
	switch cmd {
	case "push":
		return chartproxy.Push(arts, to, plainHTTP)
	case "check":
		slog.Info("all charts built", "charts", len(arts))
		return nil
	}
	return serve(ctx, cfg, arts)
}

func serve(ctx context.Context, cfg chartproxy.Config, arts []chartproxy.Artifact) error {
	h, err := chartproxy.NewHandler(arts)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: cfg.Listen, Handler: h, ReadHeaderTimeout: 10 * time.Second}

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

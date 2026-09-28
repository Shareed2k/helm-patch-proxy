package chartproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"gocloud.dev/blob"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
)

// Artifact is one published chart version.
type Artifact struct {
	meta    *chart.Metadata
	chart   []byte    // .tgz
	digest  string    // sha256 hex of chart, as `helm repo index` writes it
	created time.Time // Chart.yaml mtime; pins the OCI "created" annotation
}

// Build fetches and patches every configured chart. It keeps going after a failure
// so one run reports every broken chart.
func Build(ctx context.Context, cfg Config) ([]Artifact, error) {
	var cache *blob.Bucket
	if cfg.Cache != "" {
		u, err := cacheURL(cfg.Cache)
		if err != nil {
			return nil, err
		}
		b, err := blob.OpenBucket(ctx, u)
		if err != nil {
			return nil, fmt.Errorf("open cache %s: %w", cfg.Cache, err)
		}
		defer func() {
			if err := b.Close(); err != nil {
				slog.Warn("close cache", "err", err)
			}
		}()
		cache = b
	}
	arts := make([]Artifact, 0, len(cfg.Charts))
	seen := map[string]bool{}
	var errs []error
	// ponytail: sequential fetch, errgroup if startup time with many charts matters
	for _, spec := range cfg.Charts {
		a, err := buildOne(ctx, cache, spec)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", spec.ref(), err))
			continue
		}
		key := a.meta.Name + "@" + a.meta.Version
		if seen[key] {
			errs = append(errs, fmt.Errorf("%s: duplicate chart %s", spec.ref(), key))
			continue
		}
		seen[key] = true
		slog.Info("chart ready", "chart", a.meta.Name, "version", a.meta.Version, "sha256", a.digest)
		arts = append(arts, a)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return arts, nil
}

func buildOne(ctx context.Context, cache *blob.Bucket, spec ChartSpec) (Artifact, error) {
	raw, err := fetchCached(ctx, cache, spec)
	if err != nil {
		return Artifact{}, err
	}
	tgz, err := transform(raw, spec.Patches, spec.Values)
	if err != nil {
		return Artifact{}, err
	}
	// Loading validates the result exactly like a helm client would.
	ch, err := loader.LoadArchive(bytes.NewReader(tgz))
	if err != nil {
		return Artifact{}, fmt.Errorf("load patched chart: %w", err)
	}
	return Artifact{meta: ch.Metadata, chart: tgz, digest: sha256Hex(tgz), created: ch.ModTime}, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

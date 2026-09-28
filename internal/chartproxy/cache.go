package chartproxy

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
)

// cacheURL makes fileblob keep temp files next to the target unless the URL says
// otherwise: in a container /tmp is usually tmpfs and the cache a volume, and the
// final rename of a temp file cannot cross mounts.
func cacheURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse cache URL: %w", err)
	}
	q := u.Query()
	if u.Scheme != "file" || q.Has("no_tmp_dir") {
		return raw, nil
	}
	q.Set("no_tmp_dir", "true")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// cacheKey names the pristine upstream archive of spec, for example
// ghcr.io/maikumori/helm-charts/gotenberg/1.24.0.tgz.
func cacheKey(spec ChartSpec) string {
	_, repo, _ := strings.Cut(spec.Repository, "://")
	return fmt.Sprintf("%s/%s/%s.tgz", strings.TrimSuffix(repo, "/"), spec.Chart, spec.Version)
}

// fetchCached returns the pristine upstream archive, cache first: a chart version is
// immutable, so a cached copy is used without asking upstream. Cache trouble costs a
// warning, never a failed build while upstream is reachable.
func fetchCached(ctx context.Context, cache *blob.Bucket, spec ChartSpec) ([]byte, error) {
	if cache == nil {
		return fetch(spec)
	}
	key := cacheKey(spec)
	b, err := cache.ReadAll(ctx, key)
	switch {
	case err == nil:
		// gzip's CRC and the tar structure catch a corrupt entry.
		_, lerr := archive.LoadArchiveFiles(bytes.NewReader(b))
		if lerr == nil {
			return b, nil
		}
		slog.Warn("cached chart is corrupt, refetching", "key", key, "err", lerr)
	case gcerrors.Code(err) != gcerrors.NotFound:
		slog.Warn("cache read failed, using upstream", "key", key, "err", err)
	}
	b, err = fetch(spec)
	if err != nil {
		return nil, err
	}
	if err := cache.WriteAll(ctx, key, b, &blob.WriterOptions{ContentType: "application/gzip"}); err != nil {
		slog.Warn("cache write failed", "key", key, "err", err)
	}
	return b, nil
}

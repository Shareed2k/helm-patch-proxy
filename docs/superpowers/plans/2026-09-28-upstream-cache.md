# Upstream cache Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Опциональный кэш оригинальных upstream-чартов (`cache:` URL, file/gs/s3), чтобы `serve` и `push` собирались без upstream.

**Architecture:** `buildOne` вызывает `fetchCached` вместо `fetch`. `fetchCached` сначала ищет запись в bucket `gocloud.dev/blob`. Промах, битая запись или ошибка чтения ведут в upstream, после чего результат записывается в кэш. Патчи применяются как раньше.

**Tech Stack:** `gocloud.dev` v0.46.0 (`blob`, `gcerrors`, драйверы `fileblob`/`gcsblob`/`s3blob`).

**Spec:** `docs/superpowers/specs/2026-09-28-upstream-cache-design.md`

## Global Constraints

- Новая прямая зависимость только `gocloud.dev@v0.46.0`.
- Blank imports драйверов только в `main` и в тестах.
- Сбой кэша не роняет сборку, если upstream жив. `OpenBucket` с ошибкой роняет.
- `Build` получает `ctx` первым аргументом.
- Коммиты заканчиваются строкой `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.

---

### Task 1: Cache in Build

**Files:** Create `internal/chartproxy/cache.go`, `internal/chartproxy/cache_test.go`. Modify `config.go` (поле `Cache`), `build.go` (`Build(ctx, cfg)`, `buildOne(ctx, cache, spec)`), `e2e_test.go` (`newUpstreams` возвращает `stop`, вызовы `Build(t.Context(), cfg)`), `edit_test.go` (новая сигнатура `newUpstreams`), `cmd/helm-patch-proxy/main.go` (ctx, blank imports).

**Interfaces:**
- Produces: `Config.Cache string`, `Build(ctx context.Context, cfg Config) ([]Artifact, error)`, `cacheKey(ChartSpec) string`, `fetchCached(ctx, *blob.Bucket, ChartSpec) ([]byte, error)`, `newUpstreams(t) (Config, *registry.Client, func())`.

- [ ] **Step 1: Failing test** `internal/chartproxy/cache_test.go`

```go
package chartproxy

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"gocloud.dev/blob"
	_ "gocloud.dev/blob/fileblob"
	"go.yaml.in/yaml/v3"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
)

func TestBuildCache(t *testing.T) {
	cfg, _, stop := newUpstreams(t)
	cfg.Cache = "file://" + filepath.ToSlash(t.TempDir())

	online, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	stop() // upstream outage from here on
	offline, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatalf("build from cache: %v", err)
	}
	for i := range online {
		if !bytes.Equal(offline[i].chart, online[i].chart) {
			t.Errorf("%s: cached build differs from online build", online[i].meta.Version)
		}
	}

	// A config change (the usual reason for a restart) must not need upstream.
	var values yaml.Node
	if err := yaml.Unmarshal([]byte("replicas: 5\n"), &values); err != nil {
		t.Fatal(err)
	}
	cfg.Charts[1].Values = *values.Content[0]
	changed, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatalf("build with new values from cache: %v", err)
	}
	if v, _ := fileContent(t, changed[1].chart, "values.yaml"); !strings.Contains(v, "replicas: 5") {
		t.Errorf("new values not applied:\n%s", v)
	}
	assertPatched(t, changed[1].chart)
}

func TestBuildCacheReplacesCorruptEntry(t *testing.T) {
	cfg, _, _ := newUpstreams(t)
	cfg.Cache = "file://" + filepath.ToSlash(t.TempDir())
	bucket, err := blob.OpenBucket(t.Context(), cfg.Cache)
	if err != nil {
		t.Fatal(err)
	}
	defer bucket.Close()
	key := cacheKey(cfg.Charts[0])
	if err := bucket.WriteAll(t.Context(), key, []byte("not a chart"), nil); err != nil {
		t.Fatal(err)
	}

	if _, err := Build(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	b, err := bucket.ReadAll(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archive.LoadArchiveFiles(bytes.NewReader(b)); err != nil {
		t.Errorf("corrupt cache entry was not replaced: %v", err)
	}
}
```

- [ ] **Step 2: Test harness.** В `e2e_test.go` у `newUpstreams` сигнатура `(Config, *registry.Client, func())`, в конце `return cfg, rc, func() { httpUp.Close(); ociUp.Close() }` (`httptest.Server.Close` идемпотентен, `t.Cleanup` его не ломает). Существующие вызовы: `cfg, rc, _ :=` / `cfg, _, _ :=`, `Build(cfg)` → `Build(t.Context(), cfg)`.

- [ ] **Step 3: Run, expect FAIL**: `undefined: cacheKey`, поле `Cache` неизвестно, у `Build` неверное число аргументов.

- [ ] **Step 4: Implement** `internal/chartproxy/cache.go`

```go
package chartproxy

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"

	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
)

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
```

`config.go`: в `Config` добавить `Cache string \`yaml:"cache"\`` с комментарием `// gocloud.dev/blob URL (file://, gs://, s3://); empty disables the cache`.

`build.go`:

```go
// Build fetches and patches every configured chart. It keeps going after a failure
// so one run reports every broken chart.
func Build(ctx context.Context, cfg Config) ([]Artifact, error) {
	var cache *blob.Bucket
	if cfg.Cache != "" {
		b, err := blob.OpenBucket(ctx, cfg.Cache)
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
	// ... loop as before, calling buildOne(ctx, cache, spec)
}

func buildOne(ctx context.Context, cache *blob.Bucket, spec ChartSpec) (Artifact, error) {
	raw, err := fetchCached(ctx, cache, spec)
	// ... rest unchanged
}
```

`main.go`:
- blank imports `_ "gocloud.dev/blob/fileblob"`, `_ "gocloud.dev/blob/gcsblob"`, `_ "gocloud.dev/blob/s3blob"`;
- `ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)` один раз в `run` (`defer stop()`), передаётся в `execute` → `Build(ctx, cfg)` и `serve(ctx, cfg, arts)`;
- `serve` больше не создаёт свой `NotifyContext`.

- [ ] **Step 5: Run, expect PASS**: `go get gocloud.dev@v0.46.0 && go mod tidy && go test -race ./...`.
- [ ] **Step 6: Commit** `feat: cache pristine upstream charts in file, gs or s3 storage`.

### Task 2: Docs and smoke

- [ ] **Step 1: README.** Поле `cache` в примере конфига. В разделе Container: для `file://` при `readOnlyRootFilesystem` нужен volume; при нескольких репликах лучше облачный bucket; креды GCS через ADC или Workload Identity, S3 через стандартную цепочку AWS SDK или IRSA; запись удаляется вручную, если её нужно перезалить.
- [ ] **Step 2: Smoke.** Контейнер с `cache: file:///cache?create_dir=true`, volume на `/cache`, конфиг gotenberg. Первый старт наполняет кэш. Второй старт идёт с `--network none`, то есть без доступа к upstream, и должен стартовать и отдать тот же пропатченный чарт (проверка через `docker exec` не нужна: достаточно логов и того, что pod стал ready, или проверки через проброшенный порт при `--network none`, если это невозможно, то `serve` бинарником с недоступным upstream).
- [ ] **Step 3:** `go vet ./... && gofmt -l . && go test -race ./...`, commit `docs: document the upstream cache`.

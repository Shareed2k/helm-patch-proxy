# helm-patch-proxy Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** registry пропатченных Helm-чартов. В конфиге перечислены upstream чарты, их версии и патчи. Клиент (обычный `helm` v4) получает уже изменённый чарт и не знает об этом.

**Architecture:** при старте для каждого чарта из конфига выполняется fetch (OCI или HTTP repo, через Helm SDK), затем transform: `archive.LoadArchiveFiles` → git diff по файлам → merge дефолтных values с сохранением комментариев → `loader.LoadFiles` + `chartutil.Save` (тот же код, что `helm package`). Своего tar-кода нет. Готовые артефакты пушатся клиентом helm (`registry.Client.Push`): либо во встроенный in-memory registry из go-containerregistry, который наружу отдаётся read-only вместе с `index.yaml` (`serve`), либо в существующий registry (`push`). Своего кода OCI-протокола нет. Шаблоны не рендерятся, поэтому values клиента продолжают работать.

**Tech Stack:** Go 1.27 (local), Helm SDK v4.3.0, go-gitdiff v0.9.0, go.yaml.in/yaml/v3 v3.0.5, go-containerregistry v0.22.1 (`pkg/registry`: встроенный OCI registry), stdlib `flag`/`net/http`/`log/slog`. tgz целиком делает Helm SDK (`archive.LoadArchiveFiles`, `loader.LoadFiles`, `chartutil.Save`).

**Spec:** секция «Design» ниже. В Task 1 она копируется в `docs/superpowers/specs/2026-09-24-helm-patch-proxy-design.md`, а сам план в `docs/superpowers/plans/2026-09-24-helm-patch-proxy.md`.

## Context

Нужно накладывать свои изменения на сторонние чарты (зеркало registry, securityContext, правки шаблонов) без форков. От kustomize отказались: он работает только с отрендеренным YAML, а после рендера перестают работать values клиента. Вместо него патчатся файлы внутри tgz. Решения пользователя: патчи двух видов (A: values, C: diff); `required` задаётся per-patch; отдаются только чарты из конфига; два режима, `serve` и `push`; проект `~/my_projects/helm-patch-proxy`.

## Global Constraints

- Module: `github.com/Shareed2k/helm-patch-proxy` (тот же регистр, что у `github.com/Shareed2k/bifrost`, должен совпадать с URL репо).
- Deps pinned: `helm.sh/helm/v4@v4.3.0`, `github.com/bluekeyes/go-gitdiff@v0.9.0`, `go.yaml.in/yaml/v3@v3.0.5`, `github.com/google/go-containerregistry@v0.22.1`. Кроме них напрямую импортируется только `sigs.k8s.io/yaml`, который helm уже тянет транзитивно (нужен для `repo.IndexFile`, у него json-теги). Новых зависимостей нет (cobra/viper/testify не нужны).
- Layout: `cmd/helm-patch-proxy/main.go` (только wiring) + один пакет `internal/chartproxy`.
- Ошибки: `fmt.Errorf("context: %w")`, lowercase; либо log, либо return (не оба); несколько независимых ошибок собираются через `errors.Join`.
- Логи через `log/slog` в stderr. Креды не логируются никогда.
- Exit codes: 0 успех, 1 runtime error, 2 usage.
- Детерминизм: одинаковый вход даёт байт-в-байт одинаковые tgz, config и manifest (без `time.Now()` в артефактах).
- Коммиты заканчиваются строкой `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.

## Design

### Проверенные факты (Helm v4.3.0 source, 2026-09-24)

- `ChartDownloader` ищет чарт в content cache **по digest из index.yaml до скачивания** и после скачивания digest не проверяет. Поэтому `index.yaml` обязан содержать точный sha256 отдаваемого tgz, иначе клиент с закэшированным оригиналом получит непропатченный чарт. Digest принимается и как `sha256:hex`, и как голый hex; `helm repo index` пишет голый hex (`Encoded()`).
- `registry.Client.Pull` парсит config blob как JSON `chart.Metadata`. `Tags()` фильтрует через `semver.StrictNewVersion`, `_` превращается в `+`. По умолчанию `withChart: true`.
- `Push(data, ref, PushOptStrictMode(true))` строит config как `json.Marshal(meta)` и в strict mode требует, чтобы ref заканчивался на `/<name>:<version>`. Замену `+`→`_` в теге helm делает сам.
- При пустом credentials file `NewClient` берёт `helmpath.ConfigPath("registry/config.json")`, то есть креды из `helm registry login`.
- tgz читает и пишет сам helm. `archive.LoadArchiveFiles(io.Reader) ([]*archive.BufferedFile, error)` (`helm.sh/helm/v4/pkg/chart/loader/archive`) выдаёт имена относительно корня чарта и применяет `MaxDecompressedChartSize` = 100 MiB и проверки путей. `loader.LoadFiles` переносит `BufferedFile.ModTime` в каждый файл и в `c.ModTime` (Chart.yaml). `chartutil.Save(c, outDir) (string, error)` (пакет `util` в `helm.sh/helm/v4/pkg/chart/v2/util`) пишет tar с этими mtime (при нулевом mtime ставит `time.Now()`!) и gzip без ModTime. Отсюда детерминизм, если у добавленных файлов mtime ненулевой. Chart.yaml пишется через `yaml.Marshal(Metadata)`, values.yaml из raw-байт, вложенные `charts/*.tgz` превращаются в каталоги, как в `helm package`.
- go-gitdiff: убирает префиксы `a/` и `b/`, понимает `/dev/null` (IsNew/IsDelete), apply только strict, ошибка `*Conflict`.
- ggcr `pkg/registry` (v0.22.1): `New(opts ...Option) http.Handler` реализует OCI distribution spec. Blob и манифесты лежат в памяти под `sync.RWMutex`. На PUT принимается любой media type (helm-артефакты подходят). На GET/HEAD manifest ставятся `Docker-Content-Digest`, `Content-Type`, `Content-Length`. `tags/list` с пагинацией. **DELETE и PUT/POST реализованы**, поэтому наружу отдаём только GET/HEAD, остальное получает 405. В документации сказано, что пакет задуман «with an initial focus on tests», но для read-only статики из памяти его достаточно (на нём же работает `crane registry serve`).
- Registry заполняется при старте штатным `helm push`-кодом (`registry.Client.Push`) через `ClientOptHTTPClient` с in-memory `RoundTripper` прямо в handler, без сокета. `PushOptCreationTime` фиксируется равным mtime файла Chart.yaml, поэтому manifest digest одинаков на всех репликах и после рестартов (иначе helm пишет `time.Now()` в аннотацию `created`).

### Конфиг

```yaml
listen: :8080
tls: {certFile: "", keyFile: ""}          # опционально
charts:
  - repository: oci://ghcr.io/stefanprodan/charts   # или https://... (HTTP repo)
    chart: podinfo
    version: 6.9.0
    username: ${REG_USER}                 # os.ExpandEnv только для username/password
    password: ${REG_PASS}
    plainHTTP: false
    patches:                              # C: применяются первыми, к оригинальным файлам
      - file: patches/podinfo.diff        # путь относительно конфига
        required: true                    # не лёг → build fail; false → warn + skip
    values:                               # A: затем merge в values.yaml
      replicaCount: 3
```

- Семантика values: mapping в mapping сливается рекурсивно, любые другие значения заменяются, `null` удаляет ключ, списки заменяются целиком (как в Helm). Комментарии сохраняются.
- Публикуется под именем и версией из финального Chart.yaml. Дубликат name@version считается ошибкой.
- Без patches и values байты upstream отдаются как есть (mirror).

### Режимы

```
helm-patch-proxy serve [-config config.yaml]
helm-patch-proxy push  [-config config.yaml] -to oci://harbor.local/charts [-plain-http]
```

- Build при старте, **fail-fast**: любая ошибка (upstream, required patch, невалидный чарт) даёт exit 1, при этом в выводе перечислены все сломанные чарты. В k8s новый pod не поднимется, старые продолжат работать. Чтобы применить новый конфиг, нужен рестарт.
- `serve` routes: `/v2/...` → ggcr registry (только GET/HEAD, остальное 405) · `GET /index.yaml` · `GET /charts/{file}` · `GET /healthz`.
- Клиент: `helm install x oci://proxy:8080/podinfo --version 6.9.0` · `helm repo add p http://proxy:8080` · `dependencies: [{name: podinfo, version: 6.9.0, repository: oci://proxy:8080}]`.

### Вне scope v1

`.prov`/`--verify` (подпись ломается), патчи вложенных `charts/*.tgz` (у пропатченного чарта они сохраняются каталогами, как в `helm package`), комментарии в Chart.yaml пропатченного чарта (helm пересобирает его из Metadata), rename/copy/binary diff, reload по SIGHUP, аутентификация клиентов (делается на ingress), request logging, `.golangci.yml`/Makefile.

## File Structure

```
helm-patch-proxy/
├── cmd/helm-patch-proxy/main.go        # flags, signal, http.Server wiring
├── internal/chartproxy/
│   ├── config.go        # Config, ChartSpec, PatchSpec, LoadConfig
│   ├── transform.go     # helm load/save, applyDiff, mergeValues
│   ├── fetch.go         # OCI + HTTP upstream download
│   ├── build.go         # Artifact, Build
│   ├── serve.go         # NewHandler: ggcr registry (read-only) + chart repo
│   ├── push.go          # pushAll (общий для serve/push), Push
│   ├── helpers_test.go  # demoTGZ, fileContent, mustPatch
│   ├── transform_test.go
│   ├── config_test.go
│   ├── e2e_test.go
│   └── testdata/{demo/..., patches/...}
├── docs/superpowers/{specs,plans}/...
├── example.yaml
├── README.md
└── .gitignore
```

---

### Task 1: Scaffold, diff apply, helm repackaging

**Files:**
- Create: `.gitignore`, `go.mod`, `docs/superpowers/specs/2026-09-24-helm-patch-proxy-design.md`, `docs/superpowers/plans/2026-09-24-helm-patch-proxy.md`
- Create: `internal/chartproxy/config.go` (только типы для этой задачи), `internal/chartproxy/transform.go`
- Create: `internal/chartproxy/testdata/demo/{Chart.yaml,values.yaml,templates/deployment.yaml}`, `internal/chartproxy/testdata/patches/{security.diff,new-file.diff,broken.diff}`
- Test: `internal/chartproxy/helpers_test.go`, `internal/chartproxy/transform_test.go`

**Interfaces:**
- Produces: `type PatchSpec struct { File string; Required bool; data []byte }`; `transform(tgz []byte, patches []PatchSpec, values yaml.Node) ([]byte, error)`; `pack([]*archive.BufferedFile) ([]byte, error)`; `indexOf([]*archive.BufferedFile, name string) int`; `chartModTime([]*archive.BufferedFile) time.Time`; test helpers `demoTGZ(t, version string) []byte`, `fileContent(t, tgz []byte, name string) (string, bool)` (name относительно корня чарта), `mustPatch(t, file string, required bool) PatchSpec`.

- [ ] **Step 1: Scaffold**

```bash
mkdir -p ~/my_projects/helm-patch-proxy && cd ~/my_projects/helm-patch-proxy
git init -q
go mod init github.com/Shareed2k/helm-patch-proxy
go get helm.sh/helm/v4@v4.3.0 github.com/bluekeyes/go-gitdiff@v0.9.0 go.yaml.in/yaml/v3@v3.0.5 github.com/google/go-containerregistry@v0.22.1
mkdir -p docs/superpowers/specs docs/superpowers/plans internal/chartproxy/testdata/demo/templates internal/chartproxy/testdata/patches cmd/helm-patch-proxy
cp ~/.claude/plans/u-menja-pojavilas-ideja-jazzy-teacup.md docs/superpowers/plans/2026-09-24-helm-patch-proxy.md
```

Секцию «Design» из плана скопировать в `docs/superpowers/specs/2026-09-24-helm-patch-proxy-design.md`. `.gitignore`:

```
/helm-patch-proxy
/config.yaml
```

- [ ] **Step 2: Testdata chart**

`internal/chartproxy/testdata/demo/Chart.yaml`:
```yaml
apiVersion: v2
name: demo
version: 0.1.0
```

`internal/chartproxy/testdata/demo/values.yaml`:
```yaml
# Default values for demo.
image:
  registry: docker.io # upstream registry
  repository: nginx
replicas: 1
debug: true
```

`internal/chartproxy/testdata/demo/templates/deployment.yaml` (ровно 11 строк, с newline в конце):
```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}
spec:
  replicas: {{ .Values.replicas }}
  template:
    spec:
      containers:
        - name: app
          image: "{{ .Values.image.registry }}/{{ .Values.image.repository }}"
```

`internal/chartproxy/testdata/patches/security.diff`:
```diff
diff --git a/templates/deployment.yaml b/templates/deployment.yaml
--- a/templates/deployment.yaml
+++ b/templates/deployment.yaml
@@ -9,3 +9,5 @@ spec:
       containers:
         - name: app
           image: "{{ .Values.image.registry }}/{{ .Values.image.repository }}"
+          securityContext:
+            readOnlyRootFilesystem: true
```

`internal/chartproxy/testdata/patches/new-file.diff`:
```diff
diff --git a/templates/networkpolicy.yaml b/templates/networkpolicy.yaml
new file mode 100644
--- /dev/null
+++ b/templates/networkpolicy.yaml
@@ -0,0 +1,4 @@
+apiVersion: networking.k8s.io/v1
+kind: NetworkPolicy
+metadata:
+  name: {{ .Release.Name }}
```

`internal/chartproxy/testdata/patches/broken.diff`:
```diff
diff --git a/templates/deployment.yaml b/templates/deployment.yaml
--- a/templates/deployment.yaml
+++ b/templates/deployment.yaml
@@ -1,2 +1,2 @@
-apiVersion: apps/v2
+apiVersion: apps/v3
 kind: Deployment
```

Если хочется перепроверить hunk'и: `cp -r testdata/demo /tmp/d && cd /tmp/d && git init -q && git add -A && git commit -qm x`, затем правка и `git diff`.

- [ ] **Step 3: Test helpers** `internal/chartproxy/helpers_test.go`

```go
package chartproxy

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"helm.sh/helm/v4/pkg/chart/loader/archive"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
)

// demoTGZ packages testdata/demo with helm itself, at the given chart version.
func demoTGZ(t *testing.T, version string) []byte {
	t.Helper()
	ch, err := loader.LoadDir("testdata/demo")
	if err != nil {
		t.Fatal(err)
	}
	ch.Metadata.Version = version
	path, err := chartutil.Save(ch, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tgz, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return tgz
}

// fileContent returns one chart-relative file (e.g. "values.yaml") from a chart archive.
func fileContent(t *testing.T, tgz []byte, name string) (string, bool) {
	t.Helper()
	files, err := archive.LoadArchiveFiles(bytes.NewReader(tgz))
	if err != nil {
		t.Fatal(err)
	}
	if i := indexOf(files, name); i >= 0 {
		return string(files[i].Data), true
	}
	return "", false
}

func mustPatch(t *testing.T, file string, required bool) PatchSpec {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "patches", file))
	if err != nil {
		t.Fatal(err)
	}
	return PatchSpec{File: file, Required: required, data: data}
}
```

- [ ] **Step 4: Failing test** `internal/chartproxy/transform_test.go`

```go
package chartproxy

import (
	"bytes"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestTransformDiffs(t *testing.T) {
	t.Parallel()
	upstream := demoTGZ(t, "0.1.0")

	tests := []struct {
		name     string
		patches  []PatchSpec
		wantErr  string
		wantFile string
		want     string
	}{
		{
			name:     "diff applied",
			patches:  []PatchSpec{mustPatch(t, "security.diff", true)},
			wantFile: "templates/deployment.yaml",
			want:     "readOnlyRootFilesystem: true",
		},
		{
			name:     "new file created",
			patches:  []PatchSpec{mustPatch(t, "new-file.diff", true)},
			wantFile: "templates/networkpolicy.yaml",
			want:     "kind: NetworkPolicy",
		},
		{
			name:    "required broken diff fails",
			patches: []PatchSpec{mustPatch(t, "broken.diff", true)},
			wantErr: "broken.diff",
		},
		{
			name: "optional broken diff skipped",
			patches: []PatchSpec{
				mustPatch(t, "broken.diff", false),
				mustPatch(t, "security.diff", true),
			},
			wantFile: "templates/deployment.yaml",
			want:     "readOnlyRootFilesystem: true",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, err := transform(upstream, tt.patches, yaml.Node{})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, ok := fileContent(t, out, tt.wantFile)
			if !ok || !strings.Contains(got, tt.want) {
				t.Errorf("%s = %q, want containing %q", tt.wantFile, got, tt.want)
			}
		})
	}
}

func TestTransformPassthroughAndDeterminism(t *testing.T) {
	t.Parallel()
	upstream := demoTGZ(t, "0.1.0")

	same, err := transform(upstream, nil, yaml.Node{})
	if err != nil || !bytes.Equal(same, upstream) {
		t.Fatalf("no patches must return upstream bytes, err=%v", err)
	}

	patches := []PatchSpec{mustPatch(t, "security.diff", true)}
	a, errA := transform(upstream, patches, yaml.Node{})
	b, errB := transform(upstream, patches, yaml.Node{})
	if errA != nil || errB != nil || !bytes.Equal(a, b) {
		t.Fatalf("transform is not deterministic: %v %v", errA, errB)
	}
}
```

- [ ] **Step 5: Run, expect FAIL**

Run: `cd internal/chartproxy && go test ./...`
Expected: FAIL, compile errors `undefined: transform`, `undefined: indexOf`, `undefined: PatchSpec`.

- [ ] **Step 6: Implement** `internal/chartproxy/config.go` (только тип, полный конфиг в Task 3)

```go
package chartproxy

// PatchSpec is one git-style diff applied to the pristine upstream chart files.
type PatchSpec struct {
	File     string `yaml:"file"`
	Required bool   `yaml:"required"`
	data     []byte
}
```

`internal/chartproxy/transform.go`:

```go
package chartproxy

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/bluekeyes/go-gitdiff/gitdiff"
	"go.yaml.in/yaml/v3"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
)

// transform applies the diffs (written against pristine upstream files), then merges
// values into values.yaml, then repackages with helm's own code. With nothing to do it
// returns the upstream bytes untouched.
func transform(tgz []byte, patches []PatchSpec, values yaml.Node) ([]byte, error) {
	if len(patches) == 0 && values.Kind == 0 {
		return tgz, nil
	}
	// helm enforces its 100 MiB limit and path checks here: upstream archives are untrusted.
	files, err := archive.LoadArchiveFiles(bytes.NewReader(tgz))
	if err != nil {
		return nil, fmt.Errorf("open chart archive: %w", err)
	}
	for _, p := range patches {
		patched, err := applyDiff(files, p.data)
		if err != nil {
			if p.Required {
				return nil, fmt.Errorf("patch %s: %w", p.File, err)
			}
			slog.Warn("optional patch skipped", "patch", p.File, "err", err)
			continue
		}
		files = patched
	}
	return pack(files)
}

// pack builds the archive with the same code as `helm package`. helm v4 keeps each
// file's mtime, so equal input gives equal bytes (and equal OCI digests on every replica).
func pack(files []*archive.BufferedFile) ([]byte, error) {
	ch, err := loader.LoadFiles(files)
	if err != nil {
		return nil, fmt.Errorf("load patched chart: %w", err)
	}
	dir, err := os.MkdirTemp("", "helm-patch-proxy-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(dir) // best-effort cleanup of a private temp dir
	path, err := chartutil.Save(ch, dir)
	if err != nil {
		return nil, fmt.Errorf("package chart: %w", err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read packaged chart: %w", err)
	}
	return out, nil
}

func indexOf(files []*archive.BufferedFile, name string) int {
	return slices.IndexFunc(files, func(f *archive.BufferedFile) bool { return f.Name == name })
}

// chartModTime dates added files like Chart.yaml: with a zero mtime helm's Save
// stamps time.Now() and the output stops being deterministic.
func chartModTime(files []*archive.BufferedFile) time.Time {
	if i := indexOf(files, "Chart.yaml"); i >= 0 {
		return files[i].ModTime
	}
	return time.Unix(0, 0)
}

// applyDiff applies every file of a git-style diff, or none of them. Entries are
// replaced, never mutated, so a skipped optional patch leaves no trace.
func applyDiff(files []*archive.BufferedFile, diff []byte) ([]*archive.BufferedFile, error) {
	fds, _, err := gitdiff.Parse(bytes.NewReader(diff))
	if err != nil {
		return nil, fmt.Errorf("parse diff: %w", err)
	}
	if len(fds) == 0 {
		return nil, errors.New("diff contains no files")
	}
	out := slices.Clone(files)
	for _, fd := range fds {
		if fd.IsBinary || fd.IsRename || fd.IsCopy {
			return nil, fmt.Errorf("%s: binary, rename and copy diffs are not supported", fd.NewName)
		}
		name := fd.OldName
		if fd.IsNew {
			name = fd.NewName
		}
		i := indexOf(out, name)
		var src []byte
		switch {
		case fd.IsNew && i >= 0:
			return nil, fmt.Errorf("%s: new file already exists", name)
		case !fd.IsNew && i < 0:
			return nil, fmt.Errorf("%s: file not found in chart", name)
		case i >= 0:
			src = out[i].Data
		}
		var buf bytes.Buffer
		if err := gitdiff.Apply(&buf, bytes.NewReader(src), fd); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		switch {
		case fd.IsDelete:
			out = slices.Delete(out, i, i+1)
		case fd.IsNew:
			out = append(out, &archive.BufferedFile{Name: name, ModTime: chartModTime(out), Data: buf.Bytes()})
		default:
			out[i] = &archive.BufferedFile{Name: name, ModTime: out[i].ModTime, Data: buf.Bytes()}
		}
	}
	return out, nil
}
```

- [ ] **Step 7: Run, expect PASS**

Run: `go mod tidy && cd internal/chartproxy && go test -race ./...`
Expected: PASS. Если `security.diff` даёт `*Conflict`, пересоздать diff через git, как описано в Step 2. Если падает determinism-тест, проверить, что ни у одного `BufferedFile` нет нулевого `ModTime`.

- [ ] **Step 8: Commit**

```bash
git add -A
git commit -m "feat: git diff patching with helm repackaging" -m "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"
```

---

### Task 2: Values merge with comments preserved

**Files:**
- Modify: `internal/chartproxy/transform.go` (`transform` + новые `mergeValuesFile`, `mergeNodes`, `mappingIndex`)
- Test: `internal/chartproxy/transform_test.go`

**Interfaces:**
- Consumes: `indexOf`, `chartModTime`, `pack` (Task 1).
- Produces: `transform` мёржит `values` (`yaml.Node` вида MappingNode, zero Kind значит «нет») в `values.yaml`.

- [ ] **Step 1: Failing test** (добавить в `transform_test.go`)

```go
func TestTransformValues(t *testing.T) {
	t.Parallel()
	var doc yaml.Node
	src := "image:\n  registry: mirror.local\ndebug: null\nextra: 1\n"
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatal(err)
	}

	out, err := transform(demoTGZ(t, "0.1.0"), nil, *doc.Content[0])
	if err != nil {
		t.Fatal(err)
	}
	got, _ := fileContent(t, out, "values.yaml")
	for _, want := range []string{
		"# Default values for demo.",
		"registry: mirror.local # upstream registry",
		"repository: nginx",
		"extra: 1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("values.yaml missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "debug:") {
		t.Errorf("null must delete key:\n%s", got)
	}
}
```

- [ ] **Step 2: Run, expect FAIL**

Run: `cd internal/chartproxy && go test -run TestTransformValues ./...`
Expected: FAIL, `values.yaml missing "registry: mirror.local ..."` (values пока игнорируются).

- [ ] **Step 3: Implement.** В `transform` перед `return pack(files)` добавить:

```go
	if values.Kind != 0 {
		if files, err = mergeValuesFile(files, values); err != nil {
			return nil, err
		}
	}
```

В конец `transform.go`:

```go
func mergeValuesFile(files []*archive.BufferedFile, values yaml.Node) ([]*archive.BufferedFile, error) {
	i := indexOf(files, "values.yaml")
	var doc yaml.Node
	if i >= 0 {
		if err := yaml.Unmarshal(files[i].Data, &doc); err != nil {
			return nil, fmt.Errorf("parse values.yaml: %w", err)
		}
	}
	if len(doc.Content) == 0 { // missing, empty or comment-only file
		doc.Kind = yaml.DocumentNode
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	if doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("values.yaml is not a mapping")
	}
	mergeNodes(doc.Content[0], &values)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("encode values.yaml: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encode values.yaml: %w", err)
	}
	merged := &archive.BufferedFile{Name: "values.yaml", ModTime: chartModTime(files), Data: buf.Bytes()}
	out := slices.Clone(files)
	if i < 0 {
		return append(out, merged), nil
	}
	merged.ModTime = files[i].ModTime
	out[i] = merged
	return out, nil
}

// mergeNodes merges src into dst the way Helm merges values: maps recurse, anything
// else replaces, null deletes. dst comments survive.
func mergeNodes(dst, src *yaml.Node) {
	for i := 0; i+1 < len(src.Content); i += 2 {
		key, val := src.Content[i], src.Content[i+1]
		j := mappingIndex(dst, key.Value)
		isNull := val.ShortTag() == "!!null"
		switch {
		case j < 0 && isNull:
		case j < 0:
			dst.Content = append(dst.Content, key, val)
		case isNull:
			dst.Content = slices.Delete(dst.Content, j, j+2)
		case dst.Content[j+1].Kind == yaml.MappingNode && val.Kind == yaml.MappingNode:
			mergeNodes(dst.Content[j+1], val)
		default:
			v := *val
			if v.LineComment == "" {
				v.LineComment = dst.Content[j+1].LineComment
			}
			dst.Content[j+1] = &v
		}
	}
}

func mappingIndex(m *yaml.Node, key string) int {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return i
		}
	}
	return -1
}
```

- [ ] **Step 4: Run, expect PASS**

Run: `cd internal/chartproxy && go test -race ./...`
Expected: PASS. Если yaml.v3 ставит комментарий иначе (например, с двумя пробелами), поправить ожидаемую строку в тесте, а не код.

- [ ] **Step 5: Commit**

```bash
git add -A
git commit -m "feat: merge default values with comments preserved" -m "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"
```

---

### Task 3: Config loading and validation

**Files:**
- Modify: `internal/chartproxy/config.go`
- Test: `internal/chartproxy/config_test.go`

**Interfaces:**
- Produces: `type Config struct { Listen string; TLS TLSConfig; Charts []ChartSpec }`, `type TLSConfig struct { CertFile, KeyFile string }`, `type ChartSpec struct { Repository, Chart, Version, Username, Password string; PlainHTTP bool; Patches []PatchSpec; Values yaml.Node }`, `func LoadConfig(path string) (Config, error)`, `func (c ChartSpec) ref() string`.

- [ ] **Step 1: Failing test** `internal/chartproxy/config_test.go`

```go
package chartproxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	t.Setenv("TEST_REG_PASS", "s3cret")
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "valid",
			yaml: `charts:
  - repository: oci://ghcr.io/x
    chart: demo
    version: 0.1.0
    password: ${TEST_REG_PASS}
    patches: [{file: p.diff, required: true}]
    values: {a: 1}
`,
		},
		{name: "missing version", yaml: "charts: [{repository: oci://x, chart: demo}]", wantErr: "version is required"},
		{name: "bad scheme", yaml: "charts: [{repository: ftp://x, chart: demo, version: 1.0.0}]", wantErr: "want oci://"},
		{name: "unknown field", yaml: "charts: [{repo: oci://x}]", wantErr: "not found"},
		{name: "missing patch file", yaml: "charts: [{repository: oci://x, chart: d, version: 1.0.0, patches: [{file: nope.diff}]}]", wantErr: "nope.diff"},
		{name: "values not a map", yaml: "charts: [{repository: oci://x, chart: d, version: 1.0.0, values: [1]}]", wantErr: "values must be a mapping"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "p.diff"), []byte("diff"), 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte(tt.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			c := cfg.Charts[0]
			if cfg.Listen != ":8080" || c.Password != "s3cret" || string(c.Patches[0].data) != "diff" {
				t.Errorf("unexpected config: listen=%q password-expanded=%v patch=%q",
					cfg.Listen, c.Password == "s3cret", c.Patches[0].data)
			}
		})
	}
}
```

- [ ] **Step 2: Run, expect FAIL**

Run: `cd internal/chartproxy && go test -run TestLoadConfig ./...`
Expected: FAIL, `undefined: LoadConfig`.

- [ ] **Step 3: Implement.** Заменить `config.go` целиком:

```go
package chartproxy

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Config lists the upstream charts to publish and how to patch them.
type Config struct {
	Listen string      `yaml:"listen"`
	TLS    TLSConfig   `yaml:"tls"`
	Charts []ChartSpec `yaml:"charts"`
}

type TLSConfig struct {
	CertFile string `yaml:"certFile"`
	KeyFile  string `yaml:"keyFile"`
}

// ChartSpec mirrors a Chart.yaml dependency entry plus the patches to apply.
type ChartSpec struct {
	Repository string      `yaml:"repository"`
	Chart      string      `yaml:"chart"`
	Version    string      `yaml:"version"`
	Username   string      `yaml:"username"`
	Password   string      `yaml:"password"`
	PlainHTTP  bool        `yaml:"plainHTTP"`
	Patches    []PatchSpec `yaml:"patches"`
	Values     yaml.Node   `yaml:"values"`
}

// PatchSpec is one git-style diff applied to the pristine upstream chart files.
type PatchSpec struct {
	File     string `yaml:"file"`
	Required bool   `yaml:"required"`
	data     []byte
}

// LoadConfig reads the config, expands ${ENV} in credentials and loads patch files
// relative to the config's directory. It reports every invalid chart at once.
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.Listen = cmp.Or(cfg.Listen, ":8080")

	dir := filepath.Dir(path)
	var errs []error
	for i := range cfg.Charts {
		c := &cfg.Charts[i]
		c.Username = os.ExpandEnv(c.Username)
		c.Password = os.ExpandEnv(c.Password)
		if err := c.validate(); err != nil {
			errs = append(errs, fmt.Errorf("charts[%d]: %w", i, err))
			continue
		}
		for j := range c.Patches {
			p := &c.Patches[j]
			if !filepath.IsAbs(p.File) {
				p.File = filepath.Join(dir, p.File)
			}
			if p.data, err = os.ReadFile(p.File); err != nil {
				errs = append(errs, fmt.Errorf("charts[%d]: %w", i, err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c ChartSpec) validate() error {
	hasScheme := strings.HasPrefix(c.Repository, "oci://") ||
		strings.HasPrefix(c.Repository, "http://") ||
		strings.HasPrefix(c.Repository, "https://")
	switch {
	case !hasScheme:
		return fmt.Errorf("repository %q: want oci://, http:// or https://", c.Repository)
	case c.Chart == "":
		return errors.New("chart is required")
	case c.Version == "":
		return errors.New("version is required")
	case c.Values.Kind != 0 && c.Values.Kind != yaml.MappingNode:
		return errors.New("values must be a mapping")
	}
	return nil
}

// ref identifies a chart in logs and errors; it never includes credentials.
func (c ChartSpec) ref() string {
	return c.Repository + "/" + c.Chart + "@" + c.Version
}
```

- [ ] **Step 4: Run, expect PASS**

Run: `cd internal/chartproxy && go test -race ./...`
Expected: PASS (все тесты Task 1–3).

- [ ] **Step 5: Commit**

```bash
git add -A
git commit -m "feat: config loading with validation" -m "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"
```

---

### Task 4: Fetch from OCI/HTTP upstreams and Build artifacts

**Files:**
- Create: `internal/chartproxy/fetch.go`, `internal/chartproxy/build.go`
- Test: `internal/chartproxy/e2e_test.go`

**Interfaces:**
- Consumes: `ChartSpec`, `transform` (Tasks 1–3).
- Produces: `type Artifact struct { meta *chart.Metadata; chart []byte; digest string; created time.Time }`, `func Build(cfg Config) ([]Artifact, error)`, `sha256Hex([]byte) string`, `newRegistryClient(plainHTTP bool, username, password string, extra ...registry.ClientOption) (*registry.Client, error)`, `ociTag(version string) string`, test harness `newUpstreams(t) (cfg Config, rc *registry.Client)`.

- [ ] **Step 1: Failing test** `internal/chartproxy/e2e_test.go`

```go
package chartproxy

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ggcr "github.com/google/go-containerregistry/pkg/registry"
	"go.yaml.in/yaml/v3"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/registry"
	repo "helm.sh/helm/v4/pkg/repo/v1"
	k8syaml "sigs.k8s.io/yaml"
)

// newUpstreams starts an HTTP chart repo serving demo 0.1.0 and an OCI registry
// holding demo 0.2.0, and returns a config patching both.
func newUpstreams(t *testing.T) (Config, *registry.Client) {
	t.Helper()
	t.Setenv("HELM_CONFIG_HOME", t.TempDir()) // hermetic registry credentials

	v1 := demoTGZ(t, "0.1.0")
	idx := repo.NewIndexFile()
	md := &chart.Metadata{APIVersion: "v2", Name: "demo", Version: "0.1.0"}
	if err := idx.MustAdd(md, "demo-0.1.0.tgz", "", sha256Hex(v1)); err != nil {
		t.Fatal(err)
	}
	idxYAML, err := k8syaml.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	httpUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			w.Write(idxYAML)
		case "/demo-0.1.0.tgz":
			w.Write(v1)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(httpUp.Close)

	ociUp := httptest.NewServer(ggcr.New(ggcr.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(ociUp.Close)
	ociHost := strings.TrimPrefix(ociUp.URL, "http://")
	rc, err := newRegistryClient(true, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rc.Push(demoTGZ(t, "0.2.0"), ociHost+"/charts/demo:0.2.0", registry.PushOptStrictMode(true)); err != nil {
		t.Fatal(err)
	}

	var values yaml.Node
	if err := yaml.Unmarshal([]byte("image:\n  registry: mirror.local\n"), &values); err != nil {
		t.Fatal(err)
	}
	security := mustPatch(t, "security.diff", true)
	return Config{Charts: []ChartSpec{
		{Repository: httpUp.URL, Chart: "demo", Version: "0.1.0", Patches: []PatchSpec{security}, Values: *values.Content[0]},
		{Repository: "oci://" + ociHost + "/charts", Chart: "demo", Version: "0.2.0", PlainHTTP: true, Patches: []PatchSpec{security}},
	}}, rc
}

func assertPatched(t *testing.T, tgz []byte) {
	t.Helper()
	got, _ := fileContent(t, tgz, "templates/deployment.yaml")
	if !strings.Contains(got, "readOnlyRootFilesystem: true") {
		t.Errorf("deployment.yaml not patched:\n%s", got)
	}
}

func TestBuild(t *testing.T) {
	cfg, _ := newUpstreams(t)
	arts, err := Build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 2 {
		t.Fatalf("got %d artifacts, want 2", len(arts))
	}
	for _, a := range arts {
		assertPatched(t, a.chart)
	}
	if v, _ := fileContent(t, arts[0].chart, "values.yaml"); !strings.Contains(v, "registry: mirror.local") {
		t.Errorf("values not merged:\n%s", v)
	}

	again, err := Build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := range arts {
		if !bytes.Equal(again[i].chart, arts[i].chart) || !again[i].created.Equal(arts[i].created) {
			t.Errorf("build of %s is not deterministic", arts[i].meta.Version)
		}
	}

	cfg.Charts = append(cfg.Charts, cfg.Charts[0])
	if _, err := Build(cfg); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("err = %v, want duplicate", err)
	}
}
```

- [ ] **Step 2: Run, expect FAIL**

Run: `cd internal/chartproxy && go test -run TestBuild ./...`
Expected: FAIL, `undefined: newRegistryClient`, `undefined: Build`.

- [ ] **Step 3: Implement** `internal/chartproxy/fetch.go`

```go
package chartproxy

import (
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/registry"
	repo "helm.sh/helm/v4/pkg/repo/v1"
)

const fetchTimeout = 2 * time.Minute

// fetch downloads the upstream chart archive the same way helm does.
func fetch(c ChartSpec) ([]byte, error) {
	if base, ok := strings.CutPrefix(c.Repository, "oci://"); ok {
		return fetchOCI(c, base)
	}
	return fetchHTTP(c)
}

func fetchOCI(c ChartSpec, base string) ([]byte, error) {
	client, err := newRegistryClient(c.PlainHTTP, c.Username, c.Password)
	if err != nil {
		return nil, err
	}
	ref := fmt.Sprintf("%s/%s:%s", strings.TrimSuffix(base, "/"), c.Chart, ociTag(c.Version))
	res, err := client.Pull(ref)
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", ref, err)
	}
	return res.Chart.Data, nil
}

// newRegistryClient falls back to `helm registry login` credentials when username is empty.
func newRegistryClient(plainHTTP bool, username, password string, extra ...registry.ClientOption) (*registry.Client, error) {
	opts := append([]registry.ClientOption{registry.ClientOptWriter(io.Discard)}, extra...)
	if plainHTTP {
		opts = append(opts, registry.ClientOptPlainHTTP())
	}
	if username != "" {
		opts = append(opts, registry.ClientOptBasicAuth(username, password))
	}
	client, err := registry.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("create registry client: %w", err)
	}
	return client, nil
}

// ociTag applies helm's convention: '+' is not allowed in OCI tags.
func ociTag(version string) string {
	return strings.ReplaceAll(version, "+", "_")
}

func fetchHTTP(c ChartSpec) ([]byte, error) {
	getters := getter.Providers{{Schemes: []string{"http", "https"}, New: getter.NewHTTPGetter}}
	chartURL, err := repo.FindChartInRepoURL(
		c.Repository,
		c.Chart,
		getters,
		repo.WithChartVersion(c.Version),
		repo.WithUsernamePassword(c.Username, c.Password),
	)
	if err != nil {
		return nil, fmt.Errorf("find %s in %s: %w", c.Chart, c.Repository, err)
	}
	opts := []getter.Option{getter.WithTimeout(fetchTimeout)}
	// Like helm: repo credentials go only to the repo's own host.
	if c.Username != "" && sameHost(c.Repository, chartURL) {
		opts = append(opts, getter.WithBasicAuth(c.Username, c.Password))
	}
	g, err := getter.NewHTTPGetter(opts...)
	if err != nil {
		return nil, fmt.Errorf("create http getter: %w", err)
	}
	buf, err := g.Get(chartURL)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", chartURL, err)
	}
	return buf.Bytes(), nil
}

func sameHost(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	return errA == nil && errB == nil && ua.Host == ub.Host
}
```

`internal/chartproxy/build.go`:

```go
package chartproxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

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
func Build(cfg Config) ([]Artifact, error) {
	arts := make([]Artifact, 0, len(cfg.Charts))
	seen := map[string]bool{}
	var errs []error
	// ponytail: sequential fetch, errgroup if startup time with many charts matters
	for _, spec := range cfg.Charts {
		a, err := buildOne(spec)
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

func buildOne(spec ChartSpec) (Artifact, error) {
	raw, err := fetch(spec)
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
```

- [ ] **Step 4: Run, expect PASS**

Run: `go mod tidy && cd internal/chartproxy && go test -race ./...`
Expected: PASS. Если сигнатура Helm SDK отличается от ожидаемой, свериться через `go doc helm.sh/helm/v4/pkg/registry Client.Pull` (и так же для `repo.FindChartInRepoURL`, `getter.NewHTTPGetter`) и поправить вызов, логику не менять.

- [ ] **Step 5: Commit**

```bash
git add -A
git commit -m "feat: fetch and patch upstream charts" -m "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"
```

---

### Task 5: Serve via embedded go-containerregistry registry + chart repo

**Files:**
- Create: `internal/chartproxy/serve.go`, `internal/chartproxy/push.go` (только `pushAll`)
- Test: `internal/chartproxy/e2e_test.go` (добавить `TestServe`)

**Interfaces:**
- Consumes: `Artifact`, `Build`, `sha256Hex`, `newRegistryClient`, `newUpstreams`, `assertPatched` (Task 4).
- Produces: `func NewHandler(arts []Artifact) (http.Handler, error)`, `pushAll(client *registry.Client, arts []Artifact, base string) error`.

- [ ] **Step 1: Failing test** (добавить в `e2e_test.go`, плюс импорты `"net/http"` уже есть, добавить `"helm.sh/helm/v4/pkg/getter"`)

```go
func TestServe(t *testing.T) {
	cfg, rc := newUpstreams(t)
	arts, err := Build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(arts)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(h)
	t.Cleanup(proxy.Close)
	proxyHost := strings.TrimPrefix(proxy.URL, "http://")

	t.Run("oci pull", func(t *testing.T) {
		res, err := rc.Pull(proxyHost + "/demo:0.2.0")
		if err != nil {
			t.Fatal(err)
		}
		assertPatched(t, res.Chart.Data)
	})

	t.Run("chart repo download matches index digest", func(t *testing.T) {
		getters := getter.Providers{{Schemes: []string{"http"}, New: getter.NewHTTPGetter}}
		u, err := repo.FindChartInRepoURL(proxy.URL, "demo", getters, repo.WithChartVersion("0.1.0"))
		if err != nil {
			t.Fatal(err)
		}
		g, err := getter.NewHTTPGetter()
		if err != nil {
			t.Fatal(err)
		}
		buf, err := g.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		assertPatched(t, buf.Bytes())

		resp, err := http.Get(proxy.URL + "/index.yaml")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var idx repo.IndexFile
		if err := k8syaml.Unmarshal(body, &idx); err != nil {
			t.Fatal(err)
		}
		cv, err := idx.Get("demo", "0.1.0")
		if err != nil {
			t.Fatal(err)
		}
		// helm's content cache is keyed by this digest: a mismatch serves stale upstream bytes.
		if cv.Digest != sha256Hex(buf.Bytes()) {
			t.Errorf("index digest %s does not match served chart", cv.Digest)
		}
	})

	t.Run("unknown manifest", func(t *testing.T) {
		resp, err := http.Get(proxy.URL + "/v2/demo/manifests/9.9.9")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("status = %d, want 404", resp.StatusCode)
		}
	})

	t.Run("registry is read-only", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodDelete, proxy.URL+"/v2/demo/manifests/0.2.0", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("DELETE status = %d, want 405", resp.StatusCode)
		}
	})

	t.Run("replicas serve identical digests", func(t *testing.T) {
		h2, err := NewHandler(arts)
		if err != nil {
			t.Fatal(err)
		}
		replica := httptest.NewServer(h2)
		t.Cleanup(replica.Close)
		d1, err := rc.Resolve(proxyHost + "/demo:0.2.0")
		if err != nil {
			t.Fatal(err)
		}
		d2, err := rc.Resolve(strings.TrimPrefix(replica.URL, "http://") + "/demo:0.2.0")
		if err != nil {
			t.Fatal(err)
		}
		if d1.Digest != d2.Digest {
			t.Errorf("manifest digest differs between replicas: %s vs %s", d1.Digest, d2.Digest)
		}
	})
}
```

- [ ] **Step 2: Run, expect FAIL**

Run: `cd internal/chartproxy && go test -run TestServe ./...`
Expected: FAIL, `undefined: NewHandler`.

- [ ] **Step 3: Implement** `internal/chartproxy/serve.go`

```go
package chartproxy

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"time"

	ggcr "github.com/google/go-containerregistry/pkg/registry"
	"helm.sh/helm/v4/pkg/registry"
	repo "helm.sh/helm/v4/pkg/repo/v1"
	k8syaml "sigs.k8s.io/yaml"
)

// internalHost only names the in-process registry; no socket is opened for it.
const internalHost = "helm-patch-proxy.internal"

// NewHandler serves the artifacts read-only as an OCI registry (/v2/, go-containerregistry)
// and as a classic chart repository (/index.yaml, /charts/).
func NewHandler(arts []Artifact) (http.Handler, error) {
	reg := ggcr.New(ggcr.Logger(log.New(io.Discard, "", 0)))
	// Fill the registry with helm's own push code, delivered straight to the handler.
	client, err := newRegistryClient(true, "", "",
		registry.ClientOptHTTPClient(&http.Client{Transport: handlerTransport{reg}}),
	)
	if err != nil {
		return nil, err
	}
	if err := pushAll(client, arts, internalHost); err != nil {
		return nil, fmt.Errorf("fill registry: %w", err)
	}

	files := map[string]*Artifact{}
	idx := repo.NewIndexFile()
	for i := range arts {
		a := &arts[i]
		file := fmt.Sprintf("%s-%s.tgz", a.meta.Name, a.meta.Version)
		files[file] = a
		// Bare hex like `helm repo index`; helm's content cache is keyed by it.
		if err := idx.MustAdd(a.meta, "charts/"+file, "", a.digest); err != nil {
			return nil, fmt.Errorf("index %s: %w", file, err)
		}
	}
	idx.SortEntries()
	index, err := k8syaml.Marshal(idx)
	if err != nil {
		return nil, fmt.Errorf("encode index.yaml: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/v2/", readOnly(reg))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		serveBytes(w, r, "text/plain", []byte("ok\n"))
	})
	mux.HandleFunc("GET /index.yaml", func(w http.ResponseWriter, r *http.Request) {
		serveBytes(w, r, "application/x-yaml", index)
	})
	mux.HandleFunc("GET /charts/{file}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := files[r.PathValue("file")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		serveBytes(w, r, "application/gzip", a.chart)
	})
	return mux, nil
}

// readOnly exposes pulls only: ggcr's registry also implements push and delete.
func readOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "read-only registry", http.StatusMethodNotAllowed)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// handlerTransport delivers client requests straight to an http.Handler, no socket.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	if r.Body != nil {
		r.Body.Close() // RoundTripper contract; the handler already drained it
	}
	return rec.Result(), nil
}

// serveBytes handles HEAD, Range and Content-Length for static content.
func serveBytes(w http.ResponseWriter, r *http.Request, contentType string, b []byte) {
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}
```

`internal/chartproxy/push.go`:

```go
package chartproxy

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"helm.sh/helm/v4/pkg/registry"
)

// pushAll uploads artifacts under base (host[/path]) with helm's push. Pinning the
// "created" annotation to Chart.yaml's mtime gives every replica the same digests.
func pushAll(client *registry.Client, arts []Artifact, base string) error {
	var errs []error
	for _, a := range arts {
		// Raw version: strict mode checks it, helm maps '+' to '_' in the tag itself.
		ref := fmt.Sprintf("%s/%s:%s", strings.TrimSuffix(base, "/"), a.meta.Name, a.meta.Version)
		_, err := client.Push(
			a.chart,
			ref,
			registry.PushOptStrictMode(true),
			registry.PushOptCreationTime(a.created.UTC().Format(time.RFC3339)),
		)
		if err != nil {
			errs = append(errs, fmt.Errorf("push %s: %w", ref, err))
		}
	}
	return errors.Join(errs...)
}
```

- [ ] **Step 4: Run, expect PASS**

Run: `go mod tidy && cd internal/chartproxy && go test -race ./...`
Expected: PASS. Если helm-клиент не может достучаться до registry через `handlerTransport`, проверить с `ClientOptDebug(true)`, какой URL он запрашивает. ggcr ждёт путь `/v2/...` на любом host.

- [ ] **Step 5: Commit**

```bash
git add -A
git commit -m "feat: serve charts via embedded read-only OCI registry and chart repo" -m "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"
```

---

### Task 6: Push to an existing registry

**Files:**
- Modify: `internal/chartproxy/push.go`
- Test: `internal/chartproxy/e2e_test.go` (добавить `TestPush`)

**Interfaces:**
- Consumes: `Artifact`, `newRegistryClient`, `pushAll` (Task 5), `newUpstreams`, `assertPatched`.
- Produces: `func Push(arts []Artifact, target string, plainHTTP bool) error`.

- [ ] **Step 1: Failing test**

```go
func TestPush(t *testing.T) {
	cfg, rc := newUpstreams(t)
	arts, err := Build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewServer(ggcr.New(ggcr.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(target.Close)
	host := strings.TrimPrefix(target.URL, "http://")

	if err := Push(arts, "oci://"+host+"/mirror", true); err != nil {
		t.Fatal(err)
	}
	res, err := rc.Pull(host + "/mirror/demo:0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	assertPatched(t, res.Chart.Data)

	if err := Push(arts, "https://"+host, true); err == nil {
		t.Error("non-oci target must fail")
	}
}
```

- [ ] **Step 2: Run, expect FAIL**

Run: `cd internal/chartproxy && go test -run TestPush ./...`
Expected: FAIL, `undefined: Push`.

- [ ] **Step 3: Implement.** В `push.go` добавить `"log/slog"` в imports и функцию:

```go
// Push uploads every artifact to target (oci://host/path). Credentials come from
// `helm registry login`, exactly like the helm CLI.
func Push(arts []Artifact, target string, plainHTTP bool) error {
	base, ok := strings.CutPrefix(target, "oci://")
	if !ok {
		return fmt.Errorf("push target %q: want oci://", target)
	}
	client, err := newRegistryClient(plainHTTP, "", "")
	if err != nil {
		return err
	}
	if err := pushAll(client, arts, base); err != nil {
		return err
	}
	slog.Info("pushed", "target", target, "charts", len(arts))
	return nil
}
```

- [ ] **Step 4: Run, expect PASS**

Run: `cd internal/chartproxy && go test -race ./...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add -A
git commit -m "feat: push patched charts to an OCI registry" -m "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"
```

---

### Task 7: CLI entry point, example config, README, smoke test

**Files:**
- Create: `cmd/helm-patch-proxy/main.go`, `example.yaml`, `README.md`

**Interfaces:**
- Consumes: `chartproxy.LoadConfig`, `chartproxy.Build`, `chartproxy.NewHandler`, `chartproxy.Push`, `Config.Listen`, `Config.TLS`.

- [ ] **Step 1: Implement** `cmd/helm-patch-proxy/main.go`

```go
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
```

- [ ] **Step 2: example.yaml** с актуальной версией podinfo:

```bash
V=$(helm show chart oci://ghcr.io/stefanprodan/charts/podinfo | awk '/^version:/{print $2}')
cat > example.yaml <<EOF
listen: :8080
charts:
  - repository: oci://ghcr.io/stefanprodan/charts
    chart: podinfo
    version: ${V}
    values:
      replicaCount: 3
EOF
```

Второй entry с HTTP-источником не нужен: он опубликовал бы дубликат `podinfo@version`. HTTP upstream покрыт в e2e.

- [ ] **Step 3: Smoke test с реальным helm v4.1.4**

```bash
go build -o helm-patch-proxy ./cmd/helm-patch-proxy
./helm-patch-proxy serve -config example.yaml &
helm show chart oci://localhost:8080/podinfo --plain-http
helm template r oci://localhost:8080/podinfo --plain-http | grep 'replicas:'                        # 3
helm template r oci://localhost:8080/podinfo --plain-http --set replicaCount=1 | grep 'replicas:'   # 1: values клиента работают
helm repo add hpp http://localhost:8080 && helm search repo hpp/
helm pull hpp/podinfo --untar -d /tmp/hpp && grep replicaCount /tmp/hpp/podinfo/values.yaml         # 3, комментарии на месте
kill %1
./helm-patch-proxy bogus; echo $?        # 2
./helm-patch-proxy push; echo $?         # 2 (-to is required)
```

Expected: как в комментариях. Если что-то не так, это баг: запустить superpowers:systematic-debugging, ослаблять проверку нельзя.

- [ ] **Step 4: README.md.** Описать: назначение (одна фраза), пример конфига (из Design), семантику values и `required`, оба режима и примеры клиента (из Design), ограничения v1 (из Design), как сделать diff:

```bash
helm pull oci://ghcr.io/stefanprodan/charts/podinfo --version 6.9.0 --untar && cd podinfo
git init -q && git add -A && git commit -qm upstream
# отредактировать файлы
git diff > ../patches/podinfo.diff
```

- [ ] **Step 5: Final checks**

```bash
go vet ./...
go test -race ./...
gofmt -l .     # вывод должен быть пустым
```

- [ ] **Step 6: Commit**

```bash
git add -A
git commit -m "feat: serve/push CLI, example config and README" -m "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"
```

---

## Verification

- `go test -race ./...` покрывает: diff (applied, new file, required fail, optional skip), values merge (комментарии, null, новые ключи), passthrough, детерминизм, config validation, fetch из HTTP repo и OCI, duplicate detection, OCI pull через клиент helm, скачивание через chart repo тем же путём, что у helm (`FindChartInRepoURL`), совпадение digest в index, 404, read-only (DELETE → 405), одинаковый manifest digest на двух «репликах», push с последующим pull.
- Ручной smoke из Task 7 Step 3 с реальным `helm` v4.1.4 и `ghcr.io/stefanprodan/charts/podinfo`.

## Self-review

- Покрытие spec: A → Task 2; C + required → Task 1; конфиг → Task 3; OCI и HTTP upstream → Task 4; serve OCI + index с правильными digest → Task 5; push → Task 6; fail-fast, exit codes, TLS, graceful shutdown → Task 7. Всё из «Вне scope» сознательно не реализуется.
- Своего tar-кода нет: чтение `archive.LoadArchiveFiles`, запись `pack` = `loader.LoadFiles` + `chartutil.Save`; все правки над `[]*archive.BufferedFile` заменяют элементы, а не мутируют их.
- Типы согласованы: `PatchSpec.data`, `transform(tgz, []PatchSpec, yaml.Node)`, `pack`, `indexOf`, `chartModTime`, `Artifact{meta, chart, digest, created}`, `sha256Hex`, `newRegistryClient(plainHTTP, user, pass, extra...)`, `ociTag` (только fetch), `pushAll(client, arts, base)`, `NewHandler`, `readOnly`, `handlerTransport`, `Push(arts, target, plainHTTP)`.
- Своего OCI-протокола нет: сервер = ggcr `registry.New()` за `readOnly`, заполнение и `push` = `registry.Client.Push` из helm.

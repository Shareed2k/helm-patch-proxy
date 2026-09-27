# helm-patch-proxy design

## Context

Нужно накладывать свои изменения на сторонние чарты (зеркало registry, securityContext, правки шаблонов) без форков. От kustomize отказались: он работает только с отрендеренным YAML, а после рендера перестают работать values клиента. Вместо него патчатся файлы внутри tgz. Решения пользователя: патчи двух видов (A: values, C: diff); `required` задаётся per-patch; отдаются только чарты из конфига; два режима, `serve` и `push`; проект `~/my_projects/helm-patch-proxy`.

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


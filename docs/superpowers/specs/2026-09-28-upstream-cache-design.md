# Кэш upstream-чартов (`cache`)

## Context

`serve` и `push` при каждом старте скачивают все чарты из upstream. Если upstream недоступен, pod не стартует. Хуже всего это при rollout после изменения конфига: pod'ы перезапускаются именно тогда. Кэш хранит **оригинальные** tgz из upstream, поэтому сборка работает без сети при любом конфиге. Патчи и values по-прежнему применяются при каждом старте.

Решения пользователя: кэшировать оригинал, а не результат; сначала кэш; хранилища `file://`, `gs://`, `s3://`; драйверы всегда в сборке (бинарник 41 → 68 MB).

## Конфиг

```yaml
cache: gs://my-bucket?prefix=helm-patch-proxy/        # ADC / Workload Identity
# cache: s3://my-bucket?region=eu-west-1&prefix=hpp/  # MinIO/R2: &endpoint=https://...&use_path_style=true
# cache: file:///var/cache/hpp?create_dir=true
```

Это URL из `gocloud.dev/blob` v0.46.0 (`blob.OpenBucket`), параметр `prefix` работает у любого драйвера. Если поле пустое, кэша нет и поведение прежнее.

## Поведение

- Ключ: `<repository без схемы>/<chart>/<version>.tgz`, например `ghcr.io/maikumori/helm-charts/gotenberg/1.24.0.tgz`.
- Сначала кэш. Если запись есть и читается через `archive.LoadArchiveFiles` (gzip CRC и структура tar ловят битые данные), она используется, а upstream не запрашивается.
- Промах: скачать из upstream и записать в кэш.
- Битая запись: warning, скачать заново и перезаписать.
- Ошибка чтения, отличная от NotFound: warning и сразу в upstream.
- Ошибка записи: warning, сборка продолжается.
- `blob.OpenBucket` не удался: сборка падает (ошибка конфигурации видна сразу).
- Устаревших записей не бывает, потому что версия неизменна. Перезалить запись можно, удалив её вручную.

## Код

- `Config.Cache string`.
- `Build(ctx, cfg)`: открывает bucket и закрывает его после сборки.
- `cache.go`: `cacheKey`, `fetchCached`.
- В `main.go`: blank imports `gocloud.dev/blob/{fileblob,gcsblob,s3blob}`; `signal.NotifyContext` создаётся в `run` и передаётся в `Build` и `serve`.

## Тесты

Кэш `file://` в `t.TempDir()`.

1. Первый `Build` наполняет кэш.
2. Upstream'ы остановлены, `Build` проходит, результат тот же.
3. Upstream выключен, values изменены, `Build` проходит и новые values применены.
4. Битая запись при живом upstream перезаписывается правильным архивом.

`newUpstreams` возвращает `stop`.

## Вне scope

TTL и ревалидация, кэш готовых tgz, отдельные build tags для драйверов, Azure.

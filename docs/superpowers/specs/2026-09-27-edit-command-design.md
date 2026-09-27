# `edit`: создание и правка патчей в своём редакторе

## Context

Сейчас патч делается руками: `helm pull --untar`, `git init`, правки, `git add -A && git diff --cached`. Команда `edit` делает то же самое сама: загружает чарт, открывает его в редакторе разработчика, после закрытия сохраняет diff и проверяет его тем же кодом, что использует прокси. Пользователи: разработчики, запуск только локально. Сети команда не слушает, авторизация не нужна.

Решения пользователя: редактор разработчика (не Web UI и не TUI); git через библиотеку, без бинарника git; без `--reject`.

## Команда

```
helm-patch-proxy edit -repo oci://ghcr.io/maikumori/helm-charts -chart gotenberg \
  -version 1.24.0 -patch examples/gotenberg/gotenberg.diff [-editor "code --wait"]
```

- `-repo`, `-chart`, `-version`, `-patch` обязательны. Без них exit 2 и usage.
- Редактор: `-editor`, иначе `$VISUAL`, иначе `$EDITOR`, иначе `vi`. Строка делится по пробелам (`strings.Fields`), кавычки не поддерживаются. Последним аргументом добавляется каталог чарта. VS Code запускается с `--wait`.
- Для OCI креды берутся из `helm registry login`, как в `serve`/`push`. Флагов для basic auth нет.

## Поток

1. `fetch` скачивает tgz (тот же код, что в прокси).
2. `archive.LoadArchiveFiles` распаковывает файлы, с лимитом и проверкой путей от helm.
3. Если файл из `-patch` существует, `applyDiff` (тот же код, что в прокси) применяет его к файлам в памяти. Если diff не ложится, команда падает до открытия редактора: «existing patch does not apply to <chart>@<version>: …». Если файла нет, работа начинается с чистого оригинала.
4. Во временный каталог `<tmp>/<chart>/` записываются **оригинальные** файлы через `os.Root`, потому что пути из архива недоверенные.
5. go-git (`v5.19.2`): `git.Init(memory.NewStorage(), osfs.New(chartDir))`, затем add all и коммит `base` с фиксированной подписью. `.git` на диске не создаётся.
6. Если на шаге 3 был применён существующий diff, файлы на диске приводятся к пропатченному состоянию: изменённые и новые перезаписываются, удалённые удаляются.
7. Запускается редактор, команда ждёт, пока он закроется.
8. add all и коммит `edit` (`AllowEmptyCommits`), затем `base.Patch(edit).String()`. Пустой результат: вывести «no changes», файл не трогать, exit 0.
9. **Сначала записать diff в `-patch`**, потом проверять:
   - `transform(оригинальный tgz, [этот diff, required])`;
   - `loader.LoadArchive`;
   - `engine.Render` с дефолтными values, `common.DefaultCapabilities()` и release name `release-name`.

   Если проверка упала: exit 1 с «patch saved to X but …». Повторный `edit` продолжит с сохранённого diff.
10. Вывод в stdout: по одной строке на файл (`+N -M`, из `Patch.Stats()`) и готовый кусок `config.yaml`.
11. Временный каталог удаляется только при успехе. Если ошибка случилась после того, как отработал редактор, путь к каталогу печатается в сообщении, чтобы правки не потерялись.

## Код

- `internal/chartproxy/edit.go`:
  - `type EditOptions struct { Chart ChartSpec; PatchFile string; Editor func(dir string) error; Out io.Writer }`;
  - `func Edit(opts EditOptions) error`;
  - `func CommandEditor(cmdline string) func(dir string) error`.
- `cmd/helm-patch-proxy/main.go`: подкоманда `edit`, у каждой команды свой `FlagSet`.
- Новая зависимость: `github.com/go-git/go-git/v5@v5.19.2` (транзитивно go-billy/v5). Нужна только для `edit`.

## Тесты

`internal/chartproxy/edit_test.go`. Upstream — HTTP repo из `newUpstreams` (demo 0.1.0), редактор — фейковая функция.

1. Новый патч: редактор удаляет файл и меняет строку. Diff записан, `transform(upstream, diff)` даёт ожидаемые файлы.
2. Повторная правка: `-patch` уже содержит `security.diff`. Редактор видит пропатченный файл и добавляет новый. Итоговый diff содержит обе правки относительно оригинала.
3. Нет изменений: файл не создан.
4. Сломанный шаблон: ошибка содержит «render», файл записан.
5. Существующий diff не ложится: ошибка, редактор не вызывался.

## Вне scope

`--reject`, Web UI/TUI, basic auth для HTTP repo в `edit`, rename/binary в diff (go-gitdiff их не поддерживает в прокси).

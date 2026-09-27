# edit command Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `helm-patch-proxy edit` загружает upstream-чарт (вместе с существующим diff), открывает его в редакторе разработчика и после закрытия записывает git diff, проверенный тем же кодом, что использует прокси.

**Architecture:** `fetch` → `archive.LoadArchiveFiles` → (`applyDiff` существующего diff) → файлы во временный каталог через `os.Root` → go-git: репозиторий в памяти, коммит оригинала → редактор → коммит правок → `DiffTreeWithOptions(..., nil)` (без rename detection) → запись diff → `transform` + `LoadArchive` + `engine.Render`.

**Tech Stack:** Go 1.27, go-git v5.19.2 (новая зависимость), Helm SDK v4.3.0, go-gitdiff v0.9.0.

**Spec:** `docs/superpowers/specs/2026-09-27-edit-command-design.md`

## Global Constraints

- Новая прямая зависимость только одна: `github.com/go-git/go-git/v5@v5.19.2`. Транзитивно появляется `github.com/go-git/go-billy/v5`, его пакет `osfs` импортируется напрямую.
- Бинарник git не используется.
- Rename detection выключен: прокси не применяет rename-diff.
- Пути из архива пишутся только через `os.Root`.
- Правки пользователя не теряются: при ошибке после редактора печатается путь к рабочему каталогу. Diff записывается до проверки.
- Ошибки оборачиваются через `%w`, stdout для результата, stderr для логов; exit codes 0/1/2.
- Коммиты заканчиваются строкой `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.

## File Structure

- Create `internal/chartproxy/edit.go`: `EditOptions`, `Edit`, `CommandEditor`, `editInGit`, `snapshot`, `writeFiles`, `syncFiles`, `checkPatch`.
- Create `internal/chartproxy/edit_test.go`.
- Modify `cmd/helm-patch-proxy/main.go`: у каждой подкоманды свой FlagSet, добавить `edit`.
- Modify `README.md`: раздел «Writing a patch».

---

### Task 1: Edit core

**Files:** Create `internal/chartproxy/edit.go`, `internal/chartproxy/edit_test.go`.

**Interfaces:**
- Consumes: `fetch(ChartSpec) ([]byte, error)`, `applyDiff`, `indexOf`, `transform`, `ChartSpec.validate`, `ChartSpec.ref`, test helpers `newUpstreams`, `mustPatch`, `fileContent`.
- Produces: `type EditOptions struct { Chart ChartSpec; PatchFile string; Editor func(dir string) error; Out io.Writer }`, `func Edit(EditOptions) error`, `func CommandEditor(cmdline string) func(dir string) error`.

- [ ] **Step 1: Failing test** `internal/chartproxy/edit_test.go`

```go
package chartproxy

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestEdit(t *testing.T) {
	cfg, _ := newUpstreams(t)
	spec := cfg.Charts[0] // HTTP repo, demo 0.1.0
	spec.Patches, spec.Values = nil, yaml.Node{}
	upstream, err := fetch(spec)
	if err != nil {
		t.Fatal(err)
	}
	// result applies the written patch the way serve does.
	result := func(t *testing.T, patchFile string) []byte {
		t.Helper()
		data, err := os.ReadFile(patchFile)
		if err != nil {
			t.Fatal(err)
		}
		out, err := transform(upstream, []PatchSpec{{File: patchFile, Required: true, data: data}}, yaml.Node{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	rewrite := func(dir, name, old, new string) error {
		p := filepath.Join(dir, name)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(p, bytes.Replace(b, []byte(old), []byte(new), 1), 0o644)
	}

	tests := []struct {
		name     string
		existing string // testdata patch copied to the patch file first
		editor   func(dir string) error
		wantErr  string
		check    func(t *testing.T, patchFile, out string)
	}{
		{
			name: "new patch",
			editor: func(dir string) error {
				if err := os.Remove(filepath.Join(dir, "charts/sub/templates/configmap.yaml")); err != nil {
					return err
				}
				return rewrite(dir, "templates/deployment.yaml", "  replicas: {{ .Values.replicas }}\n", "")
			},
			check: func(t *testing.T, patchFile, out string) {
				tgz := result(t, patchFile)
				if d, _ := fileContent(t, tgz, "templates/deployment.yaml"); strings.Contains(d, "replicas:") {
					t.Errorf("replicas not removed:\n%s", d)
				}
				if _, ok := fileContent(t, tgz, "charts/sub/templates/configmap.yaml"); ok {
					t.Error("subchart configmap not deleted")
				}
				if !strings.Contains(out, "file: "+filepath.Base(patchFile)) {
					t.Errorf("no config snippet in output:\n%s", out)
				}
			},
		},
		{
			name:     "continues from existing patch",
			existing: "security.diff",
			editor: func(dir string) error {
				b, err := os.ReadFile(filepath.Join(dir, "templates/deployment.yaml"))
				if err != nil {
					return err
				}
				if !bytes.Contains(b, []byte("readOnlyRootFilesystem")) {
					return errors.New("existing patch not applied before editing")
				}
				return os.WriteFile(filepath.Join(dir, "templates/extra.yaml"), []byte("kind: ConfigMap\n"), 0o644)
			},
			check: func(t *testing.T, patchFile, _ string) {
				tgz := result(t, patchFile)
				if d, _ := fileContent(t, tgz, "templates/deployment.yaml"); !strings.Contains(d, "readOnlyRootFilesystem") {
					t.Error("existing change lost")
				}
				if _, ok := fileContent(t, tgz, "templates/extra.yaml"); !ok {
					t.Error("new file missing")
				}
			},
		},
		{
			name: "moved file is delete plus add, not rename",
			editor: func(dir string) error {
				return os.Rename(filepath.Join(dir, "templates/deployment.yaml"), filepath.Join(dir, "templates/deploy.yaml"))
			},
			check: func(t *testing.T, patchFile, _ string) {
				tgz := result(t, patchFile)
				if _, ok := fileContent(t, tgz, "templates/deploy.yaml"); !ok {
					t.Error("moved file missing")
				}
			},
		},
		{
			name:   "no changes",
			editor: func(string) error { return nil },
			check: func(t *testing.T, patchFile, out string) {
				if _, err := os.Stat(patchFile); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("patch file written without changes: %v", err)
				}
				if !strings.Contains(out, "no changes") {
					t.Errorf("out = %q", out)
				}
			},
		},
		{
			name: "broken template is saved and reported",
			editor: func(dir string) error {
				return os.WriteFile(filepath.Join(dir, "templates/bad.yaml"), []byte("{{ .Values.x | nosuchfunc }}\n"), 0o644)
			},
			wantErr: "render",
			check: func(t *testing.T, patchFile, _ string) {
				if _, err := os.Stat(patchFile); err != nil {
					t.Errorf("patch not saved: %v", err)
				}
			},
		},
		{
			name:     "existing patch that does not apply",
			existing: "broken.diff",
			editor:   func(string) error { return errors.New("editor must not run") },
			wantErr:  "does not apply",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patchFile := filepath.Join(t.TempDir(), "demo.diff")
			if tt.existing != "" {
				if err := os.WriteFile(patchFile, mustPatch(t, tt.existing, true).data, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			err := Edit(EditOptions{Chart: spec, PatchFile: patchFile, Editor: tt.editor, Out: &out})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tt.check != nil {
				tt.check(t, patchFile, out.String())
			}
		})
	}
}
```

- [ ] **Step 2: Run, expect FAIL** `go test -run TestEdit ./internal/chartproxy/` → `undefined: Edit`.

- [ ] **Step 3: Implement** `internal/chartproxy/edit.go`

```go
package chartproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
	"go.yaml.in/yaml/v3"
	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/engine"
)

// EditOptions configures Edit.
type EditOptions struct {
	Chart     ChartSpec              // upstream chart to patch
	PatchFile string                 // diff to continue from (if it exists) and to write
	Editor    func(dir string) error // returns when the user is done editing dir
	Out       io.Writer              // summary and config snippet
}

// Edit opens the pristine upstream chart, with PatchFile applied if it exists, in an
// editor. Afterwards it writes the git diff against the pristine chart to PatchFile
// and checks it the way serve does: transform, load and render with default values.
func Edit(opts EditOptions) error {
	if err := opts.Chart.validate(); err != nil {
		return err
	}
	tgz, err := fetch(opts.Chart)
	if err != nil {
		return err
	}
	orig, err := archive.LoadArchiveFiles(bytes.NewReader(tgz))
	if err != nil {
		return fmt.Errorf("open chart archive: %w", err)
	}
	start := orig
	existing, err := os.ReadFile(opts.PatchFile)
	switch {
	case err == nil:
		if start, err = applyDiff(orig, existing); err != nil {
			return fmt.Errorf("existing patch does not apply to %s: %w", opts.Chart.ref(), err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("read patch: %w", err)
	}

	tmp, err := os.MkdirTemp("", "helm-patch-proxy-edit-*")
	if err != nil {
		return fmt.Errorf("create work dir: %w", err)
	}
	dir := filepath.Join(tmp, opts.Chart.Chart)
	diff, stats, err := editInGit(dir, orig, start, opts.Editor)
	if err != nil {
		return fmt.Errorf("%w (work dir kept: %s)", err, dir)
	}
	if len(diff) == 0 {
		fmt.Fprintln(opts.Out, "no changes, patch not written")
		return os.RemoveAll(tmp)
	}
	// Save first: whatever the check says, the edits must not be lost.
	if err := os.WriteFile(opts.PatchFile, diff, 0o644); err != nil {
		return fmt.Errorf("write patch: %w (work dir kept: %s)", err, dir)
	}
	if err := os.RemoveAll(tmp); err != nil {
		slog.Warn("remove work dir", "dir", tmp, "err", err)
	}
	if err := checkPatch(tgz, opts.PatchFile, diff); err != nil {
		return fmt.Errorf("patch saved to %s but %w", opts.PatchFile, err)
	}

	for _, s := range stats {
		fmt.Fprintf(opts.Out, "  %s +%d -%d\n", s.Name, s.Addition, s.Deletion)
	}
	c := opts.Chart
	fmt.Fprintf(opts.Out, "wrote %s\n\nconfig.yaml:\n  - repository: %s\n    chart: %s\n    version: %s\n"+
		"    patches:\n      - file: %s\n        required: true\n",
		opts.PatchFile, c.Repository, c.Chart, c.Version, filepath.Base(opts.PatchFile))
	return nil
}

// CommandEditor runs cmdline (split on spaces, e.g. "code --wait") with the chart
// directory appended, attached to the terminal.
func CommandEditor(cmdline string) func(dir string) error {
	return func(dir string) error {
		args := strings.Fields(cmdline)
		if len(args) == 0 {
			return errors.New("empty editor command")
		}
		cmd := exec.Command(args[0], append(args[1:], dir)...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return cmd.Run()
	}
}

// editInGit commits orig in dir as the base, switches dir to start, runs the editor
// and returns the diff of dir against orig. The repository lives in memory; dir only
// ever holds chart files.
func editInGit(dir string, orig, start []*archive.BufferedFile, editor func(string) error) ([]byte, object.FileStats, error) {
	if err := writeFiles(dir, orig); err != nil {
		return nil, nil, err
	}
	repo, err := git.Init(memory.NewStorage(), osfs.New(dir, osfs.WithBoundOS()))
	if err != nil {
		return nil, nil, fmt.Errorf("init repository: %w", err)
	}
	base, err := snapshot(repo)
	if err != nil {
		return nil, nil, err
	}
	if err := syncFiles(dir, orig, start); err != nil {
		return nil, nil, err
	}
	if err := editor(dir); err != nil {
		return nil, nil, fmt.Errorf("editor: %w", err)
	}
	edited, err := snapshot(repo)
	if err != nil {
		return nil, nil, err
	}
	// nil options: no rename detection, the proxy cannot apply renames.
	changes, err := object.DiffTreeWithOptions(context.Background(), base, edited, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("diff: %w", err)
	}
	patch, err := changes.Patch()
	if err != nil {
		return nil, nil, fmt.Errorf("diff: %w", err)
	}
	return []byte(patch.String()), patch.Stats(), nil
}

// snapshot stages everything (like `git add -A`) and commits it, returning the tree.
func snapshot(repo *git.Repository) (*object.Tree, error) {
	wt, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("worktree: %w", err)
	}
	if err := wt.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		return nil, fmt.Errorf("stage files: %w", err)
	}
	sig := &object.Signature{Name: "helm-patch-proxy", Email: "helm-patch-proxy@localhost", When: time.Unix(0, 0)}
	hash, err := wt.Commit("snapshot", &git.CommitOptions{Author: sig, AllowEmptyCommits: true})
	if err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	commit, err := repo.CommitObject(hash)
	if err != nil {
		return nil, fmt.Errorf("read commit: %w", err)
	}
	return commit.Tree()
}

// writeFiles writes chart files under dir. Names come from an untrusted archive, so
// writes go through os.Root, which refuses paths that escape dir.
func writeFiles(dir string, files []*archive.BufferedFile) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer root.Close()
	for _, f := range files {
		if err := root.MkdirAll(filepath.Dir(f.Name), 0o755); err != nil {
			return fmt.Errorf("write %s: %w", f.Name, err)
		}
		if err := root.WriteFile(f.Name, f.Data, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", f.Name, err)
		}
	}
	return nil
}

// syncFiles turns dir from orig into start: rewrite start, remove what start dropped.
func syncFiles(dir string, orig, start []*archive.BufferedFile) error {
	if err := writeFiles(dir, start); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer root.Close()
	for _, f := range orig {
		if indexOf(start, f.Name) >= 0 {
			continue
		}
		if err := root.Remove(f.Name); err != nil {
			return fmt.Errorf("remove %s: %w", f.Name, err)
		}
	}
	return nil
}

// checkPatch runs the diff through the same path serve uses and renders the result
// with default values, so template mistakes surface now instead of at proxy start.
func checkPatch(tgz []byte, name string, diff []byte) error {
	out, err := transform(tgz, []PatchSpec{{File: name, Required: true, data: diff}}, yaml.Node{})
	if err != nil {
		return err
	}
	ch, err := loader.LoadArchive(bytes.NewReader(out))
	if err != nil {
		return fmt.Errorf("load chart: %w", err)
	}
	opts := common.ReleaseOptions{Name: "release-name", Namespace: "default", IsInstall: true}
	vals, err := util.ToRenderValues(ch, ch.Values, opts, common.DefaultCapabilities())
	if err != nil {
		return fmt.Errorf("render values: %w", err)
	}
	if _, err := engine.Render(ch, vals); err != nil {
		return fmt.Errorf("render chart: %w", err)
	}
	return nil
}
```

- [ ] **Step 4: Run, expect PASS** `go mod tidy && go test -race ./...`. Если сигнатура Helm/go-git отличается, свериться через `go doc` и поправить вызов, логику не менять.

- [ ] **Step 5: Commit** `feat: edit command core with go-git diffs`

### Task 2: CLI, README, smoke

**Files:** Modify `cmd/helm-patch-proxy/main.go`, `README.md`.

- [ ] **Step 1: main.go.** В `run` у каждой подкоманды свой FlagSet. Для `edit` флаги: `-repo`, `-chart`, `-version`, `-patch` (обязательные, иначе exit 2) и `-editor` (по умолчанию `cmp.Or($VISUAL, $EDITOR, "vi")`). Вызов: `chartproxy.Edit(chartproxy.EditOptions{Chart: spec, PatchFile: patch, Editor: chartproxy.CommandEditor(editor), Out: os.Stdout})`. В usage добавить строку для `edit`.
- [ ] **Step 2: README.** Раздел «Writing a patch»: основной способ `edit`, ручной git-способ остаётся как альтернатива.
- [ ] **Step 3: Smoke на gotenberg 1.24.0.** В качестве `-editor` передать скрипт, который удаляет `templates/hpa.yaml` и блок `replicas`. Проверить вывод и `serve` с полученным diff через `helm template` (нет `replicas`, нет HPA). Повторный `edit` с тем же diff и редактором `true` должен дать тот же рендер. Ошибки использования должны давать exit 2.
- [ ] **Step 4:** `go vet ./... && gofmt -l . && go test -race ./...`, commit `feat: edit subcommand and docs`.

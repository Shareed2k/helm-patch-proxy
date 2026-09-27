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
	vals, err := util.ToRenderValues(ch, ch.Values, opts, common.DefaultCapabilities)
	if err != nil {
		return fmt.Errorf("render values: %w", err)
	}
	if _, err := engine.Render(ch, vals); err != nil {
		return fmt.Errorf("render chart: %w", err)
	}
	return nil
}

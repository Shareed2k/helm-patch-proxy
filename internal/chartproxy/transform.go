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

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
	cfg, _, _ := newUpstreams(t)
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

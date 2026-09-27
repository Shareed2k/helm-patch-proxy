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
		gone     string // file that must no longer exist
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
			name:     "subchart diff applied",
			patches:  []PatchSpec{mustPatch(t, "subchart.diff", true)},
			wantFile: "charts/sub/templates/configmap.yaml",
			want:     "mode: patched",
		},
		{
			name:     "file deleted",
			patches:  []PatchSpec{mustPatch(t, "delete-file.diff", true)},
			wantFile: "templates/deployment.yaml",
			want:     "kind: Deployment",
			gone:     "charts/sub/templates/configmap.yaml",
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
			if _, ok := fileContent(t, out, tt.gone); tt.gone != "" && ok {
				t.Errorf("%s still present", tt.gone)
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

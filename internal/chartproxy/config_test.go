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

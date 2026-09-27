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

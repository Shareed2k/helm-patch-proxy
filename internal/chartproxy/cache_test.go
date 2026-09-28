package chartproxy

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
	"gocloud.dev/blob"
	_ "gocloud.dev/blob/fileblob"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
)

func TestBuildCache(t *testing.T) {
	cfg, _, stop := newUpstreams(t)
	cfg.Cache = "file://" + filepath.ToSlash(t.TempDir())

	online, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	stop() // upstream outage from here on
	offline, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatalf("build from cache: %v", err)
	}
	for i := range online {
		if !bytes.Equal(offline[i].chart, online[i].chart) {
			t.Errorf("%s: cached build differs from online build", online[i].meta.Version)
		}
	}

	// A config change (the usual reason for a restart) must not need upstream.
	var values yaml.Node
	if err := yaml.Unmarshal([]byte("replicas: 5\n"), &values); err != nil {
		t.Fatal(err)
	}
	cfg.Charts[1].Values = *values.Content[0]
	changed, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatalf("build with new values from cache: %v", err)
	}
	if v, _ := fileContent(t, changed[1].chart, "values.yaml"); !strings.Contains(v, "replicas: 5") {
		t.Errorf("new values not applied:\n%s", v)
	}
	assertPatched(t, changed[1].chart)
}

func TestBuildCacheReplacesCorruptEntry(t *testing.T) {
	cfg, _, _ := newUpstreams(t)
	cfg.Cache = "file://" + filepath.ToSlash(t.TempDir())
	bucket, err := blob.OpenBucket(t.Context(), cfg.Cache)
	if err != nil {
		t.Fatal(err)
	}
	defer bucket.Close()
	key := cacheKey(cfg.Charts[0])
	if err := bucket.WriteAll(t.Context(), key, []byte("not a chart"), nil); err != nil {
		t.Fatal(err)
	}

	if _, err := Build(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	b, err := bucket.ReadAll(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archive.LoadArchiveFiles(bytes.NewReader(b)); err != nil {
		t.Errorf("corrupt cache entry was not replaced: %v", err)
	}
}

func TestCacheURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, in, want string
	}{
		{name: "file gets temp files next to target", in: "file:///cache?create_dir=true", want: "file:///cache?create_dir=true&no_tmp_dir=true"},
		{name: "explicit no_tmp_dir kept", in: "file:///cache?no_tmp_dir=", want: "file:///cache?no_tmp_dir="},
		{name: "cloud untouched", in: "gs://bucket?prefix=hpp/", want: "gs://bucket?prefix=hpp/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := cacheURL(tt.in)
			if err != nil || got != tt.want {
				t.Errorf("cacheURL(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
			}
		})
	}
}

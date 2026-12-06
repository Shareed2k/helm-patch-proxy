package chartproxy

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ggcr "github.com/google/go-containerregistry/pkg/registry"
	"go.yaml.in/yaml/v3"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/registry"
	repo "helm.sh/helm/v4/pkg/repo/v1"
	k8syaml "sigs.k8s.io/yaml"
)

// newUpstreams starts an HTTP chart repo serving demo 0.1.0 and an OCI registry
// holding demo 0.2.0, and returns a config patching both plus a func that stops
// both upstreams (to simulate an outage).
func newUpstreams(t *testing.T) (Config, *registry.Client, func()) {
	t.Helper()
	t.Setenv("HELM_CONFIG_HOME", t.TempDir()) // hermetic registry credentials

	v1 := demoTGZ(t, "0.1.0")
	idx := repo.NewIndexFile()
	md := &chart.Metadata{APIVersion: "v2", Name: "demo", Version: "0.1.0"}
	if err := idx.MustAdd(md, "demo-0.1.0.tgz", "", sha256Hex(v1)); err != nil {
		t.Fatal(err)
	}
	idxYAML, err := k8syaml.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	httpUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			_, _ = w.Write(idxYAML)
		case "/demo-0.1.0.tgz":
			_, _ = w.Write(v1)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(httpUp.Close)

	ociUp := httptest.NewServer(ggcr.New(ggcr.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(ociUp.Close)
	ociHost := strings.TrimPrefix(ociUp.URL, "http://")
	rc, err := newRegistryClient(true, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rc.Push(demoTGZ(t, "0.2.0"), ociHost+"/charts/demo:0.2.0", registry.PushOptStrictMode(true)); err != nil {
		t.Fatal(err)
	}

	var values yaml.Node
	if err := yaml.Unmarshal([]byte("image:\n  registry: mirror.local\n"), &values); err != nil {
		t.Fatal(err)
	}
	security := mustPatch(t, "security.diff", true)
	return Config{Charts: []ChartSpec{
		{Repository: httpUp.URL, Chart: "demo", Version: "0.1.0", Patches: []PatchSpec{security}, Values: *values.Content[0]},
		{Repository: "oci://" + ociHost + "/charts", Chart: "demo", Version: "0.2.0", PlainHTTP: true, Patches: []PatchSpec{security}},
	}}, rc, func() { httpUp.Close(); ociUp.Close() }
}

func assertPatched(t *testing.T, tgz []byte) {
	t.Helper()
	got, _ := fileContent(t, tgz, "templates/deployment.yaml")
	if !strings.Contains(got, "readOnlyRootFilesystem: true") {
		t.Errorf("deployment.yaml not patched:\n%s", got)
	}
}

func TestBuild(t *testing.T) {
	cfg, _, _ := newUpstreams(t)
	arts, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 2 {
		t.Fatalf("got %d artifacts, want 2", len(arts))
	}
	for _, a := range arts {
		assertPatched(t, a.chart)
	}
	if v, _ := fileContent(t, arts[0].chart, "values.yaml"); !strings.Contains(v, "registry: mirror.local") {
		t.Errorf("values not merged:\n%s", v)
	}

	again, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := range arts {
		if !bytes.Equal(again[i].chart, arts[i].chart) || !again[i].created.Equal(arts[i].created) {
			t.Errorf("build of %s is not deterministic", arts[i].meta.Version)
		}
	}

	cfg.Charts = append(cfg.Charts, cfg.Charts[0])
	if _, err := Build(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("err = %v, want duplicate", err)
	}
}

func TestServe(t *testing.T) {
	cfg, rc, _ := newUpstreams(t)
	arts, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(arts)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(h)
	t.Cleanup(proxy.Close)
	proxyHost := strings.TrimPrefix(proxy.URL, "http://")

	t.Run("oci pull", func(t *testing.T) {
		res, err := rc.Pull(proxyHost + "/demo:0.2.0")
		if err != nil {
			t.Fatal(err)
		}
		assertPatched(t, res.Chart.Data)
	})

	t.Run("chart repo download matches index digest", func(t *testing.T) {
		getters := getter.Providers{{Schemes: []string{"http"}, New: getter.NewHTTPGetter}}
		u, err := repo.FindChartInRepoURL(proxy.URL, "demo", getters, repo.WithChartVersion("0.1.0"))
		if err != nil {
			t.Fatal(err)
		}
		g, err := getter.NewHTTPGetter()
		if err != nil {
			t.Fatal(err)
		}
		buf, err := g.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		assertPatched(t, buf.Bytes())

		resp, err := http.Get(proxy.URL + "/index.yaml")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var idx repo.IndexFile
		if err := k8syaml.Unmarshal(body, &idx); err != nil {
			t.Fatal(err)
		}
		cv, err := idx.Get("demo", "0.1.0")
		if err != nil {
			t.Fatal(err)
		}
		// helm's content cache is keyed by this digest: a mismatch serves stale upstream bytes.
		if cv.Digest != sha256Hex(buf.Bytes()) {
			t.Errorf("index digest %s does not match served chart", cv.Digest)
		}
	})

	t.Run("unknown manifest", func(t *testing.T) {
		resp, err := http.Get(proxy.URL + "/v2/demo/manifests/9.9.9")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("status = %d, want 404", resp.StatusCode)
		}
	})

	t.Run("registry is read-only", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodDelete, proxy.URL+"/v2/demo/manifests/0.2.0", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("DELETE status = %d, want 405", resp.StatusCode)
		}
	})

	t.Run("replicas serve identical digests", func(t *testing.T) {
		h2, err := NewHandler(arts)
		if err != nil {
			t.Fatal(err)
		}
		replica := httptest.NewServer(h2)
		t.Cleanup(replica.Close)
		d1, err := rc.Resolve(proxyHost + "/demo:0.2.0")
		if err != nil {
			t.Fatal(err)
		}
		d2, err := rc.Resolve(strings.TrimPrefix(replica.URL, "http://") + "/demo:0.2.0")
		if err != nil {
			t.Fatal(err)
		}
		if d1.Digest != d2.Digest {
			t.Errorf("manifest digest differs between replicas: %s vs %s", d1.Digest, d2.Digest)
		}
	})
}

func TestPush(t *testing.T) {
	cfg, rc, _ := newUpstreams(t)
	arts, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewServer(ggcr.New(ggcr.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(target.Close)
	host := strings.TrimPrefix(target.URL, "http://")

	if err := Push(arts, "oci://"+host+"/mirror", true); err != nil {
		t.Fatal(err)
	}
	res, err := rc.Pull(host + "/mirror/demo:0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	assertPatched(t, res.Chart.Data)

	if err := Push(arts, "https://"+host, true); err == nil {
		t.Error("non-oci target must fail")
	}
}

package chartproxy

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"time"

	ggcr "github.com/google/go-containerregistry/pkg/registry"
	"helm.sh/helm/v4/pkg/registry"
	repo "helm.sh/helm/v4/pkg/repo/v1"
	k8syaml "sigs.k8s.io/yaml"
)

// internalHost only names the in-process registry; no socket is opened for it.
const internalHost = "helm-patch-proxy.internal"

// NewHandler serves the artifacts read-only as an OCI registry (/v2/, go-containerregistry)
// and as a classic chart repository (/index.yaml, /charts/).
func NewHandler(arts []Artifact) (http.Handler, error) {
	reg := ggcr.New(ggcr.Logger(log.New(io.Discard, "", 0)))
	// Fill the registry with helm's own push code, delivered straight to the handler.
	client, err := newRegistryClient(true, "", "",
		registry.ClientOptHTTPClient(&http.Client{Transport: handlerTransport{reg}}),
	)
	if err != nil {
		return nil, err
	}
	if err := pushAll(client, arts, internalHost); err != nil {
		return nil, fmt.Errorf("fill registry: %w", err)
	}

	files := map[string]*Artifact{}
	idx := repo.NewIndexFile()
	for i := range arts {
		a := &arts[i]
		file := fmt.Sprintf("%s-%s.tgz", a.meta.Name, a.meta.Version)
		files[file] = a
		// Bare hex like `helm repo index`; helm's content cache is keyed by it.
		if err := idx.MustAdd(a.meta, "charts/"+file, "", a.digest); err != nil {
			return nil, fmt.Errorf("index %s: %w", file, err)
		}
	}
	idx.SortEntries()
	index, err := k8syaml.Marshal(idx)
	if err != nil {
		return nil, fmt.Errorf("encode index.yaml: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/v2/", readOnly(reg))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		serveBytes(w, r, "text/plain", []byte("ok\n"))
	})
	mux.HandleFunc("GET /index.yaml", func(w http.ResponseWriter, r *http.Request) {
		serveBytes(w, r, "application/x-yaml", index)
	})
	mux.HandleFunc("GET /charts/{file}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := files[r.PathValue("file")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		serveBytes(w, r, "application/gzip", a.chart)
	})
	return mux, nil
}

// readOnly exposes pulls only: ggcr's registry also implements push and delete.
func readOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "read-only registry", http.StatusMethodNotAllowed)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// handlerTransport delivers client requests straight to an http.Handler, no socket.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	if r.Body != nil {
		r.Body.Close() // RoundTripper contract; the handler already drained it
	}
	resp := rec.Result()
	resp.Request = r // lets clients resolve relative Location headers, as http.Transport does
	return resp, nil
}

// serveBytes handles HEAD, Range and Content-Length for static content.
func serveBytes(w http.ResponseWriter, r *http.Request, contentType string, b []byte) {
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

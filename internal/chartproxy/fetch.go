package chartproxy

import (
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/registry"
	repo "helm.sh/helm/v4/pkg/repo/v1"
)

const fetchTimeout = 2 * time.Minute

// fetch downloads the upstream chart archive the same way helm does.
func fetch(c ChartSpec) ([]byte, error) {
	if base, ok := strings.CutPrefix(c.Repository, "oci://"); ok {
		return fetchOCI(c, base)
	}
	return fetchHTTP(c)
}

func fetchOCI(c ChartSpec, base string) ([]byte, error) {
	client, err := newRegistryClient(c.PlainHTTP, c.Username, c.Password)
	if err != nil {
		return nil, err
	}
	ref := fmt.Sprintf("%s/%s:%s", strings.TrimSuffix(base, "/"), c.Chart, ociTag(c.Version))
	res, err := client.Pull(ref)
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", ref, err)
	}
	return res.Chart.Data, nil
}

// newRegistryClient falls back to `helm registry login` credentials when username is empty.
func newRegistryClient(plainHTTP bool, username, password string, extra ...registry.ClientOption) (*registry.Client, error) {
	opts := append([]registry.ClientOption{registry.ClientOptWriter(io.Discard)}, extra...)
	if plainHTTP {
		opts = append(opts, registry.ClientOptPlainHTTP())
	}
	if username != "" {
		opts = append(opts, registry.ClientOptBasicAuth(username, password))
	}
	client, err := registry.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("create registry client: %w", err)
	}
	return client, nil
}

// ociTag applies helm's convention: '+' is not allowed in OCI tags.
func ociTag(version string) string {
	return strings.ReplaceAll(version, "+", "_")
}

func fetchHTTP(c ChartSpec) ([]byte, error) {
	getters := getter.Providers{{Schemes: []string{"http", "https"}, New: getter.NewHTTPGetter}}
	chartURL, err := repo.FindChartInRepoURL(
		c.Repository,
		c.Chart,
		getters,
		repo.WithChartVersion(c.Version),
		repo.WithUsernamePassword(c.Username, c.Password),
	)
	if err != nil {
		return nil, fmt.Errorf("find %s in %s: %w", c.Chart, c.Repository, err)
	}
	opts := []getter.Option{getter.WithTimeout(fetchTimeout)}
	// Like helm: repo credentials go only to the repo's own host.
	if c.Username != "" && sameHost(c.Repository, chartURL) {
		opts = append(opts, getter.WithBasicAuth(c.Username, c.Password))
	}
	g, err := getter.NewHTTPGetter(opts...)
	if err != nil {
		return nil, fmt.Errorf("create http getter: %w", err)
	}
	buf, err := g.Get(chartURL)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", chartURL, err)
	}
	return buf.Bytes(), nil
}

func sameHost(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	return errA == nil && errB == nil && ua.Host == ub.Host
}

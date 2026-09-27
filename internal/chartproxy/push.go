package chartproxy

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"helm.sh/helm/v4/pkg/registry"
)

// pushAll uploads artifacts under base (host[/path]) with helm's push. Pinning the
// "created" annotation to Chart.yaml's mtime gives every replica the same digests.
func pushAll(client *registry.Client, arts []Artifact, base string) error {
	var errs []error
	for _, a := range arts {
		// Raw version: strict mode checks it, helm maps '+' to '_' in the tag itself.
		ref := fmt.Sprintf("%s/%s:%s", strings.TrimSuffix(base, "/"), a.meta.Name, a.meta.Version)
		_, err := client.Push(
			a.chart,
			ref,
			registry.PushOptStrictMode(true),
			registry.PushOptCreationTime(a.created.UTC().Format(time.RFC3339)),
		)
		if err != nil {
			errs = append(errs, fmt.Errorf("push %s: %w", ref, err))
		}
	}
	return errors.Join(errs...)
}

// Push uploads every artifact to target (oci://host/path). Credentials come from
// `helm registry login`, exactly like the helm CLI.
func Push(arts []Artifact, target string, plainHTTP bool) error {
	base, ok := strings.CutPrefix(target, "oci://")
	if !ok {
		return fmt.Errorf("push target %q: want oci://", target)
	}
	client, err := newRegistryClient(plainHTTP, "", "")
	if err != nil {
		return err
	}
	if err := pushAll(client, arts, base); err != nil {
		return err
	}
	slog.Info("pushed", "target", target, "charts", len(arts))
	return nil
}

# helm-patch-proxy

A registry of patched Helm charts. You list upstream charts, versions and patches in a config file; `helm-patch-proxy` fetches them, applies the patches and publishes the result. Clients use plain `helm` and never know the chart was changed. Templates are not rendered, so client values keep working.

Runnable examples: [`examples/podinfo`](examples/podinfo) (one diff and one values change) and [`examples/gotenberg`](examples/gotenberg) (removes `replicas` from the Deployment and deletes the HPA template).

## Config

```yaml
listen: :8080
tls: {certFile: "", keyFile: ""}          # optional
cache: gs://my-bucket?prefix=helm-patch-proxy/   # optional, see "Cache" below
charts:
  - repository: oci://ghcr.io/stefanprodan/charts   # or https://... (classic chart repo)
    chart: podinfo
    version: 6.15.0
    username: ${REG_USER}                 # optional; ${ENV} is expanded in username/password only
    password: ${REG_PASS}
    plainHTTP: false
    patches:                              # applied first, against the pristine upstream files
      - file: patches/podinfo.diff        # relative to this config file
        required: true                    # false: skip with a warning when it does not apply
    values:                               # then merged into the chart's default values.yaml
      replicaCount: 3
```

- `values` are merged like Helm merges values: maps recurse, anything else replaces, `null` deletes the key, lists are replaced whole. Comments in `values.yaml` are kept. Client `-f`/`--set` values still override these defaults.
- A chart without `patches` and `values` is served byte-for-byte as upstream.
- Everything is built at startup. Any failure (upstream error, a `required` patch that does not apply, an invalid chart, a duplicate name@version) stops the process with exit code 1 and lists every broken chart. Restart to apply a new config.

## Argo CD

Tested with Argo CD v3.5.3 (bundles helm 4.2.1): charts from the proxy sync like any other Helm chart, both over OCI and as a classic chart repository, and `valuesObject`/`values` from the Application are applied on top of the patched defaults.

OCI (`repoURL` has no `oci://`; `insecureOCIForceHttp` only while the proxy serves plain HTTP):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: helm-patch-proxy-oci
  namespace: argocd
  labels: {argocd.argoproj.io/secret-type: repository}
stringData:
  name: helm-patch-proxy-oci
  type: helm
  url: helm-patch-proxy.hpp.svc.cluster.local:8080
  enableOCI: "true"
  insecureOCIForceHttp: "true"
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: gotenberg, namespace: argocd}
spec:
  project: default
  source:
    repoURL: helm-patch-proxy.hpp.svc.cluster.local:8080
    chart: gotenberg
    targetRevision: 1.24.0          # ranges like 1.24.* work too
  destination: {server: https://kubernetes.default.svc, namespace: gotenberg}
```

Classic chart repository: a secret with `type: helm` and `url: http://helm-patch-proxy.hpp.svc.cluster.local:8080`, and the same `url` as `repoURL`.

A chart in git that depends on a patched chart works the same way (tested with a wrapper chart whose `charts/*.tgz` is git-ignored): Argo CD runs `helm dependency build`, which pulls the dependency from the proxy.

```yaml
# Chart.yaml in git
dependencies:
- name: gotenberg
  version: 1.25.0
  repository: oci://helm-patch-proxy.hpp.svc.cluster.local:8080
```

- Regenerate `Chart.lock` after changing `repository` (`helm dependency update --plain-http` against the proxy), otherwise `helm dependency build` rejects the out-of-sync lock.
- Keep `charts/*.tgz` out of git. A committed tgz is used as is and the proxy is never asked.
- Add the OCI repository secret above for the proxy. With `insecureOCIForceHttp` Argo CD runs the whole `helm dependency build` with `--plain-http`, so a chart that also depends on an HTTPS registry breaks; put TLS in front of the proxy in that case and drop the flag.

Argo CD caches a downloaded chart (and a chart built from git with its dependencies) per version. After you change a patch or `values` for a version Argo CD already rendered, **hard refresh** the Application (UI "Hard Refresh", `argocd app get NAME --hard-refresh`, or annotation `argocd.argoproj.io/refresh=hard`): that drops the cached chart and pulls the new one. A normal refresh keeps serving the old render.

## Cache

With `cache` set, the pristine upstream archives are kept in local or cloud storage, so `serve` and `push` start even when upstream is down, including right after you changed patches or values (patches are applied on every start, only the upstream download is cached).

```yaml
cache: file:///var/cache/hpp?create_dir=true                  # local disk
cache: gs://my-bucket?prefix=helm-patch-proxy/                # GCS: Application Default Credentials / Workload Identity
cache: s3://my-bucket?region=eu-west-1&prefix=hpp/            # S3: standard AWS credential chain / IRSA
cache: s3://my-bucket?endpoint=https://minio:9000&use_path_style=true   # MinIO, R2 and other S3-compatible stores
```

URLs are [gocloud.dev/blob](https://gocloud.dev/howto/blob/) URLs; `prefix` works for every backend.

- Cache first: an entry is keyed `<repository without scheme>/<chart>/<version>.tgz` and, once present, upstream is not asked again. A chart version is immutable, so entries never go stale; if upstream re-publishes a version you actually want, delete the entry.
- A corrupt entry is re-downloaded and replaced. An unreadable or unwritable cache only logs a warning while upstream is reachable. An invalid `cache` URL stops the start.
- `file://` in a container: mount a volume writable by uid 65532 (for example a PVC). Temp files are written next to the target, because `/tmp` is usually a different mount and a rename cannot cross mounts.
- With several replicas prefer a bucket: every pod then shares one cache.

## Modes

```bash
helm-patch-proxy serve -config config.yaml
helm-patch-proxy push -config config.yaml -to oci://harbor.example.com/charts
helm-patch-proxy check -config config.yaml
helm-patch-proxy edit -repo oci://... -chart NAME -version X.Y.Z -patch file.diff
helm-patch-proxy version
```

`serve` exposes an OCI registry under `/v2/` (go-containerregistry, read-only: anything but GET/HEAD gets 405), a classic chart repository (`/index.yaml`, `/charts/*.tgz`) and `/healthz`. Digests are deterministic, so several replicas behind a load balancer serve identical content.

`push` publishes the same charts to an existing OCI registry. Credentials come from `helm registry login`; add `-plain-http` for a plain-HTTP registry.

`check` builds every chart like `serve` and `push` do, then exits: 0 when all of them built, 1 with the list of broken charts otherwise. Nothing is served or pushed, so it fits a CI check on pull requests.

`version` prints the build version: the release tag for release binaries and images, the module version for `go install ...@vX.Y.Z`.

Clients:

```bash
helm install web oci://proxy:8080/podinfo --version 6.15.0
helm repo add patched http://proxy:8080 && helm install web patched/podinfo
```

```yaml
# Chart.yaml of a parent chart
dependencies:
  - name: podinfo
    version: 6.15.0
    repository: oci://proxy:8080
```

## Container

```bash
docker build -t helm-patch-proxy .   # add --build-arg VERSION=1.2.3 to stamp a version (default: dev)
docker run -p 8080:8080 --read-only --tmpfs /tmp \
  -v "$PWD/config.yaml:/etc/helm-patch-proxy/config.yaml:ro" helm-patch-proxy
```

The image is `distroless/static-debian13:nonroot` (uid 65532) and runs `serve -config /etc/helm-patch-proxy/config.yaml` by default. Mount the config and its patch files together in `/etc/helm-patch-proxy/`, because patch paths are relative to the config. In Kubernetes:

- `/tmp` must be writable (helm repackages charts there): with `readOnlyRootFilesystem: true`, mount an `emptyDir` at `/tmp`.
- Upstream credentials: pass them as env vars from a Secret and reference them as `${VAR}` in `username`/`password`.
- `push` credentials: mount a `helm registry login` credentials file at `/home/nonroot/.config/helm/registry/config.json`.
- Probes: `GET /healthz`. The pod only starts listening after every chart is built, so a broken config never becomes ready.

## Writing a patch

`edit` downloads the pristine chart, opens it in your editor and, when the editor exits, writes the diff and checks it with the same code `serve` uses (apply, load, render with default values):

```bash
helm-patch-proxy edit -repo oci://ghcr.io/maikumori/helm-charts -chart gotenberg -version 1.24.0 \
  -patch examples/gotenberg/gotenberg.diff -editor "code --wait"
```

- If the patch file already exists it is applied first, so running `edit` again continues where you left off. Only the diff against the pristine chart is ever written.
- The editor comes from `-editor`, then `$VISUAL`, then `$EDITOR`, then `vi`; the chart directory is appended as the last argument. GUI editors need their wait flag (`code --wait`, `subl -w`).
- No `git` binary is needed: the baseline lives in an in-memory repository (go-git), the temp directory holds only chart files.
- The diff is saved before it is checked. If the check fails (for example a template no longer renders), fix it with another `edit` run.
- Moving a file is recorded as delete plus add, which the proxy can apply.
- When you bump the chart version, run `edit` with the new `-version`: if the old diff no longer applies you get an error before the editor opens, and you redo the change on the new version.

Without `edit`, the same diff can be made by hand:

```bash
helm pull oci://ghcr.io/stefanprodan/charts/podinfo --version 6.15.0 --untar && cd podinfo
git init -q && git add -A && git commit -qm upstream
# edit, add or delete files
git add -A && git diff --cached > ../patches/podinfo.diff
```

Paths in the diff are relative to the chart root. Subcharts are directories in packaged charts, so a subchart template is patched with its path, e.g. `charts/grafana/templates/service.yaml`. For subchart values you don't need a diff at all: set them under the subchart's key in `values` (e.g. `grafana: {image: {registry: mirror.local}}`). New and deleted files are supported; renames, copies and binary diffs are not.

## Limitations

- `helm install --verify` does not work for patched charts: the provenance signature no longer matches.
- A subchart shipped as a nested `charts/*.tgz` cannot be diffed. `helm package` never produces that layout, so it only shows up in archives built by hand.
- Comments in the `Chart.yaml` of a patched chart are lost, because helm rewrites that file from the chart metadata.
- No client authentication. Put the service behind an ingress or network policy.

# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

k8sbot is a ConfigHub bot (Go, single binary, `package main` at the repo root). It claims a ConfigHub Channel as a service account, and on each `release.published` event forces the GitOps controller to sync immediately. It also watches the controller's resources and writes each Release's `LiveStatus` back to ConfigHub, and (when `CONFIGHUB_TARGET` is set) stores cluster facts on the Target at startup. Three controllers are supported, chosen by `GITOPS_CONTROLLER`: `argocd` (default), `sveltos`, `flux`. README.md is the authoritative behavioral spec — keep it in sync with code changes. Observing is specified in `docs/observing.md`, which the README outlines: a change to the observer updates both.

## Commands

```sh
go build ./...
go vet ./...
go test ./...
go test -run TestResolveAppNames .          # single test in the root package
go test -run TestRepoURLs ./flux            # single test in a backend package
go run . --print-subscriptions               # Channel subscriptions JSON
go run . --print-commands                    # Channel commands JSON
go run . docgen env                          # env vars as JSON Schema
docker build -t ghcr.io/confighub/k8sbot:dev .
```

Scripts (run from repo root):
- `scripts/test-package.sh` — renders/validates the installer package in `manifests/package` (needs `installer` ≥0.3.0 and `yq`); it also checks each controller's Deployment env against its plain manifest. CI runs it.
- `scripts/set-version.sh vX.Y.Z` — bumps the image tag in all three manifests and the package; `--check` verifies. Release = run this, merge, then push the `vX.Y.Z` tag (`release.yml` fails otherwise).
- `scripts/gen-third-party-licenses.sh` — regenerate and commit `THIRD_PARTY_LICENSES.txt` after any dependency change; CI fails if stale or if a copyleft dep is linked.
- `scripts/verify-no-personal-names.sh` — CI check. Prose says "the team"/"a colleague" or an issue number, never a person's name; use `$HOME` and `user@example.com` in examples.

## Architecture

`main.go` runs five things under one errgroup sharing one `cubapi.Client` (authenticated by signing an assertion with the private JWK):
1. **Channel listener** (`events.go`) → `makeEventHandler` resolves an event's Space slug to controller object names and calls `Syncer.Sync` on each. Resolution: `ARGO_APP` if set (Argo only), otherwise every object whose OCI source URL ends in `/space/<slug>` (from `Syncer.RepoURLs`) plus the object named `<slug>`. The same listener handles the `gitops.sync` command (`commands.go`): `syncOnDemand` syncs one named object, or a Space's objects through the same resolution. The handler is always registered; runs arrive only on a Channel that declares the command (`--print-commands`), which k8sbot never writes itself, since its service account holds only Claim.
2. **Live-status reporter** (`reporter*.go`) — best-effort; failure to build it only warns.
3. **Cluster facts** (`facts.go`) — once at startup, best-effort.
4. **Metrics server** (`metrics.go`) — best-effort. Counters are OpenTelemetry instruments in the package-level `meters` (an atomic pointer, no-op until `setupMetrics` installs real ones), served at `/metrics` through the OTel Prometheus exporter on a private registry. The README's metric names and labels are what dashboards depend on; `TestPrometheusExposition` pins them. Every series is created at zero, and `target_info` is off so undeclared `OTEL_*` variables can't reach the output.
5. **Observer** (`observe.go`, `observe_project.go`) — only when `OBSERVE_CONFIG_FILE` is set (it requires `CONFIGHUB_TARGET`); best-effort. A refresh loop (every minute, and on `Kick` after each Channel event) reads the observe file again (the Space to write to, and one rule per resource type: paths in ConfigHub's path syntax, resolved with the SDK's `yamlkit.ResolveAssociativePaths`, and optional `where` and `whereData` filters, which ConfigHub evaluates) and, per rule, lists the Units released to the Target that hold the rule's type and match its filters; it reconciles one name-scoped informer per resource they declare. A single worker projects a changed object to the selected paths (`projectObserved`: lists keep only the selected elements, conditions are ordered by type with their timestamps dropped) and writes it, unless only quantities moved within the rule's tolerance and its maxAge has not passed, to its own AppConfig/YAML Unit in the observed Space, with a `configHub` section (`withObservedSchema`: schema `<apiVersion>/<kind>/status`, name `<namespace>/<name>`) so ConfigHub names its resource without it matching the declaring Unit's type when the bytes differ from the last write. ConfigHub is reached through the `observeHub` interface, which the tests fake. The package's optional `observe` component carries the file (a ConfigMap that ConfigHub takes for an AppConfig/YAML Unit), its mount and the `k8sbot-observe` ClusterRole; a rule for a new type needs the ClusterRole rule with it.

Two seams carry the controller switch:
- **`Syncer` interface** (`syncer.go`), implemented in subpackages `kube/` (Argo CD: patch `argocd.argoproj.io/refresh`), `sveltos/` (patch `profile.projectsveltos.io/redeploy` with a timestamp), `flux/` (patch `reconcile.fluxcd.io/requestedAt` with a timestamp). All go through the Kubernetes dynamic client; `kube.NewDynamicClient`/`kube.RestConfig` are shared (in-cluster or kubeconfig).
- **`statusReporter` interface** (`reporter.go`, `newReporter`). Each is an informer + workqueue with a single worker goroutine (so its caches need no locks), embedding the shared `liveStatusWriter` (merge-patches `LiveStatus` onto a Release).
  - Argo (`reporter.go`) and Flux (`reporter_flux.go`) map controller state to a Release by **ManifestDigest** via the shared `releaseLookup`.
  - Sveltos (`reporter_sveltos.go`) can't — Sveltos records no digest — so it reads `HealthCheckReport`s, decodes each collected object's `confighub.com/origin` annotation (Space/Unit/Revision), and finds the newest published Release whose Tag covers every observed Unit revision.
  - Status normalization from controller vocab to ConfigHub's lives in `projectStatus` (Argo), `livestatus_sveltos.go`, and `livestatus_flux.go`.
  - Writes are deduplicated (Argo/Sveltos against the last projection in memory; Flux against the status already in ConfigHub) so idle objects and restarts produce no writes.

## Configuration coupling

Env vars are declared once in `envVars` (`config.go`) with `env`/`json`/`default`/`enum`/`description` tags; `loadConfig` applies defaults itself (an empty var equals unset). Adding or changing a variable requires updating, together:
- The `env` list in the relevant `manifests/{k8sbot,flux/k8sbot,sveltos/k8sbot}.yaml` (each lists **every** supported variable) and, for a variable they set, the package's `bases/default/deployment.yaml` or the env patch in `components/<controller>/kustomization.yaml` (`test-package.sh` compares them).
- The README configuration table.

Removed variables go in `retiredEnv` (warned about, not silently ignored).

## Manifests

`manifests/k8sbot.yaml` (Argo CD), `manifests/flux/k8sbot.yaml`, `manifests/sveltos/k8sbot.yaml` are copied into the image at `/manifests/{argocd,flux,sveltos}.yaml` (last layer, read by `cub cluster attach`). They pin a release tag (never `latest`) and leave `CONFIGHUB_CHANNEL`/`CONFIGHUB_TARGET` as `confighubplaceholder`. The `k8sbot-secrets` Secret is deliberately never part of any manifest. RBAC is least privilege: each controller's Role or ClusterRole grants exactly the resources and verbs its `Syncer` and reporter call, and `k8sbot-read` only the calls cluster facts (`k8sutil/collect`) make: cluster-scoped `list`s (ClusterRole), and `get` on the `amazon-vpc-cni` ConfigMap in `kube-system` (Role). A new Kubernetes call needs its grant in the plain manifest and the package together. `manifests/package` is the installer package (base + one component per controller).

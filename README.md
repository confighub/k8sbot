# k8sbot

A ConfigHub bot that syncs Argo CD applications, Sveltos profiles, or Flux OCI sources.

k8sbot was called argobot until v0.2.0, when it drove only Argo CD. The old image `ghcr.io/confighub/argobot` and bundle `ghcr.io/confighub/configs/argobot` stay published but get no new releases.

k8sbot listens on a ConfigHub Channel that subscribes to ConfigHub's event log. When ConfigHub records that a Release was published, k8sbot triggers a sync of the corresponding Argo CD Application (or, with `GITOPS_CONTROLLER=sveltos`, a redeploy of the Sveltos profile, see [Sveltos](#sveltos); or with `GITOPS_CONTROLLER=flux`, a reconciliation of the Flux OCIRepository, see [Flux](#flux)), so the change takes effect immediately instead of waiting for the controller's next reconciliation.

This is a "bot" in the sense ConfigHub's Channels give the word: a process that claims a mailbox ConfigHub holds for it and authenticates as a service account.

## How it works

k8sbot claims a ConfigHub Channel and polls it:

- The Channel is created out of band with `cub channel create`, in the Space of the cluster k8sbot serves, and subscribes to the `release.published` event type. What the Channel subscribes to is its scope: by default every Space and Target, narrowed on the Channel (a `SpaceID` or `TargetID` on a subscription) with `cub channel update`, never in k8sbot's own configuration. `k8sbot --print-subscriptions` prints the default.
- k8sbot authenticates as a ConfigHub service account, by signing a short-lived assertion with a private key it holds (ConfigHub keeps only the public half), and claims the Channel, which that service account must hold `Claim` on. One process holds the lease at a time; a second replica waits for it.
- On a delivered event it resolves which Argo CD Application to sync (see below) and triggers a sync. The reaction is k8sbot's own; the event only says the desired state for a (Space, Target) changed. An event of another type, which a Channel subscribed more widely would deliver, is logged and skipped.
- The Channel bookmarks how far it has read, so a restart resumes where it left off without k8sbot keeping any local state. A new Channel starts at the tail of the log.

Forcing a sync. k8sbot patches the Application's `argocd.argoproj.io/refresh` annotation through the Kubernetes API. Argo re-compares the Application against its source (a **hard** refresh re-resolves the source, including an OCI tag→digest, so Argo picks up a freshly published bundle rather than replaying a cached digest) and then, **if the Application has auto-sync enabled, deploys**. If auto-sync is off, k8sbot's refresh does not deploy — auto-sync is the deploy gate. Credentials are the pod's ServiceAccount; there is no Argo CD API token to set up.

Resolving the Application. When `ARGO_APP` is set, it is the single Application every matching event syncs — the simplest deployment. When it is not set, the event's Space slug is resolved to every Application in `ARGO_NAMESPACE` whose OCI source names that Space — a `spec.source.repoURL` or any `spec.sources[].repoURL` ending in `/space/<slug>` — plus the Application named `<slug>`, by the app-name == space-slug convention. Each Application is synced once. Matching by source finds Applications that kept the name Argo CD gave them when `cub argo` moved them onto ConfigHub (for example Application `dev-1-apptique` reading `oci://gw/space/argo-apptique-dev-1`). If no Application is found, k8sbot logs a warning naming the slug and skips the event. k8sbot lists the Applications in `ARGO_NAMESPACE` through the Kubernetes API on each event; if the list fails it logs a warning and falls back to the Application named `<slug>`.

Correctness belongs to Argo CD: it reconciles from its source regardless, so a missed or failed sync only loses immediacy, not correctness.

### Syncing on demand

k8sbot also handles one command, `gitops.sync`, which requests the same sync without waiting for a Release to be published. The command has the same name whichever controller k8sbot drives. A run names what to sync with one of two options:

- `name`: one Argo CD Application by name, or one Flux OCIRepository or Sveltos Profile as `<namespace>/<name>` (a ClusterProfile by name alone).
- `space`: a Space slug. Everything that deploys from that Space is synced, resolved as for a `release.published` event.

With neither option, the run syncs `ARGO_APP` when that is set and is rejected otherwise; with both, it is rejected.

```sh
cub command run gitops.sync name=my-app --channel my-cluster/k8sbot
cub command run gitops.sync space=my-app-prod --channel my-cluster/k8sbot
```

The run completes when the sync is requested, with the controller and the names synced as its result (`{"Controller": "argocd", "Synced": ["my-app"]}`). It fails, with the controller's error, when a named object does not exist or a sync cannot be requested, and when nothing deploys from the Space. What the sync then does shows as the Release's live status. Running the command takes `Use` on the Channel.

ConfigHub delivers runs only on a Channel that declares the command. `k8sbot --print-commands` prints the declaration; a Channel created without it gets events only, and k8sbot says so in its log at start:

```sh
k8sbot --print-commands | cub channel update --patch my-cluster/k8sbot --commands -
```

Declare the command only on a Channel whose k8sbot handles it: v0.2.13 and earlier refuse to start on a Channel that declares a command they do not handle. `--channel` can be left out when one Channel in the organization, or in `--space`, declares the command.

### Live-status reporting

Alongside reacting to events, k8sbot reports the other direction: it watches Argo CD Applications and writes their live state back into ConfigHub, where the UI surfaces it. This is best-effort feedback — a dropped or delayed report costs only freshness, never correctness.

k8sbot runs a Kubernetes informer over Argo CD Application CRs. Kubernetes watches cannot filter on what an Application deploys, so it watches every Application in the namespace and maps each to the ConfigHub Release it is running, in-process. An Application's OCI source (`.../space/<slug>`), or equivalently its name, names the deployment Space, and the revision Argo CD synced is the `ManifestDigest` of the Release it is running; the newest Release of the Space with that digest is the one. For each mapped Application, k8sbot writes the Release's `LiveStatus`: sync, health, and operation, normalized to ConfigHub's values with Argo CD's own words kept beside them, and a short message. An Application whose Space or Release does not resolve is ignored.

k8sbot's access comes from grants on the Target its deployment Spaces release to: View and ViewChildren let it read the Spaces and their Releases, EditChildren lets it write their `LiveStatus`, and Edit lets it store [cluster facts](#cluster-facts) on the Target itself. `cub cluster up` grants all four to the service account k8sbot runs as.

Writes are coalesced per Application (a sync's burst of updates becomes one write) and deduplicated against the last projection (an idle Application produces no write). Reporting is on by default and needs Kubernetes access; set `CONFIGHUB_REPORT_LIVE_STATUS=false` to disable it, and if the Kubernetes client cannot be built the reporter is skipped with a warning rather than failing the bot.

### Cluster facts

When `CONFIGHUB_TARGET` names the Target that represents the cluster, k8sbot collects facts about the cluster at startup and stores them on that Target, as `cub k8s collect` does: the Kubernetes version, the CRDs and built-in resource types it serves (by scope, as `group/version/Kind`), its storage classes and default storage class, its ingress classes, and what enforces NetworkPolicy (`Cluster.NetworkPolicyEnforcer`: `cilium`, `calico`, `antrea` or `aws-vpc-cni`, empty when the Amazon VPC CNI's policy controller is off, and left out when that cannot be told). They are kept under the reserved `Cluster.` prefix, which collection owns: k8sbot rewrites those facts and removes the ones the cluster no longer has, and leaves every fact outside the prefix alone. `Cluster.Name` cannot be discovered from the cluster, so k8sbot leaves it as it was (`cub k8s collect --cluster-name` sets it). The facts are then available to `where` filters, e.g. `Facts.Cluster.KubernetesVersion = '1.31.2'`.

Collecting needs Kubernetes discovery and `list` on CustomResourceDefinitions, StorageClasses and IngressClasses, which the `k8sbot-read` `ClusterRole` grants, and Edit on the Target. The Amazon VPC CNI installs its PolicyEndpoint CRD whether or not it enforces NetworkPolicy, so on a cluster running it k8sbot also gets the `amazon-vpc-cni` ConfigMap in `kube-system`, which the `k8sbot-read` `Role` there grants for that one ConfigMap. Like live-status reporting, it is best-effort: if it fails, k8sbot logs a warning and goes on syncing. It runs once per start, so a cluster upgrade reaches the Target's facts when k8sbot next restarts. The facts describe the cluster k8sbot runs in, which under Sveltos is the management cluster. `cub cluster up` sets `CONFIGHUB_TARGET` to the cluster's Target.

### Observing resources

k8sbot can copy fields of live resources, typically `.status`, into ConfigHub Units, so that what a controller reports is readable in ConfigHub: by `cub`, by a filter such as `--where-data`, and by a Link that feeds a field into other configuration. It is off until `OBSERVE_CONFIG_FILE` names an observe file, and it needs `CONFIGHUB_TARGET`.

The observe file is part of k8sbot's own configuration. It names the Space to write to, and lists resource types with the fields to copy from each:

```yaml
space: my-cluster-observed
observe:
  - apiVersion: cert-manager.io/v1
    kind: Certificate
    paths:
      - status.notAfter
      - status.conditions
  - apiVersion: platform.example.com/v1alpha1
    kind: XCluster
    paths:
      - status.atProvider
      - status.conditions
    where: Labels.Tier = 'edge'
  - apiVersion: v1
    kind: Service
    paths:
      - status.loadBalancer.ingress
    whereData: spec.type = 'LoadBalancer'
```

Which resources are observed follows from the configuration in ConfigHub. A rule covers every resource of its type in the Units released to k8sbot's Target, narrowed by two optional filters, both in ConfigHub's own filter language, the one `cub unit list` takes, and evaluated by ConfigHub:

- `where` filters on the Unit, as `--where` does: by a label, by the presence of an annotation (`Annotations ? 'example.com/observe'`), or by Space (`Space.Slug LIKE 'prod-%'`).
- `whereData` filters on what the Unit holds, as `--where-data` does: the Units with a resource of the rule's type that matches (`spec.type = 'LoadBalancer'`). Every resource of the type in such a Unit is observed.

A filter is clauses joined by `AND`, without parentheses. There is one rule per type. A file with no `space` or no rule observes nothing.

`paths` are in ConfigHub's path syntax, the one functions and Links use: dotted keys, `?key=value` to pick a list element by one of its fields (`status.loadBalancer.ingress.?ipMode=VIP.ip`, `status.conditions.?type=Ready`), and `*` for every element or key.

The installer package's `observe` component adds the file as the `k8sbot-observe` ConfigMap, mounted at `/etc/k8sbot`, and a `k8sbot-observe` ClusterRole for the types it lists. Uploaded to ConfigHub, the file is an AppConfig/YAML Unit of k8sbot's Space, rendered into the ConfigMap: edit the Unit, add the type to the ClusterRole Unit, and publish them together. With the plain manifests, create the ConfigMap and mount it as a directory, not as a `subPath`, which is never refreshed.

k8sbot reads the file and asks ConfigHub which Units its rules cover every minute and after every event it receives, and keeps one watch per observed resource, by name, on the cluster it runs in. It watches no type the file does not list and no object no Unit declares, and at most 500 resources; the rest are named in its log. A file it cannot read or understand leaves the watches as they are, with a warning. A namespaced resource declared without a namespace is watched by name in every namespace. A live object stamped (`confighub.com/origin`) as coming from another Unit is not taken for the Unit's.

Each observed resource is written to its own Unit in the observed Space, named `<kind>.<namespace>.<name>` in lower case (`certificate.traefik.int-wildcard`; `nodepool.general` for a cluster-scoped resource), as AppConfig/YAML: `apiVersion`, `kind`, `metadata.name` and `metadata.namespace`, and the value at each path, where the resource has it, at the place it has in the resource. Of a list a path reaches into, only the elements it selects are kept, as a list, and an element picked by `?key=value` keeps that key, so the path that selected a value on the cluster selects it in the observed Unit too, for a Link to read. Two things are changed in lists of conditions, so that a Revision of an observed Unit means a selected field changed:

- `lastTransitionTime`, `lastHeartbeatTime`, `lastUpdateTime`, `lastProbeTime` and `observedGeneration` are left out of every condition.
- The list is ordered by condition type, whatever order the controller wrote it in.

k8sbot writes only when the result differs from what the Unit holds, at most every 30 seconds per resource, after the object has been quiet for 5 seconds. A restart writes nothing for an object that has not changed. The name is the resource's on its cluster, so an observed Space holds one cluster's resources. Which Unit declares the resource is in the observed Unit's labels, `ObservedSpace` and `ObservedUnit`, beside `ObservedBy`, `ObservedKind` and `ObservedNamespace`, and its annotations name the Space, the Unit and the resource exactly. A kind that another API group has too gets its group after the kind (`cluster.cluster.x-k8s.io.default.prod`) when the shorter name is taken. It is left as it is when its resource is deleted or stops being observed.

Secrets are never observed, whatever the file says: a rule for them is refused when the file is read, a watch of them is refused by what the cluster maps the type to, and a Secret is not written to a Unit. The `k8sbot-observe` ClusterRole should never grant them either; without that grant k8sbot cannot read one at all.

It needs:

- In ConfigHub: View, ViewChildren, CreateChildren and EditChildren on the observed Space, which `cub cluster up` does not grant. The Units to observe it reads with the grants it already has on the Target. Keeping the observed Units in a Space of their own means k8sbot needs no write access beside the configuration.

  ```sh
  cub space create my-cluster-observed
  cub space update --patch my-cluster-observed \
    --permission View:serviceaccount:k8sbot-my-cluster \
    --permission ViewChildren:serviceaccount:k8sbot-my-cluster \
    --permission CreateChildren:serviceaccount:k8sbot-my-cluster \
    --permission EditChildren:serviceaccount:k8sbot-my-cluster
  ```

- On the cluster: `get`, `list` and `watch` on each resource type the file lists, for k8sbot's ServiceAccount, cluster-wide unless every observed resource of the type is declared with its namespace. The package's `k8sbot-observe` ClusterRole is where they go; it ships with no rule. Without the grant k8sbot logs once that the watch failed and copies nothing for that resource.

  ```yaml
  apiVersion: rbac.authorization.k8s.io/v1
  kind: ClusterRole
  metadata:
    name: k8sbot-observe
  rules:
    - apiGroups: ["cert-manager.io"]
      resources: ["certificates"]
      verbs: ["get", "list", "watch"]
  ```

The resources must be on the cluster k8sbot runs in. Under Argo CD hub and spoke, or Sveltos, a resource delivered to another cluster is not observed. Like live-status reporting, observing is best-effort: a failure is logged and tried again, and never stops syncing.

### Metrics

k8sbot records its counters with OpenTelemetry and serves them in the Prometheus text format at `/metrics` on `METRICS_ADDR` (`:9090` by default), through the OpenTelemetry Prometheus exporter. Each is labeled with `controller` (the OpenTelemetry instrument name is in parentheses):

- `k8sbot_syncs_total` (`k8sbot.syncs`) — sync requests to the GitOps controller, one per Application, profile or OCIRepository an event or a `gitops.sync` run resolved to, by `result`: `success` or `failure`.
- `k8sbot_events_unresolved_total` (`k8sbot.events.unresolved`) — `release.published` events that resolved to no Application, profile or OCIRepository, so nothing was synced. A steady rise usually means a sync target is misnamed or its OCI URL names a different Space.
- `k8sbot_status_reports_total` (`k8sbot.status_reports`) — live-status passes over one watched object, by `result`: `success` when the object's Release was found (whether or not anything was written, since an unchanged object writes nothing), `skipped` when there was nothing to record on (the object is gone, or names no Space or Release k8sbot can see), and `failure` when the pass will be retried.

A call that fails because k8sbot is shutting down is not counted as a failure. Every series is exported from the start, at zero, and the counters restart from zero with each process. `/metrics` holds only these counters: no Go runtime or process metrics, and no OpenTelemetry `target_info`, so the `OTEL_*` resource environment variables have no effect. Serving them is best-effort: if the address cannot be opened, k8sbot warns and goes on without metrics.

The manifests name the container port `metrics` and set it to 9090. If you change the port in `METRICS_ADDR`, change `containerPort` to match. Set `METRICS_ENABLED=false` to turn metrics off. The plain manifests include no Service, ServiceMonitor or scrape annotations; add whichever your Prometheus uses to discover targets. The [installer package](manifests/package/README.md) adds the `prometheus.io/scrape` and `prometheus.io/path` pod annotations, which only a scrape config that reads `prometheus.io/*` honours (the Prometheus Operator needs a PodMonitor instead); with no `prometheus.io/port`, the target's port is the `metrics` containerPort.

### Sveltos

`GITOPS_CONTROLLER=sveltos` makes k8sbot drive [Sveltos](https://projectsveltos.github.io/sveltos/) instead of Argo CD. Event handling, the Channel and the ConfigHub calls are the same; the two Argo-facing parts change. The `ARGO_*` variables are Argo CD only and are ignored.

**Forcing a sync.** k8sbot writes a new value (the current time) to the `profile.projectsveltos.io/redeploy` annotation of each profile that deploys the event's Space. Any change of value redeploys every ClusterSummary the profile manages, which fetches its `remoteURL` again, so a new Release reaches the cluster within seconds instead of at the profile's next poll; a redeploy with no new Release writes no objects. Unlike Argo's refresh annotation, Sveltos leaves the annotation in place, which is why each sync writes a new value. Sveltos ignores it for profiles with `syncMode: OneTime`. The profiles are the ClusterProfiles (cluster-scoped, named by their name) and Profiles (named `<namespace>/<name>`) whose `spec.policyRefs[].remoteURL.url` or `spec.kustomizationRefs[].remoteURL.url` names the Space — Sveltos keeps the tag in the URL (`.../space/<slug>:latest`), and a trailing `:<tag>` or `@<digest>` is ignored — plus the ClusterProfile named `<slug>`. On a ClusterProfile the annotation redeploys every cluster the profile selects. Under `cub cluster up` the child ClusterProfiles are applied by a root profile; Sveltos keeps k8sbot's annotation when the root reapplies a child.

**Live status.** Sveltos records no digest of what it fetched, so k8sbot reads the deployed objects instead. Every object in a Release carries a `confighub.com/origin` annotation naming its Space, Unit and Revision. A `HealthCheck` with `collectResources: true`, run by a `ClusterHealthCheck`, makes Sveltos write a `HealthCheckReport` per cluster holding each collected object and its health. k8sbot watches HealthCheckReports in every namespace, reads the origin of each collected object, and finds the Release each Space is running: publishing tags every bundled Revision with the Release's Tag, so it is the newest published Release of the Space whose Tag is on every observed Unit revision (withdrawn Releases are skipped; several Releases can match when Units didn't change, and those bundle the same content). Health is the worst of the objects' `healthStatus`; sync and operation come from the cluster's ClusterSummary for the profile that deploys the Space (`Provisioned` is synced, `Provisioning` a running operation, `Failed`/`FailedNonRetriable` a failed one).

- **Coverage.** The HealthCheck must select at least one object of every Unit, or k8sbot can't tell which revision of an unselected Unit is running and reports nothing for that Space. Reports also have a size limit (a Kubernetes object is capped at about 1.5 MiB): for big Releases, select one small object per Unit rather than everything, or split the check.
- **One report per cluster, one `LiveStatus` per Release.** With one profile per variant per cluster, as `cub cluster up` sets up, these coincide. A Release that several clusters run is written by each cluster's report in turn.

`manifests/sveltos/k8sbot.yaml` is the Sveltos deployment, for the Sveltos management cluster: a `ClusterRole` to `patch` ClusterProfiles and Profiles and to read ClusterSummaries and HealthCheckReports, the `k8sbot-read` `ClusterRole` for cluster facts, a `HealthCheck` and `ClusterHealthCheck` that collect every object carrying `confighub.com/origin` across common kinds (extend `resourceSelectors` to cover the kinds your Releases contain), and the Deployment with `GITOPS_CONTROLLER=sveltos`.

### Flux

`GITOPS_CONTROLLER=flux` makes k8sbot drive [Flux](https://fluxcd.io/) (2.6 or later) instead of Argo CD. As with Sveltos, the Channel, event handling and the ConfigHub calls are the same, and the `ARGO_*` variables are ignored. A Space is deployed by an `OCIRepository` pulling `oci://<gateway>/space/<slug>` with `ref.tag: latest` (the gateway serves only `latest` or a digest; `ref.semver` won't resolve) and a pull secret whose username is `token` and password a ConfigHub token, plus a `Kustomization` applying it. No `layerSelector` is needed: a Release is a single tar+gzip layer, which Flux extracts by default.

**Forcing a sync.** k8sbot writes a new value (the current time) to the `reconcile.fluxcd.io/requestedAt` annotation of each OCIRepository that pulls the event's Space. source-controller resolves the tag again; if it points at a new Release, it stores the new artifact and kustomize-controller reconciles every Kustomization that applies the repository, so the Release reaches the cluster within seconds instead of at the repository's next `interval`. Like Sveltos, Flux leaves the annotation in place, which is why each sync writes a new value. The repositories are the OCIRepositories (named `<namespace>/<name>`) whose `spec.url` names the Space, plus the one named `<slug>`. If listing them fails, k8sbot tries `<slug>` in `FLUX_NAMESPACE`.

**Live status.** Flux records the digests it fetched and applied, as Argo CD does: a Kustomization's `lastAppliedRevision` and `lastAttemptedRevision` are `<tag>@<digest>`, and each digest is a Release's `ManifestDigest`. k8sbot watches OCIRepositories and Kustomizations in every namespace, and writes each fact to the Release it is about, since a Release's `LiveStatus` describes that Release:

- **The Release the cluster runs** gets the Kustomization's state: `Synced` once applied, health from the `Healthy` and `Ready` conditions, and operation `Failed` when `Ready=False` or `Stalled=True`, `Running` while `Reconciling=True`, `Succeeded` when `Ready=True`. Flux advances `lastAppliedRevision` only once a revision passes its health check, so a revision that was applied and is being checked (`Healthy=Unknown` while `Reconciling=True`), or failed the check (`HealthCheckFailed`), counts as running.
- **A newer Release the Kustomization attempted but did not apply** (it failed to build or apply, or is on its way) gets `OutOfSync` with the operation `Failed` or `Running` and Flux's message. The Release still running meanwhile stays `Synced`.
- **A Release the OCIRepository failed to pull** gets `OutOfSync`/`Failed` with the repository's message. That's the Space's newest published Release, which `latest` resolves to, or the pinned `ref.digest`, unless the cluster already runs or attempts it.
- **A Release no longer run or attempted** is marked replaced (`OutOfSync`, message `Replaced by release N`), once k8sbot has reported on it for this repository (its `DataSource` names one of the repository's Kustomizations, or the repository) and something else runs. A Release that had failed keeps the operation `Failed`, Flux's reason, and its message after `Replaced by release N, after it failed:`. A published Release older than the one running that nothing reported on, such as one replaced before it was applied, is marked too. A Release already marked is left as is, apart from a `DataSource` an earlier version wrote without the Kustomization's kind, which is rewritten.

The Kustomizations that apply one repository and speak about the same Release are combined into the least advanced state and written once. Each write is compared with the status the Release already has in ConfigHub, so an unchanged state, or a restart, writes nothing.

- **Health checks.** Set `wait: true` (or `healthChecks`) on the Kustomization. Without one, Flux never judges the health of what it applied, and k8sbot reports health `Unknown`.
- **One `LiveStatus` per Release.** Two OCIRepositories pulling the same Space, or one Release that several clusters run, write the same Release in turn. Clusters whose Kustomizations share a namespace and name, deploying one Space, would mark each other's Releases replaced.

`manifests/flux/k8sbot.yaml` is the Flux deployment: a `ClusterRole` to `patch` OCIRepositories and to read Kustomizations, the `k8sbot-read` `ClusterRole` for cluster facts, the Deployment with `GITOPS_CONTROLLER=flux`, and an example OCIRepository and Kustomization in its comments.

## Configuration

All configuration is via environment variables:

| Variable | Required | Description |
|---|---|---|
| `CONFIGHUB_URL` | yes | ConfigHub base URL, e.g. `https://hub.confighub.com` |
| `CONFIGHUB_AUTH_PRIVATE_KEY` | yes | The service account key k8sbot authenticates with, as a private JWK (the file `cub serviceaccount key add --generate` writes) |
| `CONFIGHUB_CHANNEL` | yes | The Channel k8sbot claims and polls, as `<space>/<slug>` or a UUID |
| `CONFIGHUB_TARGET` | no | The Target that represents the cluster, as `<space>/<slug>` or a UUID. When set, k8sbot stores facts about the cluster on it at startup; see [Cluster facts](#cluster-facts). Needs Edit on the Target. |
| `GITOPS_CONTROLLER` | no | `argocd` (default), `sveltos` or `flux`. See [Sveltos](#sveltos) and [Flux](#flux). Every `ARGO_*` variable below applies to `argocd` only. |
| `FLUX_NAMESPACE` | no | _flux only._ Namespace of the OCIRepository named after a Space, tried when listing OCIRepositories fails. Defaults to `flux-system`. |
| `ARGO_NAMESPACE` | no | Namespace holding the Argo CD Application resources. Defaults to `argocd`. |
| `ARGO_REFRESH_TYPE` | no | `hard` (default) or `normal`. |
| `ARGO_APP` | no | The single Argo CD Application every matching event syncs. If unset, the event's Space slug resolves to every Application whose OCI source names that Space, plus the one named after it. |
| `CONFIGHUB_REPORT_LIVE_STATUS` | no | `false` to disable live-status reporting. On by default; see [Live-status reporting](#live-status-reporting). Needs Kubernetes access. |
| `OBSERVE_CONFIG_FILE` | no | Path of the observe file: which fields of which resource types k8sbot copies into ConfigHub Units, and the Space it writes them to. Unset, it observes nothing; see [Observing resources](#observing-resources). Needs `CONFIGHUB_TARGET` and Kubernetes access. |
| `METRICS_ENABLED` | no | `false` to turn metrics off: k8sbot opens no port. On by default. See [Metrics](#metrics). |
| `METRICS_ADDR` | no | Address to serve Prometheus metrics on, at `/metrics`. Defaults to `:9090`; changing the port means changing the manifests' `containerPort` too. See [Metrics](#metrics). |

An empty variable is the same as an unset one. `k8sbot docgen env` prints these variables as a JSON Schema, with each one's description, default and allowed values.

When `GITOPS_CONTROLLER` is unset, k8sbot drives Argo CD. It needs no Argo CD credentials: it uses the in-cluster ServiceAccount (or a local kubeconfig when run out of cluster).

Which events k8sbot receives is not configured here. It is the Channel's `Subscriptions`, set with `cub channel create --subscriptions` or `cub channel update`. The variables an earlier k8sbot read for its subscription scope (`CONFIGHUB_SUBSCRIPTION_NAME`, `CONFIGHUB_EVENT_SPACE_ID`, `CONFIGHUB_EVENT_TARGET_ID`) and its assertion audience (`CONFIGHUB_ASSERTION_AUDIENCE`) are ignored with a warning, as are those of the retired Argo CD REST sync mode (`ARGO_SYNC_MODE`, `ARGOCD_SERVER`, `ARGOCD_AUTH_TOKEN`, `ARGOCD_INSECURE`, `ARGO_APP_NAMESPACE`, `ARGO_PRUNE`, `ARGO_FORCE`). k8sbot now always syncs through the Kubernetes API, which deploys only when the Application has auto-sync enabled.

## Setup

Install the `cub` CLI (see [docs.confighub.com](https://docs.confighub.com)), then:

```sh
# 1. Create the service account k8sbot runs as, and a key for it. The private
#    half lands in ~/.confighub/keys/k8sbot-my-cluster.jwk; it is what k8sbot
#    gets as CONFIGHUB_AUTH_PRIVATE_KEY.
cub serviceaccount create k8sbot-my-cluster
cub serviceaccount key add k8sbot-my-cluster --generate k8sbot-my-cluster

# 2. Grant it the cluster's Target: View and ViewChildren to read the Spaces
#    released to it, EditChildren to write their live status, and Edit to
#    store the cluster's facts on the Target.
cub target update target --space my-cluster \
  --permission View:serviceaccount:k8sbot-my-cluster \
  --permission Edit:serviceaccount:k8sbot-my-cluster \
  --permission ViewChildren:serviceaccount:k8sbot-my-cluster \
  --permission EditChildren:serviceaccount:k8sbot-my-cluster

# 3. Create the Channel beside the cluster's Target, subscribed to the apply and
#    release events, and let the service account claim it.
k8sbot --print-subscriptions | cub channel create k8sbot --space my-cluster \
  --subscriptions - --permission Claim:serviceaccount:k8sbot-my-cluster

# 4. Optional: declare the gitops.sync command on the Channel, to sync on demand.
k8sbot --print-commands | cub channel update --patch my-cluster/k8sbot --commands -
```

A Channel created this way subscribes to deploys on every Space and Target. To react only to one cluster's deploys, scope the subscription to its Target with `cub channel update k8sbot --space my-cluster --subscriptions -`, giving the same JSON with a `TargetID`.

Then run k8sbot with the key, naming the Channel and the cluster's Target. It uses the ambient Kubernetes credentials (in-cluster ServiceAccount, or your local kubeconfig) — no Argo CD token:

```sh
CONFIGHUB_URL=https://hub.confighub.com \
CONFIGHUB_AUTH_PRIVATE_KEY="$(cat ~/.confighub/keys/k8sbot-my-cluster.jwk)" \
CONFIGHUB_CHANNEL=my-cluster/k8sbot \
CONFIGHUB_TARGET=my-cluster/target \
ARGO_NAMESPACE=argocd \
ARGO_APP=my-app \
k8sbot
```

A `cub unit apply` or a `cub release publish` for a (Space, Target) the Channel subscribes to now emits an event that k8sbot receives and syncs on. `cub channel get k8sbot --space my-cluster` shows whether k8sbot holds the lease and when it last polled.

(Exact `cub` flags may vary by CLI version; `cub --help`.)

## Deploy

k8sbot runs in the cluster alongside Argo CD. `manifests/k8sbot.yaml` is a complete, self-documenting deployment: a Namespace, a ServiceAccount, its RBAC (see below), and a Deployment whose `env` list carries **every** supported variable — defaults filled in, and the ones that must be absent by default commented out. The Deployment reads its credentials from a Secret named `k8sbot-secrets` via `secretKeyRef`; that Secret is intentionally **not** part of the manifest — supply it out of band (secret store / External Secrets, or `kubectl create secret generic k8sbot-secrets --from-literal=...`) so the manifest never ships or overwrites credential material. Its only key is `CONFIGHUB_AUTH_PRIVATE_KEY` (the private JWK).

RBAC grants only what k8sbot calls. A **`Role`/`RoleBinding` in the Argo CD namespace** (`argocd` by default; it must be `ARGO_NAMESPACE`) grants `get`, `list`, `watch` and `patch` on Applications: k8sbot patches an Application's refresh annotation to force a sync, and lists and watches Applications to find the ones a Space deploys and to report their status. It grants nothing else there, Secrets included, since that namespace holds the credentials of every cluster and repository Argo CD deploys with. The **`k8sbot-read` `ClusterRole`/`ClusterRoleBinding`** grants `list` on CustomResourceDefinitions, StorageClasses and IngressClasses, for [cluster facts](#cluster-facts); it is not needed if `CONFIGHUB_TARGET` is empty. The Namespace, ServiceAccount, and Deployment are k8sbot's own — adjust the namespaces to match your cluster.

For Sveltos, deploy `manifests/sveltos/k8sbot.yaml` instead; see [Sveltos](#sveltos). For Flux, deploy `manifests/flux/k8sbot.yaml`; see [Flux](#flux).

### Pinned to a release

Each manifest runs the k8sbot release it ships with, never `latest`, and leaves `CONFIGHUB_CHANNEL` and `CONFIGHUB_TARGET` as `confighubplaceholder`, for each cluster to set. Each k8sbot image carries the three of them, as `/manifests/argocd.yaml`, `/manifests/flux.yaml` and `/manifests/sveltos.yaml`, in the image's last layer. `cub cluster attach` reads them from there, for the image's own release, without running the image.

### Installer package

`manifests/package` is an [installer](https://github.com/confighub/installer) package for k8sbot, published as `oci://ghcr.io/confighub/packages/k8sbot`. It is a common base plus one component per controller, `argocd` by default. Its inputs are all optional, so an install can be a base that ConfigHub variants are cloned from. As with the manifests, the `k8sbot-secrets` Secret is not part of it. The Deployment runs a pinned image tag, never `latest`. See [its README](manifests/package/README.md).

## Upgrading from 0.1

k8sbot 0.1 connected to ConfigHub as a Bridge worker. ConfigHub removed workers in v0.10.0, so a 0.1 k8sbot can no longer connect, and Argo CD or Flux can no longer pull with a worker ID and secret. 0.2 listens on a Channel as a service account and reads none of the worker variables. `my-cluster` is the Space holding the cluster's Target.

```sh
# 1. The identity: a service account, a key for k8sbot, and a token for
#    Argo CD or Flux to pull from ConfigHub's OCI registry. The token is
#    printed once.
cub serviceaccount create k8sbot-my-cluster
cub serviceaccount key add k8sbot-my-cluster --generate k8sbot-my-cluster
cub serviceaccount token create k8sbot-my-cluster

# 2. The grants on the Target: View and ViewChildren to pull Releases, Edit
#    to store the cluster's facts, EditChildren to write live status.
cub target update target --space my-cluster \
  --permission View:serviceaccount:k8sbot-my-cluster \
  --permission Edit:serviceaccount:k8sbot-my-cluster \
  --permission ViewChildren:serviceaccount:k8sbot-my-cluster \
  --permission EditChildren:serviceaccount:k8sbot-my-cluster

# 3. The Channel. --print-subscriptions needs the 0.2 binary; run it from the
#    image. If the 0.1 k8sbot had CONFIGHUB_EVENT_TARGET_ID set, scope the
#    subscriptions to that Target as described under Setup.
docker run --rm ghcr.io/confighub/k8sbot:latest --print-subscriptions \
  | cub channel create k8sbot --space my-cluster \
      --subscriptions - --permission Claim:serviceaccount:k8sbot-my-cluster
```

4. **Argo CD's pull credentials.** If Argo CD's repo-creds Secret for the ConfigHub registry carries a worker ID and secret, set its `username` to `token` and its `password` to the token from step 1. Under Flux, do the same to the pull Secret each OCIRepository's `secretRef` names.
5. **k8sbot's Secret.** Add `CONFIGHUB_AUTH_PRIVATE_KEY`, the contents of the `.jwk` file from step 1, to `k8sbot-secrets`.
6. **The rollout.** Move the Deployment to the 0.2 image, set `CONFIGHUB_CHANNEL=my-cluster/k8sbot`, and drop the worker and subscription variables (left in place, they only warn). `cub channel get k8sbot --space my-cluster` shows when k8sbot holds the Channel.

A kind cluster from `cub cluster up` of an earlier cub is simpler to recreate than to upgrade: `cub cluster down --name <name> --delete-config`, then `cub cluster up --name <name>` with the new cub, which creates the service account and the Channel itself. `--delete-config` also deletes the deployment Spaces bound to that cluster.

## Build and release

```sh
go build ./...        # compile
docker build -t ghcr.io/confighub/k8sbot:dev .
```

Three workflows:

- `.github/workflows/build.yml` builds **development** images on pushes to `main` and on PRs, and pushes them to `ghcr.io/confighub/k8sbot` for `main` (tags `main`, `sha-…`) and for a PR from a branch of this repository that carries the `preview-image` label (tags `pr-N`, `sha-…`), on the labelling and on every push after it. No semver, no `:latest`.
- `.github/workflows/release.yml` cuts a **release** when you push a `vX.Y.Z` git tag: it builds the semver image (`:vX.Y.Z`, plus `:latest`), with the manifests in it, then publishes the installer package to `oci://ghcr.io/confighub/packages/k8sbot:X.Y.Z`, signed. The manifests and the package name the release they run, so set it first: `scripts/set-version.sh vX.Y.Z`, merge that, then push the tag. `release.yml` fails for a tag they don't name. A manifest or package change ships with the next release.
- `.github/workflows/package.yml` tests the **installer package** in `manifests/package` with `scripts/test-package.sh`, which you can run locally.

Every image carries its third-party notices at `/app/THIRD_PARTY_LICENSES.txt` (Go modules linked into the binary) and `/app/OS_LICENSE_NOTICE.txt` (Alpine base packages, with the GPL source offer), and every published manifest has an SPDX SBOM attestation (`docker buildx imagetools inspect ghcr.io/confighub/k8sbot:<tag> --format '{{json .SBOM}}'`). After changing dependencies, run `./scripts/gen-third-party-licenses.sh` and commit the result; `.github/workflows/third-party-licenses.yml` fails the PR if the committed file is stale or a copyleft dependency is linked in.

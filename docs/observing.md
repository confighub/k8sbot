# Observing resources

k8sbot can copy fields of live Kubernetes resources, typically `.status`, into ConfigHub Units. What a controller reports about a resource, such as the ARN of what it provisioned, a certificate's expiry or a load balancer's address, is then readable in ConfigHub: by `cub`, by a filter, and by a Link that feeds a field into other configuration.

It is off unless `OBSERVE_CONFIG_FILE` names an observe file.

- [How it works](#how-it-works)
- [Turning it on](#turning-it-on)
- [The observe file](#the-observe-file)
- [What is written](#what-is-written)
- [When it is written](#when-it-is-written)
- [Using what was observed](#using-what-was-observed)
- [Limits](#limits)
- [What k8sbot logs](#what-k8sbot-logs)

## How it works

Two things decide what is observed, and they live in different places.

**Which fields of which resource types** is k8sbot's own configuration: the observe file, a short YAML document with one rule per resource type. It is delivered with k8sbot, as a ConfigMap mounted into the pod.

**Which resources** follows from the configuration in ConfigHub. A rule covers the resources of its type that the Units released to k8sbot's Target declare. k8sbot holds no list of things to watch: add a Certificate to a Unit and publish, and a rule for Certificates covers it.

Every minute, and after every event its Channel delivers, k8sbot:

1. Reads the observe file again.
2. For each rule, asks ConfigHub for the Units released to its Target that hold a resource of the rule's type and match the rule's filters, and reads from each the names of those resources.
3. Starts a watch for each resource it does not watch yet, and stops the watches no rule needs any more. Each is a watch of one object, by name, on the cluster k8sbot runs in.

When a watched object changes, k8sbot copies the selected fields and writes them to that resource's Unit in the observed Space, if they differ from what the Unit holds.

```
observe file ──rules──▶ k8sbot ──"Units of this type, released to my Target?"──▶ ConfigHub
                          │  ◀── Units, and the resources they declare ──────────┘
                          │
                          ├── watch each resource by name ──▶ cluster
                          │  ◀── the object, when it changes ──┘
                          │
                          └── selected fields, when they changed ──▶ observed Space (one Unit per resource)
```

k8sbot reads the Units to observe with the grants it already has on its Target, and writes only to the observed Space. It needs no write access beside the configuration.

## Turning it on

Four things are needed: the observe file mounted into k8sbot, a Space to write to, read access on the cluster to the types observed, and `CONFIGHUB_TARGET`, which the installs below set.

### 1. The observe file

**With the installer package.** The package's `observe` component adds the file, its mount, `OBSERVE_CONFIG_FILE`, and a ClusterRole for the access the rules need. It is optional: an install has it only when it is selected, and `cub cluster up`, `attach` and `k8sbot-install` do not select it.

A new install, for Argo CD:

```sh
cub package install k8sbot:<version> --space k8sbot-my-cluster --namespace k8sbot \
  --select argocd --select observe \
  --input channel=my-cluster/k8sbot \
  --input target=my-cluster/target
```

For Flux or Sveltos, `--select flux --select observe` or `--select sveltos --select observe`.

An install that exists, including the base `cub cluster attach` made (`k8sbot-base`): install into its Space again with the component added. The install's earlier answers are read back from the Space, so only the selection changes.

```sh
cub package install k8sbot:<version> --space k8sbot-base \
  --select argocd --select observe
```

Where the install is a base that each cluster's variant was cloned from, the new Units reach a cluster when its variant is promoted from the base, as a new k8sbot release does.

In ConfigHub the component is three more Units and a change to the Deployment:

| Unit | What it is |
|---|---|
| `k8sbot-observe` | The observe file, as an AppConfig/YAML Unit. This is the one to edit. As shipped it names no Space and no rule, so nothing is observed. |
| `k8sbot-observe-rendered` | The `k8sbot-observe` ConfigMap, which ConfigHub renders from that Unit whenever it changes. Not edited by hand. |
| the ClusterRole and ClusterRoleBinding `k8sbot-observe` | What k8sbot may read to observe. As shipped, nothing. |

**With the plain manifests.** Create a ConfigMap holding the file, mount it into k8sbot as a directory, and set the variable. Mount the directory, not the file with `subPath`: a `subPath` mount is never refreshed when the ConfigMap changes.

```yaml
# in the k8sbot Deployment
        env:
          - name: OBSERVE_CONFIG_FILE
            value: /etc/k8sbot/observe.yaml
        volumeMounts:
          - name: observe
            mountPath: /etc/k8sbot
            readOnly: true
      volumes:
        - name: observe
          configMap:
            name: k8sbot-observe
```

### 2. The observed Space

Create a Space for the observed Units and let k8sbot's service account write there. One Space per cluster: an observed Unit is named after the resource on its cluster.

```sh
cub space create my-cluster-observed
cub space update --patch my-cluster-observed \
  --permission View:serviceaccount:k8sbot-my-cluster \
  --permission ViewChildren:serviceaccount:k8sbot-my-cluster \
  --permission CreateChildren:serviceaccount:k8sbot-my-cluster \
  --permission EditChildren:serviceaccount:k8sbot-my-cluster
```

Then name it in the observe file, as `space`.

### 3. Access on the cluster

k8sbot's ServiceAccount needs `get`, `list` and `watch` on each resource type the file lists, cluster-wide unless every observed resource of the type is declared with its namespace. With the package, add a rule to the `k8sbot-observe` ClusterRole Unit for each type, in the same change as the rule in the file:

```yaml
rules:
  - apiGroups: ["cert-manager.io"]
    resources: ["certificates"]
    verbs: ["get", "list", "watch"]
```

Never grant Secrets here.

### 4. Publish

Publish k8sbot's Space. A change to the observe file or the ClusterRole takes effect when the release reaches the cluster. Installed from the package, the Deployment carries a hash of the ConfigMap, so a change to the file starts a new pod, which writes nothing for objects that have not changed. Where the ConfigMap is only updated in place, as with the plain manifests, the mounted file is refreshed and k8sbot reads it again within a minute, with no restart.

## The observe file

```yaml
space: my-cluster-observed
observe:
  - apiVersion: cert-manager.io/v1
    kind: Certificate
    paths:
      - status.notAfter
      - status.conditions.?type=Ready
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

| Field | |
|---|---|
| `space` | Slug of the Space the observed Units are written to. Without it nothing is observed. |
| `observe` | The rules, one per resource type. A second rule for a type is refused. Without a rule nothing is observed. |
| `observe[].apiVersion`, `kind` | The resource type, as it is written in the Units. |
| `observe[].paths` | The fields to copy. At least one. |
| `observe[].where` | Optional. Narrows the rule to the Units a filter on Units matches. |
| `observe[].whereData` | Optional. Narrows the rule to the Units holding a resource of the type that a filter on their data matches. |
| `observe[].tolerance` | Optional. How far, as a percentage, a quantity may move from what was last written before it is written again. 5 if unset; 0 writes every change. See [When it is written](#when-it-is-written). |
| `observe[].maxAge` | Optional. The longest a change within the tolerance waits to be written, as a duration such as `30m`. An hour if unset. |
| `observe[].minInterval` | Optional. The least time between two writes of a resource's observed Unit, as a duration such as `1h`. 30 seconds if unset. For status that is read now and then rather than watched. |

A file k8sbot cannot read or understand changes nothing: it logs a warning and keeps the watches it has. An unknown field is an error, so that a misspelled `where` does not silently widen a rule.

### Paths

Paths are in ConfigHub's path syntax, the one functions and Links use:

| Path | Selects |
|---|---|
| `status.atProvider` | A field and everything under it. |
| `status.conditions.?type=Ready` | The element of a list whose `type` is `Ready`. |
| `status.loadBalancer.ingress.?ipMode=VIP.ip` | One field of such an element. |
| `status.conditions.*.status` | A field of every element. |
| `metadata.annotations.example~1com/zone` | A key containing a dot, written `~1`. |

A path is not limited to `status`: `spec.clusterIP` of a Service, which the cluster assigns, is as good a path. A path the resource does not have is left out, without an error.

### Filters

`where` and `whereData` are ConfigHub's own filters, the ones `cub unit list` takes as `--where` and `--where-data`, and ConfigHub evaluates them. A filter is clauses joined by `AND`; there is no `OR` and there are no parentheses.

`where` filters on the Unit:

```yaml
where: Labels.Tier = 'edge'
where: Annotations ? 'example.com/observe'      # the Unit has this annotation
where: Space.Slug LIKE 'prod-%'
```

`whereData` filters on what the Unit holds:

```yaml
whereData: spec.type = 'LoadBalancer'
```

It selects Units, not resources: in a Unit that holds several resources of the rule's type, all of them are observed when one matches.

To see what a rule would cover, ask ConfigHub the same question:

```sh
cub unit list --space '*' --resource-type v1/Service \
  --where "TargetID = '<target id>'" --where-data "spec.type = 'LoadBalancer'"
```

## What is written

Each observed resource has its own Unit in the observed Space.

**Its name** is `<kind>.<namespace>.<name>` in lower case: `certificate.traefik.int-wildcard`, or `nodepool.general` for a cluster-scoped resource. When a kind of the same name in another API group has taken that name, the Unit gets its group after the kind: `cluster.cluster.x-k8s.io.default.prod`. A resource keeps its Unit when its `apiVersion` moves to another version of the same group. If both names are taken by other resources, the resource is not written and k8sbot says so in its log.

**Its data** is AppConfig/YAML, so it is in no Release: the resource's `apiVersion`, `kind`, `metadata.name` and `metadata.namespace`, the selected fields at the place they have in the resource, and a `configHub` section, which is how ConfigHub names an AppConfig/YAML Unit's contents. Its `configSchema`, the Unit's resource type, is the resource's type with `/status` after it, as `v1/Service/status`, so a Trigger or a `where` that selects Units by the resource's own type, `v1/Service`, does not take the observed Unit for the one that declares the resource. Its `configName`, the resource name, is `<namespace>/<name>`, as ConfigHub names a Kubernetes resource, and `/<name>` for a cluster-scoped one.

For a Service with

```yaml
status:
  loadBalancer:
    ingress:
      - hostname: private.example.ts.net
      - ip: 100.64.0.7
        ipMode: VIP
```

and the path `status.loadBalancer.ingress.?ipMode=VIP.ip`, the Unit holds

```yaml
configHub:
  configName: traefik/traefik-private
  configSchema: v1/Service/status
apiVersion: v1
kind: Service
metadata:
  name: traefik-private
  namespace: traefik
status:
  loadBalancer:
    ingress:
    - ip: 100.64.0.7
      ipMode: VIP
```

Of a list a path reaches into, only the selected elements are kept, as a list. An element picked by `?key=value` keeps that key, here `ipMode`, though the path asked for `ip` alone. That is what lets the same path select the value in the observed Unit, which a Link reading it needs.

**Lists of conditions** are tidied, so that a Revision of an observed Unit means a selected field changed:

- `lastTransitionTime`, `lastHeartbeatTime`, `lastUpdateTime`, `lastProbeTime` and `observedGeneration` are left out of every condition.
- The list is ordered by condition type, whatever order the controller wrote it in.

A list counts as conditions when each element is a map with a `type` no other element has.

**Its labels and annotations** say what it mirrors:

| | |
|---|---|
| Label `ObservedBy` | `k8sbot` |
| Labels `ObservedSpace`, `ObservedUnit` | The Space and Unit that declare the resource, by slug. |
| Labels `ObservedKind`, `ObservedNamespace` | The resource's kind and namespace. |
| Annotations `confighub.com/observed-space-id`, `confighub.com/observed-unit-id` | The same Space and Unit, by ID. |
| Annotation `confighub.com/observed-resource` | The resource, with its type: `cert-manager.io/v1/Certificate traefik/int-wildcard`. |

## When it is written

- After the object has been quiet for 5 seconds, so that a controller's burst of updates is one read.
- Only when the selected fields differ from what the Unit holds. A change to a field no path selects writes nothing.
- At most every 30 seconds per resource, or every `minInterval` the rule sets. A change within the interval is written when it is up, as the object then is. A rule for status that nobody acts on minute by minute, such as a VerticalPodAutoscaler's recommendation, can set `minInterval: 1h` or more.
- When only quantities changed, each by less than the rule's `tolerance` (5% unless the rule sets it) from what was last written, not until the rule's `maxAge` (an hour unless set) has passed since that write, or a larger change comes first. A quantity is a string Kubernetes reads as one, such as `442m`, `250Mi` or `977035968`. Status a controller recomputes continuously, as the recommender does a VerticalPodAutoscaler's bounds every minute, would otherwise make a Revision each time it moves at all. Any other change, to a condition, a count or a string, is written as soon as it is seen.
- Not at a restart, for an object that has not changed, or has changed within the tolerance: k8sbot compares with the Unit first.

So the Revisions of an observed Unit are the history of the selected fields: `cub revision list` shows when a certificate was renewed or an address changed.

A new rule, or a new resource under a rule, is picked up within a minute, or at once after a Release is published to the Target. When the file names another Space, every observed resource is written there at once; the Units in the earlier Space stay as they were.

## Using what was observed

Read it:

```sh
cub unit data --space my-cluster-observed certificate.traefik.int-wildcard
cub unit list --space my-cluster-observed --where "Labels.ObservedKind = 'Certificate'"
cub unit list --space my-cluster-observed --where "Labels.ObservedSpace = 'my-app'"
```

Filter on it, across everything observed:

```sh
cub unit list --space my-cluster-observed \
  --where-data "status.conditions.?type=Ready.status != 'True'"
```

Link from it: an observed Unit is a Unit like any other, so a Link can read one of its fields into other configuration, with the path that selected it, such as `status.loadBalancer.ingress.?ipMode=VIP.ip`.

## Limits

- **Only the cluster k8sbot runs in.** Under Argo CD hub and spoke, or Sveltos, a resource delivered to another cluster is not observed.
- **Only resources a Unit declares.** What a controller creates underneath, such as the Pods of a Deployment, is not in any Unit and is not observed.
- **One cluster per observed Space.** Observed Units are named after the resource on its cluster.
- **At most 500 resources per k8sbot.** The rest are named in its log and skipped.
- **Secrets are never observed.** A rule for them is refused when the file is read, however it is spelled; a watch of them is refused by what the cluster maps the type to; and a Secret is not written to a Unit. This is about the Kubernetes Secret type: k8sbot cannot tell that some other resource carries a credential in a field, so select paths with that in mind.
- **Nothing is removed.** The Unit of a resource that was deleted, or is no longer observed, stays as it last was.
- **A resource that moves to another Unit** keeps its observed Unit, whose `ObservedSpace` and `ObservedUnit` labels then name the Unit it moved from.
- **Best-effort.** Like live status, observing never stops k8sbot from syncing: a failure is logged and tried again.

## What k8sbot logs

| Line | Meaning |
|---|---|
| `observing enabled, reading <file>` | At start: `OBSERVE_CONFIG_FILE` is set. |
| `observe: <file>: names no space or no rule under observe; nothing is observed` | The file is as shipped. Set `space` and add a rule. |
| `observe: watching <Kind> <name> of <space>/<unit>` | A rule covers this resource and its watch started. |
| `observe: created <space>/<unit> for …`, `observe: wrote <space>/<unit> from …` | An observed Unit was created, or written because the selected fields changed. |
| `observe: stopped watching …` | No rule covers the resource any more. |
| `observe: reading what to observe failed, keeping the N current watches: …` | The file could not be read or understood, or ConfigHub could not be asked. The reason follows. |
| `observe: rule for <type>: listing its units failed: …` | ConfigHub refused the rule's `where` or `whereData`. The other rules still apply. |
| `observe: cannot watch …: the cluster does not serve <type>` | The type is not installed on the cluster. Tried again every minute. |
| `observe: watch of … failed (k8sbot needs get, list and watch on <resource>)` | The ClusterRole does not grant the type. Logged once per resource. |
| `observe: the observed space "<slug>" does not exist, or k8sbot's identity cannot view it` | Create the Space, or grant k8sbot on it. |
| `observe: … not observed: this k8sbot already observes 500 resources` | The limit. |
| `observe: … is not written: the units … both mirror other resources` | Both names an observed Unit could have are taken by other resources. Rename or remove one of those Units. |

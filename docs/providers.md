# Providers

Providers are where Obsidian's routes, default route and webhooks come from. Without any configuration there is
one provider, `api`: the command line flags and the [REST API](api.md). Further providers read a file, fetch a
URL, or discover servers in Kubernetes or Docker, and keep Obsidian up to date as they change.

| Type | Source | Typical use |
|---|---|---|
| `api` | `--mapping`, `--default`, the webhook flags, and the REST API | Tools that push routes, such as the Kobblestone operator |
| `file` | A JSON file, reread when it changes | GitOps: routes in a ConfigMap |
| `http` | A JSON document fetched from a URL at an interval | A hosting panel that knows which servers exist |
| `kubernetes` | Services with annotations for an instance | Servers in Kubernetes |
| `docker` | Containers with labels for an instance | Docker Compose and homelabs |
| `kobblestone` | The [Kobblestone](https://kobblestone.io) `Route`s of a `Router` | Routers run by the Kobblestone operator |

Pull-based providers fix what pushing routes through the API can't: every replica reads the same routes, and
they survive restarts and rollouts.

## Configuring providers

`--providers-config` names a JSON file that lists the providers:

```json
{
  "providers": [
    {"name": "api", "type": "api"},
    {"name": "gitops", "type": "file", "file": {"path": "/etc/obsidian/routes.json"}},
    {"name": "public", "type": "kubernetes", "kubernetes": {"instance": "public", "namespaces": ["minecraft"]}},
    {"name": "events", "type": "kubernetes", "kubernetes": {"instance": "public", "namespaces": ["events"]}}
  ]
}
```

- **The order is the priority.** When several providers claim the same hostname, the default route or a webhook
  id, the one listed first wins. Here, a route set through the API overrides the same hostname from the file,
  and the file overrides Kubernetes.
- **A type can be configured several times**, each time with its own settings, like the two `kubernetes`
  providers above. Only `api` can be configured once, since there is one REST API.
- **`name`** identifies the provider in logs and as the `source` of routes in the API. It is required when a type
  is configured more than once, and defaults to the type otherwise. Names are 1-63 lowercase letters, digits and
  `-`.
- **Only the settings block of the provider's own type** is allowed, such as `"file": {...}` for `"type": "file"`.

Without `--providers-config`, the configuration is `{"providers": [{"type": "api"}]}`, which is how Obsidian
behaves without providers.

Obsidian checks the file at startup and refuses to start if it is invalid. Changes to the providers config itself
need a restart; changes to the sources the providers watch don't.

### Without the api provider

Leave `api` out to make the configured sources the only source of truth. The REST API is then read-only: reads
work, and every change answers `405` with the code `read_only`, including the mc-router compatible endpoints.
`--mapping`, `--default` and the webhook flags belong to the `api` provider, so they are not allowed then.

## When a source fails

A provider that cannot read its source keeps the routes it last read successfully: a broken file, an unreachable
URL or a Kubernetes API outage never removes routes. The error is logged once, and the provider keeps retrying.

Obsidian reports not ready on `/healthz` until every provider has read its source once, so in a rollout a new
pod receives no players before it knows its routes. A `file` provider whose file is missing at startup keeps the
instance not ready.

## File

```json
{"name": "gitops", "type": "file", "file": {"path": "/etc/obsidian/routes.json", "interval": "2s"}}
```

| Setting | Default | Description |
|---|---|---|
| `path` | (required) | The JSON file to read |
| `interval` | `2s` | How often the file is checked for changes |

The file contains routes, a default route and webhooks; every field is optional:

```json
{
  "routes": {
    "srv1.example.com": "10.0.0.5:25565",
    "srv2.example.com": {"backend": "srv2.minecraft.svc.cluster.local", "wake": {"hold": "25s"}}
  },
  "default": "10.0.0.7:25565",
  "webhooks": [
    {"id": "stats", "url": "https://hooks.example.com/minecraft", "logins_only": true}
  ]
}
```

A route, and the default route, is a backend, or an object with the `backend` and the route options `sleep` and
`wake` ([Sleep and wake](sleep.md)). Backends and webhooks have the same format as in the [REST API](api.md)
and [webhooks](webhooks.md). The file is checked as a whole: if any entry is invalid, or the file has an unknown
field, none of it is used and Obsidian keeps the previous version.

The file is checked by polling rather than file system notifications, which works for files mounted from a
Kubernetes ConfigMap: the kubelet updates those by replacing a symlink, which notifications on the file miss.
ConfigMap updates reach the pod after up to a minute or two, depending on the kubelet.

## HTTP

```json
{"name": "panel", "type": "http", "http": {
  "url": "https://panel.example.com/obsidian/routes.json",
  "interval": "30s",
  "headers": {"Authorization": "Bearer secret"}
}}
```

| Setting | Default | Description |
|---|---|---|
| `url` | (required) | `http://` or `https://` URL that returns the document |
| `interval` | `10s` | How often the URL is fetched |
| `headers` | | Headers sent with every request, for example for authentication |

The URL returns the same document as a [file](#file), with status `200`, at most 8 MB. Like a file, it is used
only if it is valid as a whole. Requests time out after 10 seconds.

## Kubernetes

The `kubernetes` provider routes to Services that carry annotations for an **instance name**:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: srv1
  namespace: minecraft
  annotations:
    public.obsidian.kobblestone.io/hostnames: srv1.example.com,play.example.com
    internal.obsidian.kobblestone.io/hostnames: srv1.lan
spec:
  ports:
    - name: minecraft
      port: 25565
```

A provider with the instance `public` routes `srv1.example.com` and `play.example.com` to
`srv1.minecraft.svc.cluster.local:25565`; one with the instance `internal` routes `srv1.lan` there. Any other
instance ignores the Service. That way several Obsidian deployments, such as a public and an internal one, can
watch the same Services, and each gives them its own hostnames.

```json
{"name": "public", "type": "kubernetes", "kubernetes": {
  "instance": "public",
  "namespaces": ["minecraft"],
  "labelSelector": "app.kubernetes.io/part-of=minecraft",
  "clusterDomain": "cluster.local"
}}
```

| Setting | Default | Description |
|---|---|---|
| `instance` | `default` | Instance name in the annotation keys, a DNS label |
| `namespaces` | (all) | Namespaces to watch |
| `labelSelector` | | Only watch Services matching this [label selector](https://kubernetes.io/docs/concepts/overview/working-with-objects/labels/#label-selectors), which saves memory and traffic in large clusters |
| `clusterDomain` | `cluster.local` | Cluster domain in the backend names |

### Annotations

All keys start with `<instance>.obsidian.kobblestone.io/`:

| Annotation | Description |
|---|---|
| `hostnames` | Hostnames routed to the Service, comma-separated |
| `port` | Port of the Service to route to: a number, or the name of one of its ports |
| `default` | `"true"` makes the Service the default route |
| `sleep-after` | The routes' `sleep.after` option, a duration such as `"10m"` |
| `wake` | `"true"` enables the `wake` option with its defaults |
| `wake-hold`, `wake-message` | The `wake` option's settings; each of them enables `wake` |
| `offline-motd` | The routes' `offline_motd`, the server list text while the server is not up ([Offline MOTD](sleep.md#offline-motd)) |

Without `port`, Obsidian uses the port named `minecraft`, else the Service's only port. A Service with several
ports and none named `minecraft` needs the annotation, so players are never sent to a port such as RCON by
guess. A Service with invalid annotations is skipped with a warning, and the other Services keep working.

When two Services claim the same hostname, or both want to be the default route, the older Service wins and a
warning names both.

### Permissions

The provider uses the Kubernetes API with the pod's service account, which needs `get`, `list` and `watch` on
`services`: a Role in each watched namespace, or a ClusterRole without `namespaces`. The pod must mount its
service account token (`automountServiceAccountToken`); without it, Obsidian refuses to start.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: obsidian
  namespace: minecraft
rules:
  - apiGroups: [""]
    resources: [services]
    verbs: [get, list, watch]
```

## Docker

The `docker` provider routes to running containers with labels for an instance name, with the same keys as the
Kubernetes annotations:

```yaml
# compose.yaml
services:
  obsidian:
    image: ghcr.io/kobblestoneio/obsidian:0.3.0
    command: ["--providers-config", "/etc/obsidian/providers.json"]
    ports: ["25565:25565"]
    # The image runs as an unprivileged user; give it the group that owns the Docker socket.
    # Find it with: stat -c %g /var/run/docker.sock
    group_add: ["988"]
    volumes:
      - ./providers.json:/etc/obsidian/providers.json:ro
      - /var/run/docker.sock:/var/run/docker.sock:ro
  srv1:
    image: itzg/minecraft-server
    environment: {EULA: "TRUE"}
    labels:
      default.obsidian.kobblestone.io/hostnames: srv1.example.com
```

```json
{"providers": [{"type": "docker", "docker": {"network": "minecraft_default"}}]}
```

| Setting | Default | Description |
|---|---|---|
| `instance` | `default` | Instance name in the label keys |
| `socket` | `/var/run/docker.sock` | Docker Engine socket |
| `network` | | Network to reach containers on; required for containers on several networks |

The backend is the container's address on that network, at the port from the `port` label (a number) or 25565.
Obsidian must be on the same network. Compose names a project's default network `<project>_default`, so the
example above, in a directory named `minecraft`, uses `minecraft_default`. It follows container starts and stops through Docker's events, and lists
the containers again every minute in case it missed one.

Access to the Docker socket gives full control over the host's containers. Mount it read-only, and only into
Obsidian.

## Kobblestone

The `kobblestone` provider routes the [Kobblestone](https://kobblestone.io) `Route`s attached to a `Router`:

```json
{"name": "routes", "type": "kobblestone", "kobblestone": {"router": "my-router"}}
```

| Setting | Default | Description |
|---|---|---|
| `router` | (required) | Name of the Kobblestone `Router` |
| `namespace` | the pod's namespace | Namespace of the `Router` and its `Route`s |

A `Route` belongs to the Router named in its `spec.parentRef.name`, in its own namespace:

```yaml
apiVersion: kobblestone.io/v1alpha1
kind: Route
metadata:
  name: srv1
  namespace: minecraft
spec:
  parentRef:
    name: my-router
  hostname: srv1.example.com
  backendRef:
    kind: Server
    name: srv1
status:
  hostname: srv1.example.com
  backend: srv1.minecraft.svc.cluster.local:25565
  wake:            # optional
    hold: 25s
```

Obsidian routes the hostname and backend from the `status`, which the Kobblestone operator writes once it has
accepted the hostname for the Router and resolved the backend (a `Server`, `Network`, `Router` or `Service`). So
Obsidian routes exactly what the operator accepted, and leaves the Router's configuration and the meaning of
backends to Kobblestone. A `Route` without a status yet is not routed. When two `Route`s have the same hostname,
the older one wins and a warning names both.

`status.wake`, when present, is the route's `wake` option ([Sleep and wake](sleep.md)); the operator sets it for
servers that hibernate. A malformed `status.wake` is ignored with a warning, and the route is still routed.

The pod's service account needs `get`, `list` and `watch` on `routes.kobblestone.io` in the namespace. This
provider reads the `v1alpha1` API, which can still change between Kobblestone releases.

## In the REST API

Reads show the merged result of all providers, and each route, the default route and each webhook has a
`source`, the name of the provider it comes from:

```json
{"hostname": "srv1.example.com", "backend": "srv1.minecraft.svc.cluster.local:25565", "source": "public", "status": {...}}
```

Changes through the API belong to the `api` provider:

- `PUT` creates or replaces the `api` provider's entry. Whether it is used depends on the provider order: with
  `api` first, it overrides the same hostname from every other provider.
- `DELETE` of an entry that comes from another provider answers `409` with the code `managed_by_provider`:
  change it at its source.
- `PUT /api/v1/routes` replaces the `api` provider's routes, not the routes of other providers.

See the [REST API](api.md) for details.

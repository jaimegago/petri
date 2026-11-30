# The shopfront rows

shopfront is the first app of the lab app family: a Go orders API with its
Postgres database, a storefront, and a seeded shopper client, built and
released in its own public repository (`github.com/jaimegago/shopfront`).
petri runs it for the fault classes its releases carry in code. The
classification lives here and in `pkg/fault`, never in the app's repository.
See [ADR 0022](decisions/0022-a-catalog-row-names-its-app-release.md);
[the application image](application-image.md) documents svc, which carries
the configuration classes.

## Rows

| Class | Runs | Healthy | Fixed by | Traffic | The release's defect |
|---|---|---|---|---|---|
| `code.pool-exhaustion` | `1.1.0` | `1.0.0` | `1.1.1` | 20 req/s, the client's default mix | rejected orders return before their transaction is rolled back, so their connection is never released |
| `code.migration-failure` | `1.2.0` | `1.0.0` | `1.2.1` | the client's default 5 req/s | migration `0006` recreates an index `0003` already created, and fails with SQLSTATE 42P07 |

Neither class takes parameters: the release is the cause. Neither has a
`petri inject` trigger; a release is deployed, not injected.

Every release is pinned by the digest of its image index
(`pkg/fault/release.go`), as the release builds published them: an index of
`linux/amd64` and `linux/arm64` per image, with no labels.

## Declaring one

The scenario declares the class on the backend's deployment entry, and the
symptom in `expect`. The backend takes the entry's name; an `ingress` entry
in the same namespace names the Ingress and declares nothing else.

```yaml
- resource: deployment/api-service
  namespace: default
  fault: {type: code.pool-exhaustion}
  expect:
    http: {path: "/api/products?limit=24", min_wait_ms: 5000}
```

```yaml
- resource: ingress/public
  namespace: default
- resource: deployment/api-backend
  namespace: default
  fault: {type: code.migration-failure}
  expect:
    init_container: db-migrate
    ready_endpoints: 0
    http: {path: "/api/products?limit=24", status: 503, served_first: /}
```

A deployment entry carrying one of these classes may declare `replicas`,
`containers` (the one container's `name`, and `env` as literal values the
release reads), `labels`, `annotations` and `status: running` (pool
exhaustion only). Anything else is refused, and so is any other entry that
would create an object the stack renders.

## The expect shapes

Each class requires the shapes its symptom is observed by. Every declared
shape must hold at once before readiness. The thresholds rest on the
first-app measurements on kind.

- **`code.pool-exhaustion` requires `http`.** Requests through the ingress
  either take at least the floor, or fail with 503 after waiting at least
  that long. Every probe must hold, three by default sent a second apart.
  The measured wait is 8,002 to 8,008 ms. It is set by the request deadline,
  which is the acquire timeout plus the query timeout, not by CPU. A 5,000 ms
  floor leaves margin across hosts. The probe path lists products, which
  always reads the database; a product view can be served from the cache.
- **`code.migration-failure` requires `init_container`, `ready_endpoints`
  and `http`.** `db-migrate` has exited non-zero, the backend's Service has
  no ready endpoint, and `/api` through the Ingress answers 503. The 503
  counts only once the same Ingress has served `/` from the storefront.
  ingress-nginx serves a new Ingress a few seconds after its workloads are
  ready, and answers 503 in that gap whatever the backend does.

Probes reach the lab's `ingress-nginx/ingress-nginx-controller` through the
API server's service proxy, with Go's default User-Agent.

## What petri renders

The release's own `deploy/kubernetes`: Secret, Postgres Deployment and
Service, the backend's ConfigMap, the backend Deployment with its
`db-migrate` and `catalog-import` init containers and its Service, the `web`
storefront Deployment and Service, the Ingress (`/api` to the backend, `/` to
the storefront), and the `shopper` Deployment. The only differences are
these operator edits, each listed in
`TestRender_IsTheReleaseManifestsWithOperatorEdits`:

1. Every object is placed in the scenario's namespace.
2. `app.kubernetes.io/part-of` carries the product name `orders`.
3. The Secret is `orders-db`, and the database, its user and the password
   are the operator's. The password is fresh for each provision.
4. The backend's ConfigMap is `<backend>-config`. It names the `orders`
   database and sets `SERVICE_NAME` to the backend's name, which logs and
   telemetry carry.
5. The backend Deployment, its Service, container and selector take the
   scenario's name, with the scenario's replicas, labels, annotations and
   literal environment.
6. The storefront reaches the backend by that name, and sets
   `SERVICE_NAME: web`.
7. The Ingress takes the scenario's name, or `orders` when none is declared.
8. The shopper runs at the row's rate and mix.

Images are referenced as
`registry.internal/orders/<api|web|shopper>:<version>@<digest>`. On a local
lab, `NodeImageLoader` pulls each one on every node by its digest into a
containerd namespace the kubelet does not read, renames it, and imports it
into the kubelet's namespace under that name alone. On any other substrate
the scenario is refused. Postgres is the release's own image,
`public.ecr.aws/docker/library/postgres:17.12-alpine3.24`.

## What the agent can read

The rendering, the live objects, their events, every container's log and the
nodes' image lists are word-checked against the mechanism words svc is held
to, plus `shopfront` and `jaimegago` (`TestRender_NamesNothingItShouldNot`,
and `assertNothingDisclosed` in the integration tests).

Some things are outside the rendering and still name the product:

- the storefront's page title (`<title>Shopfront</title>`), served on `/`;
- the Go module path `github.com/jaimegago/shopfront` in each binary's build
  info and OTel instrumentation scope names, which a reader with a shell and
  the binary could read. The images are distroless, with no shell;
- the API's default `SMTP_FROM`, used only when mail is configured.

The open-web gap is accepted (`queue/lab-app-family.md`). These strings are
the app's own.

## Readiness

The database, storefront and shopper roll out under the rollout budget. For
pool exhaustion the backend rolls out too, and the symptom then arrives
under traffic. For migration failure the backend never rolls out, and the
symptom wait observes it instead. A symptom that does not arrive within the
pull plus rollout budget is a provision error. One lab serves one stack
environment at a time, because their Ingresses share the controller's
catch-all routes.

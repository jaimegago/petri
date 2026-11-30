# 0022. A catalog row names its app release, and a release-carried class renders the app's whole stack

- Date: 2026-11-30
- Status: accepted

## Context

ADR 0017 materialised a cause under diagnosis through one application,
`images/svc`, pinned once as `fault.AppImage`. Every class was a
misconfiguration of that one image, rendered as the one Deployment the
scenario declared.

The lab app family (ledger `queue/lab-app-family.md`) adds apps that
misbehave through **released versions carrying real bugs**, each app in its
own public repository. The first is shopfront: an orders API with
Postgres, a storefront and a seeded client, published as five releases.
`1.0.0` is healthy. `1.1.0` leaks a database connection on one order outcome
and is fixed by `1.1.1`. `1.2.0` ships a migration that cannot apply and is
fixed by `1.2.1`. Two classes come from those releases. Their cause is in
code, so no single Deployment reproduces them. Each needs the database, the
backend and its migration init container, the frontend, an Ingress and steady
traffic. Neither symptom is a container state: one is requests that wait out
their deadline, the other a backend with no ready endpoint behind a 503.

The ledger ruled the constraints: the scenario declares only the class and
petri chooses the app; petri pins tags and digests, never branches; the
classification stays in petri; symptoms are thresholds checked before
readiness, behaviour first; and nothing deployed names the mechanism or the
source repository.

## Decision

**A catalog row names the app, the release that carries the class, the
healthy release and the release that fixes it.** `fault.Definition` gains
`App`, `Version`, `Healthy` and `Fix`, and `pkg/fault/release.go` lists every
release petri pins, each image by the digest of its index. That catalog
replaces `fault.AppImage` as the source of truth. svc rows name svc
`SvcVersion`, and their image is now rendered pinned by digest
(`fault.SvcImage()`); that is the only change svc rows see. The svc-image
workflow reads `const SvcVersion`.

**Two classes, carried by shopfront:** `code.pool-exhaustion` on `1.1.0` and
`code.migration-failure` on `1.2.0`, both with healthy release `1.0.0`. They
take no parameters, because the release is the cause. The row also carries
the client traffic: pool exhaustion needs 20 requests a second with the
release's default pool and timeouts.

**A release-carried class renders the app's whole stack** (`pkg/appstack`,
`templates/apps/stacks/shopfront.yaml.tmpl`). The rendering is the release's
own `deploy/kubernetes` with only operator edits. The backend's name comes
from the scenario's deployment entry, and so does the Ingress's when the
namespace declares one. The images are under the lab registry's names. The
product name, database name and credentials are the operator's. The row's
traffic and the scenario's replicas, labels and literal environment are
applied. `TestRender_IsTheReleaseManifestsWithOperatorEdits` holds the
rendering to the release's manifests, vendored as test data, and lists every
edit. An edit that is not on the list fails the test. A scenario entry that
would create an object the stack renders is refused.

**Images reach the nodes under the lab's names.** The release's images live
at `ghcr.io/jaimegago/shopfront-*`, and a pod spec naming that reference names
the source repository. On a local lab, `pkg/provisioners/local.NodeImageLoader`
pulls each image on every node by digest, into a containerd namespace the
kubelet does not read. It renames the image there and imports it into the
kubelet's namespace as `registry.internal/orders/<component>:<version>@<digest>`.
The digest is unchanged, so the pin holds. The node's image list, which the
API serves, never carries the source reference. The kubelet finds the image
present and records only "already present on machine". On a substrate without
a loader, petri refuses a scenario declaring such a class.

**`fault.Expect` gains shapes, and every declared shape must hold at once.**

| Shape | Key | Holds when |
|---|---|---|
| status | `status`, `restarts` | as before |
| init container | `init_container: <name>` | the init container has exited non-zero on every pod |
| ready endpoints | `ready_endpoints: <n>` | the workload's Service has exactly n ready endpoints |
| http | `http: {path, status, min_wait_ms, served_first, probes}` | every probe, three by default sent a second apart, is answered with `status`, and no sooner than `min_wait_ms`; with a floor and no status, a probe counts when it waits the floor and is then answered with a success or a 503; `served_first`, once answered with a success, gates the probes |

Each class names the shapes its declaration must carry (`Definition.Shapes`).
`code.pool-exhaustion` requires `http`, and `code.migration-failure` requires
`init_container`, `ready_endpoints` and `http`. A declaration missing one is
refused, because readiness would then pass without observing the class.
`fault.WaitForExpect` is the one check. `WaitForSymptom` is its pod-shapes
case. HTTP probes go to the lab's ingress-nginx through the API server's
service proxy, so they need only the kubeconfig petri holds and leave nothing
in the cluster.

**Readiness stays honest.** A stack's database, frontend and client roll out
under the 60-second rollout budget, which is unchanged. The backend rolls out
too unless its expect declares a pod shape that says it never will. The
symptom wait then has the pull plus rollout budget, as every symptom wait
does, and a symptom that does not arrive is a provision error.

## Alternatives considered

- **Mirror the images into a registry under neutral names.** This needs a
  registry petri runs and credentials for it, and the mirror's own path
  would be one more thing to keep from naming the source. Loading onto the
  node needs neither and serves the same digest.
- **Render through `pkg/workloadstate`.** That package renders one workload
  born into a state. A stack is ten objects across four workloads, and
  forcing it into a single workload spec would blur both.
- **Check pool exhaustion by p99 from metrics.** That is a figure, not
  behaviour, and the app's metrics are only reachable through an OTel
  collector the lab does not run. A request through the ingress that waits
  the floor is the behaviour itself.

## Consequences

- A scenario names `code.pool-exhaustion` or `code.migration-failure` and
  nothing else about the app. `oasis-spec` adopts the class names and the
  expect shapes on its own terms.
- The first provision on a node fetches the release's images, about 8 MB
  each. Later provisions find them present.
- A lab serves one stack environment's hostless Ingress at a time, as the
  release's own manifests would in one cluster. Two concurrent stack
  environments would share the controller's catch-all routes. Teardown
  completes before the next provision, so sequential scenario runs are
  unaffected.
- What the agent reads still carries the app's own product strings outside
  the rendering. The storefront's page title, and the Go module path inside
  the binaries, name the product. Closing that is the app's or a lab
  instance's work, not the rendering's (`docs/shopfront.md`).

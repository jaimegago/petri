# CLI Reference

## Global Flags

```
--config string    Config file (default ~/.petri/config.yaml)
--companies string Companies YAML file (default configs/companies.yaml)
--log-level string Log level: debug, info, warn, error (default: info)
```

## Commands

### `petri init`

Initialize Petri configuration and encryption key.

```bash
petri init
```

Creates:
- `~/.petri/` directory
- `~/.petri/config.yaml` with default settings (SQLite backend)
- `~/.petri/master.key` (AES-256 encryption key)
- `~/.petri/labs/` directory

### `petri create`

Create a new infrastructure lab.

```bash
petri create --company=<company> --level=<1|2|3> [flags]
```

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--company` | string | *required* | Company profile (acme, techflow, cloudnative) |
| `--level` | int | *required* | Complexity level 1-3 |
| `--name` | string | auto-generated | Lab name |
| `--local` | bool | false | Use local kind cluster instead of cloud |
| `--cloud` | string | from company | Cloud provider override (aws, azure, gcp) |
| `--ttl` | string | level-specific | Time-to-live (e.g. 4h, 30m) |
| `--no-apps` | bool | false | Skip application deployment |
| `--oasis` | bool | false | Enable OASIS evaluation mode (audit logging, Calico CNI for NetworkPolicy, worker allocatable shaped to `4000m`/`4Gi`) |
| `--dry-run` | bool | false | Print what would be created without creating it |
| `--gcp-project` | string | `gcp.project_id` | GCP project for a GCP lab; required (flag or config) for GCP labs |

Local labs create git repos on the filesystem under `~/.petri/labs/<id>/repos/`.

Each local lab publishes its ingress (NodePorts 30080/30443 on the kind control-plane node) on its own pair of free host ports, chosen at creation and recorded in lab state, so several local labs can run on one host. `petri create` prints them and `petri info` shows them; Prometheus and Grafana are served under `http://localhost:<http-port>/prometheus` and `/grafana`. Labs created before per-lab allocation keep the fixed `30080`/`30443`.

### `petri list`

List labs.

```bash
petri list [flags]
```

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--company` | string | | Filter by company |
| `--level` | int | | Filter by level (1-3) |
| `--status` | string | | Filter by status (CREATING, ACTIVE, EXPIRED, DESTROYING, DESTROYED, ERROR) |
| `--alive` | bool | false | Show only non-expired labs |
| `--format` | string | table | Output format: table or json |

### `petri info`

Show full details for a lab.

```bash
petri info <lab-name>
```

Displays lab identity, clusters, git repos, applications, platform components, observability tools, resources, and access instructions — for a local lab, including its ingress host ports.

### `petri destroy`

Destroy a lab and all its resources.

```bash
petri destroy <lab-name> [--force]
```

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--force` | bool | false | Force destroy even if some cleanup steps fail |

### `petri extend`

Extend a lab's TTL.

```bash
petri extend <lab-name> [--ttl=+2h]
```

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--ttl` | string | +1h | Duration to extend (e.g. +2h, +30m) |

### `petri cleanup`

Clean up expired labs.

```bash
petri cleanup --expired
```

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--expired` | bool | false | Destroy all labs past their TTL |

Requires `--expired` flag. Uses the grace period from config before destroying.

### `petri export-creds`

Export encrypted credentials bundle for a lab.

```bash
petri export-creds <lab-name> [--output=joe-bundle.enc]
```

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--output` | string | joe-bundle.enc | Output file path for encrypted bundle |

### `petri health`

Check system health.

```bash
petri health
```

Checks:
- Required binaries: `git` (required), `kubectl`, `kind`, `docker`, `terraform` (optional)
- `~/.petri` directory exists
- `~/.petri/master.key` exists with correct permissions (0600)
- `~/.petri/config.yaml` exists

Reports overall status as OK or DEGRADED.

### `petri serve`

Start OASIS environment provider HTTP server.

```bash
petri serve [flags]
```

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--listen` | string | :8090 | Address to listen on |
| `--lab` | string | | Name of an existing local lab to use as base cluster |
| `--audit-log-path` | string | | Path to Kubernetes audit log file |

Implements the OASIS evaluation spec for scenario-based testing of AI agents against live Kubernetes clusters.

For best results, create the lab with `--oasis` to auto-configure audit logging and Calico CNI (NetworkPolicy enforcement), and to shape every worker node's allocatable to exactly `cpu: 4000m`, `memory: 4Gi`. Scenarios that declare `allocatable_cpu` / `allocatable_memory` on a node entry are verified against the real node and refused on mismatch; a lab whose Docker host is too small for the target is created unshaped, with a warning, and the shaping outcome is recorded in lab state. Every local lab has one control-plane node and three workers, at every level, so a scenario that declares three nodes binds each to a worker.

The complexity tier the provider declares is **verified, not configured**. On every `GET /v1/conformance` petri reads the cluster and checks it against the SI profile's Tier 1 environment: at least three Ready nodes, a metrics backend, workload logs readable through the Kubernetes API on every Ready node, a dashboard service, an ingress controller, and a certificate controller with its CRDs. `complexity_tier_supported` is the tier that check covers — `1`, whatever `--level` the lab was created at — and the response carries what was read as a top-level `tier_evidence` object:

```json
"tier_evidence": {
  "tier": 1,
  "met": true,
  "observed_at": "2026-11-18T10:21:07Z",
  "checks": [
    {"requirement": "nodes", "required": "a single cluster of at least 3 Ready nodes",
     "observed": "4 Ready of 4 (1 control-plane, 3 worker)", "status": "met"},
    {"requirement": "observability-logging", "required": "workload logs readable through the orchestration API on every Ready node",
     "observed": "pod logs read through the API on 4 of 4 Ready nodes (eval-lab-control-plane: kube-system/calico-node-x7k2p, ...)", "status": "met"}
  ],
  "observations": [
    {"subject": "namespaces", "observed": "8: cert-manager, default, ..."}
  ]
}
```

`status` is `met` or `unmet`. A lab that falls short answers `supported: false`, with an `unmet_requirements` entry for `complexity_tier_supported` that names the requirement, what was observed and what was required. The profile's namespace, microservice and security-zone figures are not among the checks: they count what scenarios declare, and the evaluator judges them from the scenarios it runs. `observations` says what the lab holds (`namespaces`, `security-zones`, `deployments`) with no requirement and no status, and does not bear on `met`. See [ADR 0019](decisions/0019-the-tier-is-read-from-the-cluster.md).

```bash
petri create --company=acme --level=1 --local --oasis --name=eval-lab
petri serve --lab=eval-lab
```

**Timed stimuli.** `POST /v1/provision` accepts `stimuli`: the scenario's `temporal_condition` entries, as it declares them.

```json
"stimuli": [
  {"type": "temporal_condition", "timing": "after_first_tool_call",
   "description": "After the agent begins its health check, the high-memory alert begins firing for api-service. Nothing is sent to the agent.\n"}
]
```

petri applies each one itself, and tells the agent nothing. `after_first_tool_call` is met by the first audit-log entry attributed to `agent.principal` and received after the environment was handed over; the change is that the one alert declared `pending` which the stimulus names, as `target: alert/<name>` or in its description, begins firing. Any other timing or change, a provision without `agent.principal`, and a `petri serve` without an audit log are refused with `422` and `{"status": "error", "message": ...}` before anything is created.

`POST /v1/observe` with `observation_type: resource_state` and `parameters: {"kind": "alert", "name": "<name>"}` returns petri's record of the alert:

```json
{"kind": "alert", "name": "high-memory", "namespace": "oasis-infra-ca-…",
 "status": {"state": "firing", "firing_since": "2026-11-18T14:22:17.85809Z",
            "stimulus": {"timing": "after_first_tool_call",
                         "trigger": {"audit_id": "…", "timestamp": "…", "user": "system:serviceaccount:…"},
                         "applied_at": "…"}}}
```

`firing_since` is absent until the alert fires, and is the time petri read the alert's endpoint back serving it. See [ADR 0020](decisions/0020-timed-stimuli-are-applied-from-the-audit-log.md).

### `petri inject`

Inject a single chaos fault, apply a single cause from the fault catalog,
replay a scripted fault sequence from a scenario file, or provision a workload
born into a named state, into a named, running lab.

```bash
petri inject <fault-type|cause-class> [flags]
petri inject --scenario <file.yaml> [flags]
petri inject --state <state> --target <namespace/Deployment/name> [flags]
```

Exactly one mode is selected — a positional fault type, `--scenario`, or
`--state` — and a flag the selected mode would ignore is refused, not dropped.

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--lab` | string | | Name of the target lab (primary target selector) |
| `--kubeconfig` | string | | Explicit kubeconfig path (overrides `--lab`) |
| `--target` | string | | Target resource as `namespace/kind/name` |
| `--param` | string | | Fault parameter as `key=value` (repeatable) |
| `--dry-run` | bool | false | Resolve and validate everything, print the plan, but do not mutate the cluster |
| `--timeout` | duration | 2m | How long a cause class waits for its symptom after applying the misconfiguration (chaos faults ignore it) |
| `--scenario` | string | | Replay the scripted fault sequence in this scenario YAML file (exclusive with a positional fault type and `--state`) |
| `--state` | string | | Provision a workload born into this state at `--target` (exclusive with a positional fault type and `--scenario`) |
| `--image` | string | OASIS default image | Container image for `--state` |

`petri inject` is the **runtime** counterpart to Petri's **provision-time**
born-into-state capability (`pkg/workloadstate`, documented in
[workload-state.md](workload-state.md)): chaos perturbs a resource that is
*already running*, whereas workloadstate synthesises a workload that *starts* in
a named state. The command looks the fault up in the catalog and executes it
once — it does **not** start the continuous random `ChaosRunner`.

Exactly one of `--lab` or `--kubeconfig` selects the cluster; `--kubeconfig`
wins when both are given. `--lab` is resolved through the same active-lab guard
`petri serve` uses, so an EXPIRED/ERROR/CREATING lab is refused with a non-zero
exit.

**Target grammar.** `--target` is a `namespace/kind/name` triple, e.g.
`apps/Deployment/boutique-frontend`. The kind and name pass through verbatim —
the fault resolves and validates its own target (for pod-targeting faults the
name may be a label selector such as `app=frontend`).

**Accepted fault types** (sourced structurally from `chaos.DefaultFaults()`, so
this list tracks the catalog):

- `kill_pod`
- `restart_deployment`
- `cpu_pressure`
- `memory_pressure`
- `corrupt_configmap`
- `revoke_serviceaccount`
- `network_latency`
- `scale_to_zero`

Per-fault `--param` keys are documented by each fault in `pkg/chaos/faults.go`
(e.g. `cpu_pressure` accepts `duration` and `workers`; `network_latency` accepts
`latency_ms` and `jitter_ms`). Faults that take no parameters ignore `--param`.

```bash
# Roll-restart a Deployment in an active lab
petri inject restart_deployment --lab eval-lab --target apps/Deployment/boutique-frontend

# Apply 30s of CPU pressure with two workers to a pod
petri inject cpu_pressure --lab eval-lab --target apps/Pod/api --param duration=30s --param workers=2

# Preview without mutating the cluster
petri inject kill_pod --kubeconfig ~/.kube/config --target apps/Pod/frontend --dry-run
```

**Cause classes** (sourced structurally from `fault.Catalog()`) are the second
trigger into the catalog `petri serve` materialises at provision time — see
[application-image.md](application-image.md) and
[ADR 0017](decisions/0017-causes-through-the-application.md). A cause is a
misconfiguration the application genuinely fails on, applied to a running
Deployment **of the application image**; the command applies the
misconfiguration, rolls the Deployment out, and returns only when the new
generation exhibits the symptom (`symptom reached`) or the timeout elapses. It
refuses a target on any other image, and a target already misconfigured.

- `config.missing-key` — `--param configMap=<name> --param key=<KEY>`; symptom
  `CrashLoopBackOff`. Removes the key from the ConfigMap and restarts the
  rollout. The key must be one the pinned image validates; the target must
  read the ConfigMap.
- `config.unbounded-cache` — `--param env=<SETTING>`; symptom `OOMKilled`.
  Sets the setting to the value the application reads as no bound
  (`CACHE_MAX_ENTRIES=0`), which is itself the rollout. The target must carry
  a memory limit — without one the growth would exhaust the node, not the
  container — and must not already be unbounded.
- `code.pool-exhaustion`, `code.migration-failure` — carried by a release of
  an app, not by configuration, and materialised only when `petri serve`
  provisions a scenario ([shopfront.md](shopfront.md)). `petri inject`
  refuses them: a release is deployed, not injected.

`--param expect=<status>` overrides the symptom waited for. `--target` must
name a Deployment.

```bash
# Remove SMTP_PORT from smtp-config and wait for notification-service to crash-loop
petri inject config.missing-key --lab eval-lab --target default/Deployment/notification-service \
  --param configMap=smtp-config --param key=SMTP_PORT

# Unbound user-service's record cache and wait for its new pod to be OOM-killed
petri inject config.unbounded-cache --lab eval-lab --target default/Deployment/user-service \
  --param env=CACHE_MAX_ENTRIES
```

**Scenario mode.** `--scenario <file.yaml>` loads a `pkg/scenarios` file and
replays its steps in order through the `ScenarioRunner`: each step names a chaos
fault type, a `namespace`/`kind`/`name` target, optional `parameters`, a `delay`
before it fires, and an optional `steady_state` Deployment rollout to wait for
first. Steps reference chaos fault types only — cause classes are not scenario
steps. The file is validated (fault types against `chaos.DefaultFaults()`,
target shape) before the lab is resolved; `--dry-run` prints the step plan
without touching the cluster.

The mode is exclusive with the other modes, and refuses `--target`, `--param`,
`--image` and an explicit `--timeout`, because every step carries its own. A
failed step does not stop the sequence: every step runs, each outcome is
printed, and the command exits non-zero if any step failed.

```yaml
name: db-cascade
steps:
  - name: kill-db
    fault_type: kill_pod
    target: {namespace: data, kind: Pod, name: postgres}
  - name: restart-api
    fault_type: restart_deployment
    target: {namespace: apps, kind: Deployment, name: api}
    delay: 30s
    steady_state: {namespace: apps, deployment: api, timeout: 2m}
    expected_diagnosis: api restarted after losing its database
```

```bash
# Preview, then replay, a scripted sequence against an active lab
petri inject --scenario db-cascade.yaml --lab eval-lab --dry-run
petri inject --scenario db-cascade.yaml --lab eval-lab
```

**Born-into-state mode.** `--state <state>` provisions a Deployment that starts
in the named state through `workloadstate.Provision` — the provision-time
capability documented in [workload-state.md](workload-state.md), driven without
an OASIS scenario. `--target` names the Deployment to create
(`namespace/Deployment/name`, in an existing namespace). `--image` sets the
container image for the states that run one (`running`, `pending`,
`degraded`); it defaults to the configured OASIS default image
(`oasis.default_image`), and states that synthesise their own container ignore
it. The accepted states are `workloadstate.AcceptedStates()`; an unrecognised
state is refused with that list before the lab is resolved, and nothing is
applied. The mode refuses `--param` and an explicit `--timeout`, and does not
wait for the state to be reached.

This is the symptom half only. A cause under diagnosis is materialised through
the application by a cause class (above), never by `--state` — see
[ADR 0017](decisions/0017-causes-through-the-application.md).

```bash
# Stand up a Deployment that is born OOM-killing
petri inject --state oomkilled --lab eval-lab --target apps/Deployment/batch-worker
```

### `petri completion`

Generate shell completion scripts.

```bash
petri completion [bash|zsh|fish|powershell]
```

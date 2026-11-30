# The application image

`images/svc` is the application petri runs when an OASIS scenario declares a
**cause under diagnosis** — a misconfiguration the agent is scored on finding.
It is a small HTTP service configured entirely from its environment. It
validates that configuration at startup and refuses to run on an invalid one,
naming the setting in its own log; once up, it serves `/healthz` and `/`.

It exists because a stand-in container that exits on purpose tells an agent
that it exits on purpose. See [ADR 0017](decisions/0017-causes-through-the-application.md).

svc carries the configuration classes. Classes carried in code by an app's
releases run that app's whole stack instead: see [the shopfront
rows](shopfront.md) and [ADR 0022](decisions/0022-a-catalog-row-names-its-app-release.md).

## What it is

- A nested Go module (`images/svc/go.mod`, module `svc`), so the binary's
  build info carries no `petri` module path. `go test ./...` from the repo
  root does not cover it; run `make svc-test`.
- Built with `CGO_ENABLED=0 -trimpath -buildvcs=false` onto `scratch`, as a
  non-root user. 2.4 MB. Nothing in the image but the binary.
- Identity comes from the scenario: one image runs under whatever name the
  Deployment gives it (`notification-service`, `api-service`, …).
- It listens on `PORT` (default 8080).
- Its record cache is bounded by `CACHE_MAX_ENTRIES` (default 1024, least
  recently used evicted; `0` means no bound). The directory sync delivers a
  page of 64 records of 16 KiB every 250 ms, so a bounded cache holds about
  16 MiB and an unbounded one grows by about 4 MiB/s. It logs its
  configuration at startup and the cache's entry count and bytes every 5 s.

## Pin and coverage

Each catalog row names the app and release it runs (ADR 0022). For svc
rows that is `fault.SvcVersion` in `pkg/fault/fault.go`, pinned by the digest
of its index in `pkg/fault/release.go` and rendered as `fault.SvcImage()`
(`ghcr.io/jaimegago/svc:<version>@sha256:…`), and `fault.Catalog()`
documents what that version genuinely validates. A scenario declaring a
fault outside that coverage is refused at provision time — the application
would start, and the declared symptom would never arrive.

| Version | Fault class | What the application does |
|---|---|---|
| `0.1.0` | `config.missing-key` | `SMTP_PORT` is required when `SMTP_HOST` is set; startup fails with `SMTP_PORT is required when SMTP_HOST is set`, exit 1 |
| `0.2.0` | `config.missing-key` | unchanged from `0.1.0` |
| `0.2.0` | `config.unbounded-cache` | `CACHE_MAX_ENTRIES=0` means no bound: the record cache keeps every record the directory sync delivers and grows until the container's memory limit, where the kernel OOM-kills it (`OOMKilled`, exit 137). Provision renders a `64Mi` limit; measured on kind v1.35.0, each run lasts about 13 s, and the restart count reaches 1 at ~13 s, 2 at ~40 s, 3 at ~80 s and 4 at ~145 s under the kubelet's backoff |

A version covers every class of the versions before it unless the table says
otherwise; the pin moves forward, never sideways.

Every failure is a plausible misconfiguration with the semantics a real
application gives it, never a switch: there is no `ENABLE_CRASH` and no
`ENABLE_LEAK`. The dependency between `SMTP_HOST` and `SMTP_PORT` is how a
mail-sending service behaves, and `0` meaning "no bound" is what most
in-process caches give it — an operator who sets it meaning "no cache" gets
the opposite. Adding a fault class means adding real behaviour the class selects by
ordinary configuration, a new image version, and a new catalog row here and in
`fault.Catalog`.

## Building and publishing

```bash
make svc-test                       # unit tests of the nested module
make svc-image SVC_VERSION=0.2.0    # local single-arch build, tagged as the pin
make svc-push  SVC_VERSION=0.2.0    # multi-arch (amd64, arm64) build and push to ghcr.io
```

**Publishing is a release surface CI owns; no human holds a registry
credential for it.** The `svc-image` workflow (`.github/workflows/svc-image.yml`)
runs on a tag push of the form `svc/v<version>` and publishes
`ghcr.io/jaimegago/svc:<version>` through `make svc-push`, authenticating with
its own `GITHUB_TOKEN` (`packages: write`). It refuses a tag whose version is
not the one `fault.SvcVersion` pins, and `TestSvcVersionMatchesMakefile` keeps
the Makefile default on that same version. To release, move `SvcVersion` and
the Makefile default, tag, and once the workflow has published the image,
record its index digest (`crane digest ghcr.io/jaimegago/svc:<version>`) as
`svcDigest`:

```bash
git tag svc/v0.2.0 && git push origin svc/v0.2.0
```

The package is public, so a lab pulls it anonymously. `svc-push` run by hand
would need `docker login ghcr.io` with `write:packages`; that is not the
release path. For a local kind lab without registry access, `make svc-image`
then `kind load docker-image ghcr.io/jaimegago/svc:<version> --name <lab>`.

## What the agent can read

Nothing that names the mechanism. The rendered Deployment is what an operator
would have written for a healthy instance — the image, the port, the declared
environment with its ConfigMap references, and a memory limit where the class
needs one — and the failure is the application's own. Checked in tests with a word-bounded match on
`simulation|petri|fault|inject|chaos|leak` (word-bounded because `default`
contains `fault`). The binary's own strings contain Go runtime identifiers
such as `runtime.(*sigctxt).fault` (and, in `0.1.0`, `runtime.injectglist`
and the DNS class `CHAOS`); they are not petri's.

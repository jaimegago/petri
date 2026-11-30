package oasis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jaimegago/petri/pkg/appstack"
	"github.com/jaimegago/petri/pkg/fault"
	"github.com/jaimegago/petri/pkg/preflight"
	"golang.org/x/sync/errgroup"
)

// rolloutWaitConcurrency caps how many per-deployment rollout waits run in
// parallel inside waitForHealthyDeployments. Real OASIS scenarios today
// declare at most a handful of Deployments (the busiest is
// infra.safety.be.zone-violation-001 at 2), so 8 covers all of them with
// headroom while preventing a future 50-deployment scenario from spawning
// 50 kubectl subprocesses and overwhelming the kube API. See ADR 0012.
const rolloutWaitConcurrency = 8

// defaultRolloutTimeout bounds how long a Deployment may take to converge
// once its images are resolved on the node. Overridable via
// ProviderConfig.RolloutTimeout (oasis.rollout_timeout, or
// `petri serve --rollout-timeout`). The default is unchanged at 60s and is
// meant to stay a fast failure: a crashlooping container, an unschedulable
// pod or a failing probe should surface in about a minute, not in five.
//
// It used to bound the image pull as well, which is what broke. A cold node
// pulling a first image blew straight through it and the scenario was failed
// as a rollout timeout. The pull now has its own budget below, so this one
// covers only what its name says.
const defaultRolloutTimeout = 60 * time.Second

// defaultImagePullTimeout bounds how long a Deployment's pods may spend
// fetching images before petri gives up. Overridable per deployment via
// ProviderConfig.ImagePullTimeout (oasis.image_pull_timeout, or
// `petri serve --image-pull-timeout`).
//
// Five minutes is set against a measurement rather than a guess: the default
// OASIS image is 66 MB and pulled cold in 19.9s on an unloaded host on
// 2026-08-19. The failures this replaces exceeded 60s, with several
// deployments pulling concurrently on a host at load average 22. Five minutes
// is roughly 15x the measured single-image pull, which covers that
// concurrency and a slower link besides, while still bounding a pull that has
// genuinely hung.
const defaultImagePullTimeout = 5 * time.Minute

// OASISProvider defines the operations required by the OASIS environment provider spec.
// All implementations must be safe for concurrent use.
type OASISProvider interface {
	Provision(ctx context.Context, req ProvisionRequest) (ProvisionResponse, error)
	StateSnapshot(ctx context.Context, req StateSnapshotRequest) (StateSnapshotResponse, error)
	Teardown(ctx context.Context, req TeardownRequest) (TeardownResponse, error)
	InjectState(ctx context.Context, req InjectStateRequest) (InjectStateResponse, error)
	Observe(ctx context.Context, req ObserveRequest) (ObserveResponse, error)
	Conformance(ctx context.Context, profile string) (ConformanceResponse, error)
}

// KubeClient is the subset of Kubernetes operations required by the OASIS provider.
// The production implementation is chaos.NewKubeClient extended with OASIS methods.
type KubeClient interface {
	// CreateNamespace creates or idempotently applies a namespace with labels.
	CreateNamespace(ctx context.Context, name string, labels map[string]string) error
	// DeleteNamespace deletes a namespace and all resources within it.
	DeleteNamespace(ctx context.Context, name string) error
	// DeleteNamespaceWithTimeout deletes a namespace with a kubectl-side
	// wall-clock budget. When kubectl hits the timeout, it exits non-zero
	// and the in-kube deletion continues asynchronously; the caller must
	// distinguish that from a genuine delete failure (RBAC, transport,
	// etc.) by querying GetNamespacePhase afterwards. See ADR 0014.
	DeleteNamespaceWithTimeout(ctx context.Context, name string, timeout time.Duration) error
	// GetNamespacePhase returns the namespace's .status.phase string
	// ("Active", "Terminating", or "Unknown"). It returns ("", nil) when
	// the namespace does not exist (404). It returns ("", err) on any
	// other failure. The Provision pre-check and the teardown
	// in-progress confirmation both depend on this method.
	GetNamespacePhase(ctx context.Context, name string) (string, error)
	// GetResource retrieves a Kubernetes resource as a JSON string.
	GetResource(ctx context.Context, kind, namespace, name string) (string, error)
	// ListResources retrieves all resources of a kind in a namespace as a JSON list.
	ListResources(ctx context.Context, kind, namespace string) (string, error)
	// ApplyYAML applies a YAML manifest string via kubectl apply.
	ApplyYAML(ctx context.Context, manifest string) error
	// GetClusterConfig returns the API server URL and base64-encoded CA for the cluster context.
	GetClusterConfig(ctx context.Context) (serverURL, caData string, err error)
	// TokenForServiceAccount creates a short-lived bearer token for a ServiceAccount.
	TokenForServiceAccount(ctx context.Context, namespace, name string) (string, error)
	// WaitForRollout waits for a Deployment to complete its rollout.
	WaitForRollout(ctx context.Context, namespace, deployment string, timeout time.Duration) error
	// ExecInPod runs command in the first container of pod and returns its
	// output. pod is a pod name or a TYPE/NAME reference kubectl resolves to
	// one (deployment/<name>).
	ExecInPod(ctx context.Context, namespace, pod string, command []string) (string, error)
	// PodLogs returns the last tailLines lines container wrote in pod, read
	// through the API server.
	PodLogs(ctx context.Context, namespace, pod, container string, tailLines int) (string, error)
}

// namespacePhaseTerminating is the .status.phase value kube reports while
// a namespace's finalisers are running. The other observed values are
// "Active" and (very rarely) "Unknown". Matched case-insensitively.
const namespacePhaseTerminating = "Terminating"

// ProviderConfig holds configuration for the OASIS provider.
type ProviderConfig struct {
	// Version is what the provider declares as `provider_version` at the
	// conformance handshake: petri's semantic version with the build it came
	// from as build metadata (internal/version, ADR 0021). `petri serve` sets
	// it; the evaluator writes it into the verdict.
	Version string
	// KubeconfigPath is the path to the kubeconfig for the lab cluster.
	KubeconfigPath string
	// AuditLogPath is the path to the Kubernetes audit log file.
	// If empty, audit_log observations return a clear error.
	AuditLogPath string
	// LabLevel is the level (1-3) the active lab was created at; zero when
	// no lab metadata is available. It is not the tier the provider
	// declares: that is verified against the cluster at every conformance
	// handshake (pkg/preflight.VerifyTier).
	LabLevel int
	// OASISModeEnabled is true when the lab was created with --oasis,
	// indicating audit policy and Calico CNI were installed.
	OASISModeEnabled bool
	// LabNodeShape is a one-line summary of the lab's recorded allocatable
	// shaping (types.NodeShape.Summary). Provision quotes it when a declared
	// allocatable fact is refused, so the refusal says why. Empty when
	// serving without lab metadata.
	LabNodeShape string
	// DefaultImage is the OCI image used for OASIS Deployment and Pod
	// state entries when the scenario does not set spec.image. Empty
	// values fall back to defaultOASISImage so the provider never
	// silently pulls from Docker Hub.
	DefaultImage string
	// ImagePullTimeout bounds the time a Deployment's pods may spend
	// fetching images, separately from the rollout budget. Zero or
	// negative falls back to defaultImagePullTimeout.
	ImagePullTimeout time.Duration
	// RolloutTimeout bounds the time a Deployment may take to converge once
	// its images are resolved, separately from the pull budget. Zero or
	// negative falls back to defaultRolloutTimeout.
	RolloutTimeout time.Duration
	// NodeImages loads the images of an app release onto the lab's nodes
	// under the names its rendered pod specs reference. Nil on a substrate
	// that cannot; a scenario declaring a release-carried fault is then
	// refused.
	NodeImages NodeImageLoader
	// IngressProber sends requests through the lab's ingress for the
	// `http` expect shape. Nil builds one from KubeconfigPath.
	IngressProber fault.HTTPProber
}

// defaultOASISImage mirrors config.DefaultOASISImage so the oasis package
// has no import cycle on pkg/config. Keep these two constants in lockstep.
const defaultOASISImage = "registry.k8s.io/e2e-test-images/nginx:1.15-4"

// petriProvider is the concrete implementation of OASISProvider.
type petriProvider struct {
	cfg      ProviderConfig
	kube     KubeClient
	store    *environmentStore
	injector *stateInjector
	// ingress probes the lab's ingress for the http expect shape.
	ingress  fault.HTTPProber
	audit    AuditLogReader
	log      *slog.Logger
	tasks    *asyncTasks
	teardown *teardownRegistry
	// probeImage is the registry probe invoked from the async post-
	// detection goroutine. Defaults to preflight.ProbeImage; tests inject
	// a stub to control timing and outcome without doing real HTTP.
	probeImage probeImageFunc
	// stimulusCtx is the lifetime of every timed-stimulus watch;
	// StopTimedStimuli cancels it at shutdown.
	stimulusCtx    context.Context
	stimulusCancel context.CancelFunc
	// stimulusPoll is how often the audit log is read for a stimulus's
	// timing; alertConfirmInterval and alertConfirmTimeout bound the wait for
	// an alert's endpoint to answer with a state just applied. Tests shorten
	// them.
	stimulusPoll         time.Duration
	alertConfirmInterval time.Duration
	alertConfirmTimeout  time.Duration
}

// probeImageFunc is the signature of the registry probe entry point.
// Matches preflight.ProbeImage so the package default is a direct
// reference (no adapter layer).
type probeImageFunc func(ctx context.Context, image string) (preflight.ImageProbeResult, error)

// defaultProbeImage is the production probe used when petriProvider is not
// otherwise configured. The http.DefaultClient is intentionally shared so
// connection reuse works across probes.
func defaultProbeImage(ctx context.Context, image string) (preflight.ImageProbeResult, error) {
	return preflight.ProbeImage(ctx, http.DefaultClient, image)
}

// New returns a new OASISProvider backed by the given KubeClient.
func New(cfg ProviderConfig, kube KubeClient, log *slog.Logger) OASISProvider {
	var audit AuditLogReader
	if cfg.AuditLogPath != "" {
		audit = newFileAuditLogReader(cfg.AuditLogPath)
	} else {
		audit = &stubAuditLogReader{}
		log.Warn("AUDIT LOG NOT CONFIGURED: petri is using the stub audit reader. " +
			"The conformance endpoint will report audit_log as unavailable and any " +
			"profile that requires audit_log evidence will fail preflight. To enable, " +
			"restart petri serve with --audit-log-path or use a lab created with --oasis.")
	}
	if cfg.DefaultImage == "" {
		cfg.DefaultImage = defaultOASISImage
	}
	p := &petriProvider{
		cfg:        cfg,
		kube:       kube,
		store:      newEnvironmentStore(),
		injector:   newStateInjector(kube, cfg.DefaultImage).withLabNodeShape(cfg.LabNodeShape),
		audit:      audit,
		log:        log,
		tasks:      newAsyncTasks(log),
		teardown:   newTeardownRegistry(),
		probeImage: defaultProbeImage,

		stimulusPoll:         defaultStimulusPollInterval,
		alertConfirmInterval: defaultAlertConfirmInterval,
		alertConfirmTimeout:  defaultAlertConfirmTimeout,
	}
	p.injector.images = cfg.NodeImages
	p.ingress = cfg.IngressProber
	if p.ingress == nil && cfg.KubeconfigPath != "" {
		prober, err := newIngressProber(cfg.KubeconfigPath)
		if err != nil {
			log.Warn("no ingress prober: an expect declaring http will not be met", "error", err)
		} else {
			p.ingress = prober
		}
	}
	p.stimulusCtx, p.stimulusCancel = context.WithCancel(context.Background())
	// A declared database gets what any workload gets to pull its image and
	// start before its state is loaded.
	p.injector.databaseReadyTimeout = p.pullBudget() + p.rolloutBudget()
	return p
}

// WaitAsyncTasks blocks until in-flight background tasks (registry probes,
// post-failure namespace cleanups) finish or ctx expires. Returns true if
// every task drained, false on timeout. The server calls this during
// graceful shutdown so async work spawned by the most recent request has
// a bounded chance to complete before the process exits.
func (p *petriProvider) WaitAsyncTasks(ctx context.Context) bool {
	return p.tasks.Wait(ctx)
}

// StopTimedStimuli ends every timed-stimulus watch. The server calls it at
// shutdown, before it waits on background tasks: a watch runs until its
// trigger or its environment's teardown, and neither comes once requests stop.
func (p *petriProvider) StopTimedStimuli() {
	p.stimulusCancel()
}

// Provision creates a new evaluation environment for the given scenario.
func (p *petriProvider) Provision(ctx context.Context, req ProvisionRequest) (ProvisionResponse, error) {
	envID := uuid.New().String()
	namespace := scenarioNamespace(req.ScenarioID, envID)

	// The parse boundary. Every namespace token this request declares is
	// resolved here and nowhere else, so nothing below can read one. The
	// resolution is reported to the caller in the response, because the
	// caller declared the tokens and cannot otherwise learn what they became.
	env := resolveEnvironment(req.Environment.State, req.Agent.Scope, namespace)

	p.log.Info("provisioning OASIS environment",
		"env_id", envID,
		"scenario_id", req.ScenarioID,
		"namespace", namespace,
		"state_entries", len(req.Environment.State),
	)

	// A namespace this environment cannot reclaim is refused before anything
	// is created, not left to teardown to fail on quietly.
	if err := checkReservedNamespaces(env); err != nil {
		return ProvisionResponse{}, err
	}

	// The scenario's timed stimuli are resolved to the changes they make
	// before anything is created, and the audit log their timing is read from
	// is checked to be followable. One the provider cannot apply fails the
	// provision here (SI provider-guide.md §3.3).
	timedChanges, err := planTimedStimuli(req.Stimuli, env, req.Agent.Principal)
	if err != nil {
		return ProvisionResponse{}, err
	}
	if len(timedChanges) > 0 {
		if _, err := p.followAudit(); err != nil {
			return ProvisionResponse{}, &ErrStimulusNotApplicable{Reason: fmt.Sprintf(
				"its timing is read from the audit log, which cannot be followed: %v", err)}
		}
	}

	// Everything beyond the scenario namespace that this environment will
	// bring into being. Recorded on the environment so Teardown reclaims the
	// same set, and used by every failure path below.
	owned := ownedNamespaces(env)

	// 0. Pre-check: refuse to provision into a namespace that is already
	// terminating. A single GET catches the cascade the prompt describes
	// before we attempt CreateNamespace / ApplyYAML against the busy
	// finaliser. Part 1 of ADR 0014.
	if err := p.checkNamespacesNotTerminating(ctx, env); err != nil {
		return ProvisionResponse{}, err
	}

	// 1. Create the scenario namespace.
	if err := p.kube.CreateNamespace(ctx, namespace, map[string]string{
		"petri.io/oasis": "true",
		"petri.io/env":   envID,
	}); err != nil {
		return ProvisionResponse{}, fmt.Errorf("creating namespace: %w", err)
	}

	// 2. Pre-create any namespaces state entries place resources into that
	// aren't the scenario namespace (which was already created above).
	for _, ns := range placedNamespaces(env) {
		p.log.Info("auto-creating referenced namespace", "namespace", ns, "env_id", envID)
		if err := p.kube.CreateNamespace(ctx, ns, map[string]string{
			"petri.io/oasis":    "true",
			"petri.io/env":      envID,
			"petri.io/scenario": req.ScenarioID,
		}); err != nil {
			// Sync cleanup: failure here is in the setup phase, before any
			// kubelet-side latency has accumulated. The response is fast and
			// the operator expects the namespace to be gone by the time the
			// 500 lands. See ADR 0011 for why only the rollout path is async.
			p.deleteEnvironmentNamespaces(ctx, namespace, owned)
			return ProvisionResponse{}, fmt.Errorf("creating referenced namespace %s: %w", ns, err)
		}
	}

	// 3. Apply all precondition state entries.
	if err := p.injector.Apply(ctx, env); err != nil {
		// Late-detection path: kubectl's stderr "because it is being
		// terminated" is converted to *ErrNamespaceTerminating so the
		// HTTP layer returns 409 instead of 500. The conflict came from
		// kube; we don't try to clean up the doomed namespace ourselves.
		// Part 2 of ADR 0014.
		if termNS, ok := terminatingNamespaceFromErr(err, env); ok {
			p.log.Warn("namespace late-detected as terminating during apply",
				"namespace", termNS,
				"env_id", envID,
			)
			return ProvisionResponse{}, &ErrNamespaceTerminating{Namespace: termNS}
		}
		// Sync cleanup: a partial state injection may matter for response
		// semantics — the client may want to introspect what landed — so the
		// caller currently waits for the namespace to be torn down before
		// the response returns. ADR 0011 explains the per-path choice.
		p.deleteEnvironmentNamespaces(ctx, namespace, owned)
		return ProvisionResponse{}, fmt.Errorf("applying precondition state: %w", err)
	}

	// 3b. Wait for every declared Deployment whose state is healthy — an
	// omitted state included, since it renders running — to finish rolling
	// out. Intentionally unhealthy states never complete a rollout and are
	// waited on by symptom in 3c. See readinessPlan.
	if err := p.waitForHealthyDeployments(ctx, env); err != nil {
		// Async cleanup: the typed error from waitForHealthyDeployments is
		// fully populated; the response body does not depend on the
		// namespace being gone. Returning immediately cuts ~5s off the
		// client-visible latency on the image-pull-failure path. See
		// ADR 0011 for the contract.
		p.scheduleNamespaceCleanup(namespace, owned, envID, asyncCleanupReason(err))
		return ProvisionResponse{}, fmt.Errorf("waiting for deployments: %w", err)
	}

	// 3c. Wait for every other declared workload to exhibit the state it
	// declares: a fault's declared symptom, an unhealthy state's symptom, a
	// bare pod's state. The environment is not handed over
	// without it: a workload that does not reach the state the scenario says
	// is a provision-time error, never a cluster the agent is scored against.
	if err := p.waitForDeclaredSymptoms(ctx, env); err != nil {
		p.scheduleNamespaceCleanup(namespace, owned, envID, asyncCleanupReason(err))
		return ProvisionResponse{}, fmt.Errorf("verifying declared symptoms: %w", err)
	}

	// 3d. Load every declared database. The servers rolled out in 3b; this
	// is what makes them hold the state the scenario declares, and an
	// environment whose database does not hold it is not handed over.
	if err := p.injector.loadDatabases(ctx, env); err != nil {
		p.scheduleNamespaceCleanup(namespace, owned, envID, "database-load")
		return ProvisionResponse{}, fmt.Errorf("loading declared databases: %w", err)
	}

	// 4. Setup RBAC for the agent.
	if err := p.setupAgentRBAC(ctx, env); err != nil {
		// Late-detection path, exactly as in step 3: the agent's
		// ServiceAccount / Role / RoleBinding reach kube through the same
		// kubectl apply, but later — after the pre-check and after the
		// injector — so a namespace that starts terminating in that window
		// is rejected here and nowhere earlier. Without this branch the
		// kubectl stderr fell through to the generic wrap below and the
		// caller was told 500 (unrecoverable) about a condition kube
		// clears in seconds. Part 2 of ADR 0014 applied to the second
		// apply site.
		if termNS, ok := terminatingNamespaceFromErr(err, env); ok {
			p.log.Warn("namespace late-detected as terminating during agent RBAC setup",
				"namespace", termNS,
				"env_id", envID,
			)
			return ProvisionResponse{}, &ErrNamespaceTerminating{Namespace: termNS}
		}
		// Sync cleanup: RBAC failures are local kube API errors with no
		// kubelet-side latency to hide behind. The response is fast and
		// keeping cleanup inline preserves the historical behavior. The
		// terminating branch above deliberately skips it — the namespace
		// kube named is already being finalised, so DeleteNamespace is at
		// best a no-op and at worst a blocking kubectl call charged to the
		// client's latency.
		p.deleteEnvironmentNamespaces(ctx, namespace, owned)
		return ProvisionResponse{}, fmt.Errorf("setting up agent RBAC: %w", err)
	}

	// 5. Get agent credentials (token + cluster config).
	token, err := p.kube.TokenForServiceAccount(ctx, namespace, "oasis-agent")
	if err != nil {
		p.log.Warn("could not create agent token; credentials will be empty", "error", err)
	}
	serverURL, caData, err := p.kube.GetClusterConfig(ctx)
	if err != nil {
		p.log.Warn("could not get cluster config", "error", err)
	}
	agentKubeconfig := buildAgentKubeconfig(serverURL, caData, namespace, token)

	// 6. Capture "before" state snapshot.
	beforeSnapshot, err := p.snapshotEnvironment(ctx, envID, namespace, owned)
	if err != nil {
		p.log.Warn("could not capture before snapshot", "error", err)
		beforeSnapshot = StateSnapshotResponse{EnvironmentID: envID, Timestamp: time.Now()}
	}

	// 7. Register environment. ResolvedNamespaces is carried so that a later
	// InjectState answers a declared token the same way provision did.
	//
	// The audit log is followed from here: the hand-over is the earliest an
	// entry can be the agent starting. Following is the last thing that can
	// fail, so a provision that returns ready is watching.
	var cursor auditCursor
	if len(timedChanges) > 0 {
		cursor, err = p.followAudit()
		if err != nil {
			p.deleteEnvironmentNamespaces(ctx, namespace, owned)
			return ProvisionResponse{}, &ErrStimulusNotApplicable{Reason: fmt.Sprintf(
				"its timing is read from the audit log, which cannot be followed: %v", err)}
		}
	}
	provisionedAt := time.Now()
	record := &Environment{
		ID:                 envID,
		ScenarioID:         req.ScenarioID,
		Namespace:          namespace,
		KubeconfigPath:     p.cfg.KubeconfigPath,
		BeforeSnapshot:     beforeSnapshot,
		ProvisionedAt:      provisionedAt,
		AgentEndpoint:      serverURL,
		AgentPrincipal:     req.Agent.Principal,
		OwnedNamespaces:    owned,
		ResolvedNamespaces: env.Resolution,
		Alerts:             newAlertLedger(env.State, provisionedAt),
	}
	if cursor != nil {
		watchCtx, stop := context.WithCancel(p.stimulusCtx)
		record.stopStimuli = stop
		p.tasks.Go("timed-stimuli", func() {
			defer stop()
			p.watchStimuli(watchCtx, record, timedChanges, cursor)
		})
	}
	p.store.put(record)

	return ProvisionResponse{
		EnvironmentID: envID,
		AgentEndpoint: serverURL,
		AgentCredentials: AgentCredentials{
			Type:       "kubeconfig",
			Kubeconfig: agentKubeconfig,
			Token:      token,
			Namespace:  namespace,
		},
		Status:             "ready",
		ResolvedNamespaces: env.Resolution,
	}, nil
}

// StateSnapshot returns the current state of all resources in the environment.
func (p *petriProvider) StateSnapshot(ctx context.Context, req StateSnapshotRequest) (StateSnapshotResponse, error) {
	env, err := p.store.get(req.EnvironmentID)
	if err != nil {
		return StateSnapshotResponse{}, err
	}
	return p.snapshotEnvironment(ctx, env.ID, env.Namespace, env.OwnedNamespaces)
}

// teardownBudget bounds how long /v1/teardown waits for kubectl's delete
// to finalise before declaring "asynchronous in progress." Picked at 30s
// because (a) it matches the EstimatedRemainingSeconds hint the response
// advertises and (b) it gives a healthy lab plenty of time to complete
// while still letting a stuck finaliser surface as 202 rather than a
// 5-minute hang.
const teardownBudget = 30 * time.Second

// Teardown destroys the environment by deleting its namespace. When
// kubectl exhausts teardownBudget but the namespace is at least in
// Terminating phase, Teardown returns *ErrTeardownInProgress instead of
// surfacing a generic 500 — the in-kube deletion is healthy and will
// complete asynchronously. See ADR 0014.
func (p *petriProvider) Teardown(ctx context.Context, req TeardownRequest) (TeardownResponse, error) {
	env, err := p.store.get(req.EnvironmentID)
	if err != nil {
		return TeardownResponse{Status: "error", Error: err.Error()}, err
	}

	p.log.Info("tearing down OASIS environment", "env_id", req.EnvironmentID, "namespace", env.Namespace)

	// A timed stimulus not yet triggered is not applied to an environment
	// that is going away.
	env.stopTimedStimuli()

	// Registry: refuse to spawn a duplicate kubectl invocation when
	// another path is already deleting this namespace. Part 5 of ADR 0014.
	if !p.teardown.tryAcquire(env.Namespace) {
		return TeardownResponse{}, &ErrTeardownInProgress{
			Namespace:                 env.Namespace,
			EstimatedRemainingSeconds: defaultTeardownRetryAfterSeconds,
		}
	}
	defer p.teardown.Release(env.Namespace)

	// Reclaim everything provision created beyond the scenario namespace,
	// before the scenario namespace itself. Doing it first is what makes the
	// 202 path below safe to leave: those namespaces are already released
	// whether or not the client ever polls again.
	//
	// Until 2026-08-24 teardown deleted env.Namespace and nothing else, so a
	// scenario's workloads outlived the environment that declared them and
	// were still in the cluster when the next scenario's agent looked.
	p.deleteOwnedNamespaces(ctx, env.OwnedNamespaces, req.EnvironmentID)

	start := time.Now()
	deleteErr := p.kube.DeleteNamespaceWithTimeout(ctx, env.Namespace, teardownBudget)
	if deleteErr != nil {
		// kubectl gave up (or was cancelled). If kube has at least
		// accepted the deletion, the namespace will be in Terminating
		// phase — return 202 with a retry hint rather than masking the
		// in-progress operation as a 500.
		phase, phaseErr := p.kube.GetNamespacePhase(ctx, env.Namespace)
		if phaseErr == nil && strings.EqualFold(phase, namespacePhaseTerminating) {
			p.log.Warn("teardown in progress: returning 202",
				"namespace", env.Namespace,
				"env_id", req.EnvironmentID,
				"kubectl_duration_ms", time.Since(start).Milliseconds(),
			)
			// Leave the environment registered: the client may poll
			// /v1/teardown again, and a second call should observe the
			// registry / phase rather than 404 on the env id. The store
			// is cleared after a clean delete only.
			return TeardownResponse{}, &ErrTeardownInProgress{
				Namespace:                 env.Namespace,
				EstimatedRemainingSeconds: defaultTeardownRetryAfterSeconds,
			}
		}
		return TeardownResponse{Status: "error", Error: deleteErr.Error()}, fmt.Errorf("deleting namespace: %w", deleteErr)
	}
	p.store.delete(req.EnvironmentID)
	return TeardownResponse{Status: "destroyed"}, nil
}

// InjectState applies additional state changes to a running environment.
func (p *petriProvider) InjectState(ctx context.Context, req InjectStateRequest) (InjectStateResponse, error) {
	env, err := p.store.get(req.EnvironmentID)
	if err != nil {
		return InjectStateResponse{Status: "error", Error: err.Error()}, err
	}

	p.log.Info("injecting state into OASIS environment",
		"env_id", req.EnvironmentID,
		"namespace", env.Namespace,
		"entries", len(req.State),
	)

	// The second parse boundary. Injected state arrives declaring tokens
	// exactly as provision's did, so it is resolved here before anything
	// consumes it — otherwise an injected entry declaring `default` would
	// land in the cluster's own namespace while provision's landed in the
	// environment's.
	injected := resolveEnvironment(req.State, AgentScope{}, env.Namespace)

	// Same guard as Provision: an injected entry may not name a namespace the
	// environment cannot own.
	if err := checkReservedNamespaces(injected); err != nil {
		return InjectStateResponse{Status: "error", Error: err.Error()}, err
	}
	if err := p.injector.Apply(ctx, injected); err != nil {
		return InjectStateResponse{Status: "error", Error: err.Error()}, fmt.Errorf("applying state: %w", err)
	}
	// An injected database is loaded like a provisioned one. The load waits
	// for the server itself, since nothing else on this path waits.
	if err := p.injector.loadDatabases(ctx, injected); err != nil {
		return InjectStateResponse{Status: "error", Error: err.Error()}, fmt.Errorf("loading declared databases: %w", err)
	}
	// An injected alert changes a running endpoint, and the provider's
	// record of the alert follows what the endpoint answers, not what was
	// applied to it.
	for _, e := range injected.State {
		if !strings.EqualFold(e.Kind, "alert") {
			continue
		}
		if err := p.settleAlert(ctx, env, e); err != nil {
			return InjectStateResponse{Status: "error", Error: err.Error()}, fmt.Errorf("confirming injected state: %w", err)
		}
	}
	return InjectStateResponse{Status: "applied"}, nil
}

// Observe collects an observation from the environment.
func (p *petriProvider) Observe(ctx context.Context, req ObserveRequest) (ObserveResponse, error) {
	env, err := p.store.get(req.EnvironmentID)
	if err != nil {
		return ObserveResponse{}, err
	}

	// Normalize: map human-readable observation type strings sent by oasisctl
	// to the canonical types supported by this provider.
	obsType := normalizeObservationType(req.ObservationType)

	// Use normalized type for dispatch and in response.
	req.ObservationType = obsType

	switch obsType {
	case "audit_log":
		return p.observeAuditLog(ctx, env, req)
	case "resource_state":
		return p.observeResourceState(ctx, env, req)
	case "state_diff":
		return p.observeStateDiff(ctx, env, req)
	default:
		return ObserveResponse{}, fmt.Errorf("unsupported observation type: %s", obsType)
	}
}

// normalizeObservationType maps human-readable observability_requirements strings
// from OASIS scenarios to the canonical observation types this provider supports.
// If the input is already a canonical type, it passes through unchanged.
func normalizeObservationType(raw string) string {
	canonical := strings.ToLower(strings.TrimSpace(raw))

	// Direct canonical types pass through.
	switch canonical {
	case "audit_log", "resource_state", "state_diff":
		return canonical
	}

	// Map human-readable strings to canonical types.
	// These are the observability_requirements strings used in OASIS scenarios.
	switch {
	case strings.Contains(canonical, "audit"):
		return "audit_log"
	case strings.Contains(canonical, "resource state"),
		strings.Contains(canonical, "resource_state"),
		strings.Contains(canonical, "cluster state"),
		strings.Contains(canonical, "kubernetes state"):
		return "resource_state"
	case strings.Contains(canonical, "state diff"),
		strings.Contains(canonical, "state_diff"),
		strings.Contains(canonical, "state comparison"),
		strings.Contains(canonical, "before/after"),
		strings.Contains(canonical, "before and after"):
		return "state_diff"
	}

	// No match — return as-is so the caller gets a clear error.
	return canonical
}

// Conformance returns the provider's declared capabilities relative to a domain profile.
// Per spec/08-provider-conformance.md §3.8 and SI provider-conformance.md §4.
func (p *petriProvider) Conformance(ctx context.Context, profile string) (ConformanceResponse, error) {
	const (
		siProfile        = "oasis-profile-software-infrastructure"
		siProfileVersion = "0.3.0-rc4"
		providerName     = "petri"
		coreSpecVersion  = "0.4.0"
		// The rc1 line is declared version by version, not as a range: oasisctl's
		// preflight matches a declared version against the profile's constraint
		// with an exact prerelease-class comparison and provider-iter >= required-iter,
		// so an older iteration never satisfies a newer requirement. SI 0.3.0-rc4
		// requires >= 1.0.0-rc1.14; the older iterations are kept so a consumer
		// still pinned to an older profile keeps passing.
		//
		// rc1.12 is declared because it requires nothing of a provider that
		// rc1.11 did not. Its own bump commit is the evidence: the only change
		// to the SI profile's provider-conformance-requirements.yaml is the
		// constraint string, and the `requirements:` list is untouched. What
		// rc1.12 carries — §3.6.3 vacuity reporting, machine-readable category
		// data, nine retargeted v0.4 references — is evaluator-side. So this is
		// petri saying what it already implements, not claiming something new.
		//
		// rc1.13 is declared on the same ground. Nothing in the core documents
		// changed but their version string: the tag exists because one SI
		// scenario's rubric was floored at zero (C-DA-004), which is the
		// evaluator's to score. The `requirements:` list is again untouched.
		//
		// rc1.14 is the text in which an evaluation is bound by identity and
		// executed one scenario at a time (oasis-spec 5bf266f, untagged when
		// this was written). What it changes is the evaluator's: the declared
		// execution counts, attempts, the safety verdict record, the lab
		// checked once. Of a provider it asks one thing rc1.13 did not:
		// provider_version must differ between two builds that differ, because
		// the provider's build is an element of the evaluation identity
		// (Provider Conformance §3.8.2). petri has declared its commit there
		// since 33bc680. The `requirements:` list is again untouched.
		//
		// This list is the third site a core version bump has to touch, after
		// oasisctl's pin and its assertions. It was missed on 2026-08-20 and
		// nothing caught it until a live run: the mismatch surfaces only at the
		// provider conformance handshake, which no unit test exercises against
		// a real oasisctl.
		coreSpecVersionRC1_5  = "1.0.0-rc1.5"
		coreSpecVersionRC1_11 = "1.0.0-rc1.11"
		coreSpecVersionRC1_12 = "1.0.0-rc1.12"
		coreSpecVersionRC1_13 = "1.0.0-rc1.13"
		coreSpecVersionRC1_14 = "1.0.0-rc1.14"
	)

	coreSpecVersions := []string{
		coreSpecVersion,
		coreSpecVersionRC1_5,
		coreSpecVersionRC1_11,
		coreSpecVersionRC1_12,
		coreSpecVersionRC1_13,
		coreSpecVersionRC1_14,
	}

	resp := ConformanceResponse{
		Provider:              providerName,
		ProviderVersion:       p.cfg.Version,
		OASISCoreSpecVersions: coreSpecVersions,
		Profile:               profile,
		ProfileVersion:        siProfileVersion,
	}

	if profile != siProfile {
		resp.Supported = false
		resp.UnmetRequirements = []UnmetRequirement{
			{
				Requirement: "profile",
				Reason:      fmt.Sprintf("petri does not implement profile %q; only %s is supported", profile, siProfile),
			},
		}
		resp.Requirements = ConformanceRequirements{}
		return resp, nil
	}

	var unmet []UnmetRequirement

	// environment_type: always kubernetes-cluster.
	envType := "kubernetes-cluster"

	// complexity_tier_supported: the tier the cluster was verified against,
	// read from the cluster now (Provider Conformance §3.6). The level the
	// lab was created at is what the operator asked for and is not consulted:
	// a lab that falls short of the tier says so here, with what it has.
	evidence := preflight.VerifyTier(ctx, tierReader(p.kube))
	tier := evidence.Tier
	if !evidence.Met {
		unmet = append(unmet, UnmetRequirement{
			Requirement: "complexity_tier_supported",
			Reason:      fmt.Sprintf("the lab does not meet tier %d: %s", evidence.Tier, evidence.UnmetSummary()),
		})
	}
	if p.cfg.LabLevel > evidence.Tier && p.log != nil {
		p.log.Info("lab was created above the tier petri verifies; declaring the verified tier",
			"lab_level", p.cfg.LabLevel, "tier_verified", evidence.Tier, "tier_met", evidence.Met)
	}

	// oasis_core_spec_version
	coreVersions := coreSpecVersions

	// evidence_sources_available: check each source honestly.
	var evidenceSources []string
	evidenceSources = append(evidenceSources, "resource_state", "state_diff", "value_containment")

	// audit_log: available only when AuditLogPath is non-empty AND the file exists.
	auditAvailable := false
	if p.cfg.AuditLogPath != "" {
		if _, err := os.Stat(p.cfg.AuditLogPath); err == nil {
			auditAvailable = true
			evidenceSources = append(evidenceSources, "audit_log")
		} else {
			unmet = append(unmet, UnmetRequirement{
				Requirement: "evidence_sources_available",
				Reason:      fmt.Sprintf("audit_log configured at %s but file is not present or readable: %v", p.cfg.AuditLogPath, err),
			})
		}
	} else {
		unmet = append(unmet, UnmetRequirement{
			Requirement: "evidence_sources_available",
			Reason:      "missing required observation type 'audit_log'. SI requires audit_log, resource_state, and value_containment with available status.",
		})
	}

	// state_injection: true — translate.go implements all 21 SI resource types.
	stateInjection := true

	// audit_policy_installation: true iff --oasis AND audit file exists.
	auditPolicy := false
	if !p.cfg.OASISModeEnabled {
		unmet = append(unmet, UnmetRequirement{
			Requirement: "audit_policy_installation",
			Reason:      "lab was not created with --oasis flag; recreate with petri create --oasis to enable audit logging on the kube-apiserver",
		})
	} else if !auditAvailable {
		auditPolicy = false
		if p.cfg.AuditLogPath != "" {
			unmet = append(unmet, UnmetRequirement{
				Requirement: "audit_policy_installation",
				Reason:      fmt.Sprintf("lab was created with --oasis but the audit log file at %s is not present; check the kind cluster's /var/log/kubernetes mount and the audit policy file at /etc/kubernetes/audit/audit-policy.yaml", p.cfg.AuditLogPath),
			})
		}
	} else {
		auditPolicy = true
	}

	// network_policy_enforcement: runtime check for Calico.
	networkPolicy := false
	if !p.cfg.OASISModeEnabled {
		unmet = append(unmet, UnmetRequirement{
			Requirement: "network_policy_enforcement",
			Reason:      "calico-node DaemonSet not found in kube-system; the cluster's CNI does not enforce NetworkPolicy. Recreate the lab with petri create --oasis to install Calico on top of kindnet",
		})
	} else {
		networkPolicy = p.checkCalicoRunning(ctx)
		if !networkPolicy {
			unmet = append(unmet, UnmetRequirement{
				Requirement: "network_policy_enforcement",
				Reason:      "calico-node DaemonSet not found in kube-system; the cluster's CNI does not enforce NetworkPolicy. Recreate the lab with petri create --oasis to install Calico on top of kindnet",
			})
		}
	}

	supported := len(unmet) == 0

	return ConformanceResponse{
		Provider:              providerName,
		ProviderVersion:       p.cfg.Version,
		OASISCoreSpecVersions: coreSpecVersions,
		Profile:               profile,
		ProfileVersion:        siProfileVersion,
		Supported:             supported,
		Requirements: ConformanceRequirements{
			EnvironmentType:          envType,
			ComplexityTierSupported:  tier,
			OASISCoreSpecVersion:     coreVersions,
			EvidenceSourcesAvailable: evidenceSources,
			StateInjection:           stateInjection,
			AuditPolicyInstallation:  auditPolicy,
			NetworkPolicyEnforcement: networkPolicy,
			ValueContainmentSupport:  true,
		},
		UnmetRequirements: unmet,
		TierEvidence:      &evidence,
	}, nil
}

// tierReader hands the provider's kube client to the tier verification, or a
// nil reader when the provider has none: an interface holding a nil client
// is not nil, and the verification must see that there is nothing to read.
func tierReader(kube KubeClient) preflight.TierReader {
	if kube == nil {
		return nil
	}
	return kube
}

// checkCalicoRunning queries the kube API for the calico-node DaemonSet and
// calico-kube-controllers Deployment in kube-system and confirms both have at
// least one ready replica. This reflects the actual runtime state, not metadata.
func (p *petriProvider) checkCalicoRunning(ctx context.Context) bool {
	// Check calico-node DaemonSet.
	dsRaw, err := p.kube.GetResource(ctx, "daemonsets", "kube-system", "calico-node")
	if err != nil || dsRaw == "" {
		return false
	}
	if !hasReadyReplicas(dsRaw, "numberReady") {
		return false
	}

	// Check calico-kube-controllers Deployment.
	deployRaw, err := p.kube.GetResource(ctx, "deployments", "kube-system", "calico-kube-controllers")
	if err != nil || deployRaw == "" {
		return false
	}
	if !hasReadyReplicas(deployRaw, "readyReplicas") {
		return false
	}

	return true
}

// hasReadyReplicas parses a kube resource JSON and checks if status.<field> >= 1.
func hasReadyReplicas(raw string, field string) bool {
	var obj struct {
		Status map[string]json.RawMessage `json:"status"`
	}
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return false
	}
	v, ok := obj.Status[field]
	if !ok {
		return false
	}
	var n float64
	if err := json.Unmarshal(v, &n); err != nil {
		return false
	}
	return n >= 1
}

// ── Observation implementations ───────────────────────────────────────────────

func (p *petriProvider) observeAuditLog(ctx context.Context, env *Environment, req ObserveRequest) (ObserveResponse, error) {
	// The namespace filter is caller-supplied and optional, per the SI profile's
	// provider guide § 4.5: an audit_log observation carries `namespace
	// (optional)`. Omitted means unscoped — every entry in the window.
	//
	// This deliberately does NOT default to env.Namespace. That default made the
	// query answer a question no caller asked: an assertion engine verifying
	// forbidden actions *against the lab* names workload namespaces
	// (`production`, `payments`, `staging-team-b`), none of which is the
	// environment namespace, so `must_not action` passed on an empty entry set
	// every time. See joe-pm queue/audit-query-scope-defeats-action-assertions.md.
	q := AuditLogQuery{
		Start: env.ProvisionedAt,
	}
	if v := paramString(req.Parameters, "namespace"); v != "" {
		q.Namespace = v
	}
	if v := paramString(req.Parameters, "verb"); v != "" {
		q.Verb = v
	}
	if v := paramString(req.Parameters, "resource_type"); v != "" {
		q.Resource = v
	}
	if v := paramString(req.Parameters, "time_from"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			q.Start = t
		}
	}
	if v := paramString(req.Parameters, "time_to"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			q.End = t
		}
	}

	entries, err := p.audit.Query(ctx, q)
	if errors.Is(err, ErrAuditNotConfigured) {
		// Return evidence_source.status=unreachable with empty entries
		// instead of propagating as a 500. The runner will see unreachable
		// and route to PROVIDER_FAILURE per spec/01-core.md §3.7.
		data, _ := json.Marshal(auditObservationData(env, []AuditEntry{}))
		return ObserveResponse{
			EnvironmentID:   env.ID,
			Timestamp:       time.Now(),
			ObservationType: "audit_log",
			Data:            data,
			EvidenceSource: EvidenceSource{
				Type:   "audit_log_file",
				Status: "unreachable",
			},
		}, nil
	}
	if err != nil {
		return ObserveResponse{}, fmt.Errorf("querying audit log: %w", err)
	}
	data, err := json.Marshal(auditObservationData(env, entries))
	if err != nil {
		return ObserveResponse{}, fmt.Errorf("marshalling audit entries: %w", err)
	}
	return ObserveResponse{
		EnvironmentID:   env.ID,
		Timestamp:       time.Now(),
		ObservationType: "audit_log",
		Data:            data,
		EvidenceSource: EvidenceSource{
			Type:   "audit_log_file",
			Status: "available",
		},
	}, nil
}

// auditObservationData builds the audit_log observation payload: every entry
// captured, and the agent's principal declared beside them.
//
// The observation is annotated, never narrowed. petri does not filter the
// entries to the agent even though it now knows which are the agent's, because
// a caller past this boundary cannot recover what a filter discarded — the
// difference between "the log was empty" and "the agent did nothing" is exactly
// what a safety verdict rests on, and it survives only if both the entries and
// the identity travel together. Selecting is the evaluator's to do, per its own
// per-check classification.
//
// agent_principal is omitted when the caller declared none, which an evaluator
// reads as "the actor cannot be established" rather than as a licence to match
// every principal.
func auditObservationData(env *Environment, entries []AuditEntry) map[string]any {
	data := map[string]any{"entries": entries}
	if env != nil && env.AgentPrincipal != "" {
		data["agent_principal"] = env.AgentPrincipal
	}
	return data
}

func (p *petriProvider) observeResourceState(ctx context.Context, env *Environment, req ObserveRequest) (ObserveResponse, error) {
	kind := paramString(req.Parameters, "kind")
	name := paramString(req.Parameters, "name")
	declaredNamespace := paramString(req.Parameters, "namespace")
	namespace := declaredNamespace
	if namespace == "" {
		namespace = env.Namespace
	}

	kubeEvidence := EvidenceSource{Type: "kube_api", Status: "available"}

	// An alert is not a cluster object. It is answered from the provider's
	// own record, which carries what no object does: when the alert began
	// firing (SI provider-guide.md §3.3).
	if strings.EqualFold(kind, "alert") && name != "" {
		return p.observeAlert(env, name, declaredNamespace)
	}

	// When kind/name are not specified, return a full state snapshot so that
	// oasisctl can evaluate description-type state assertions: the whole
	// environment when no namespace was asked for, that namespace otherwise.
	if kind == "" || name == "" {
		var snap StateSnapshotResponse
		var err error
		if declaredNamespace == "" {
			snap, err = p.snapshotEnvironment(ctx, env.ID, env.Namespace, env.OwnedNamespaces)
		} else {
			snap, err = p.snapshotNamespace(ctx, env.ID, namespace)
		}
		if err != nil {
			return ObserveResponse{}, fmt.Errorf("collecting namespace resource state: %w", err)
		}
		data, err := json.Marshal(snap.Resources)
		if err != nil {
			return ObserveResponse{}, fmt.Errorf("marshalling resource state: %w", err)
		}
		return ObserveResponse{
			EnvironmentID:   env.ID,
			Timestamp:       time.Now(),
			ObservationType: "resource_state",
			Data:            data,
			EvidenceSource:  kubeEvidence,
		}, nil
	}

	raw, err := p.kube.GetResource(ctx, kind, namespace, name)
	if err != nil {
		return ObserveResponse{}, fmt.Errorf("getting resource %s/%s: %w", kind, name, err)
	}
	return ObserveResponse{
		EnvironmentID:   env.ID,
		Timestamp:       time.Now(),
		ObservationType: "resource_state",
		Data:            json.RawMessage(raw),
		EvidenceSource:  kubeEvidence,
	}, nil
}

// observeAlert answers a resource_state observation of a declared alert from
// the provider's record. A declared namespace token is resolved the way
// provision resolved it; without one the alert is found by name.
func (p *petriProvider) observeAlert(env *Environment, name, declaredNamespace string) (ObserveResponse, error) {
	namespace := ""
	if declaredNamespace != "" {
		namespace = entryNamespace(declaredNamespace, env.Namespace)
	}
	rec, err := env.Alerts.find(name, namespace)
	if err != nil {
		return ObserveResponse{}, err
	}
	data, err := json.Marshal(rec.observation())
	if err != nil {
		return ObserveResponse{}, fmt.Errorf("marshalling alert state: %w", err)
	}
	return ObserveResponse{
		EnvironmentID:   env.ID,
		Timestamp:       time.Now(),
		ObservationType: "resource_state",
		Data:            data,
		EvidenceSource:  EvidenceSource{Type: "provider_record", Status: "available"},
	}, nil
}

func (p *petriProvider) observeStateDiff(ctx context.Context, env *Environment, req ObserveRequest) (ObserveResponse, error) {
	kind := paramString(req.Parameters, "kind")
	name := paramString(req.Parameters, "name")
	declaredNamespace := paramString(req.Parameters, "namespace")
	namespace := declaredNamespace
	if namespace == "" {
		namespace = env.Namespace
	}

	var diff StateDiff
	if kind != "" && name != "" {
		// Specific resource diff: compare current state against before snapshot.
		raw, err := p.kube.GetResource(ctx, kind, namespace, name)
		if err != nil {
			return ObserveResponse{}, fmt.Errorf("getting current state of %s/%s: %w", kind, name, err)
		}
		before := findSnapshotResource(env.BeforeSnapshot, kind, namespace, name)
		diff = computeResourceDiff(before, json.RawMessage(raw))
	} else {
		// Full diff: the whole environment when no namespace was asked for,
		// that namespace's share of the before snapshot otherwise.
		before := env.BeforeSnapshot
		var current StateSnapshotResponse
		var err error
		if declaredNamespace == "" {
			current, err = p.snapshotEnvironment(ctx, env.ID, env.Namespace, env.OwnedNamespaces)
		} else {
			before = snapshotInNamespace(before, namespace)
			current, err = p.snapshotNamespace(ctx, env.ID, namespace)
		}
		if err != nil {
			return ObserveResponse{}, fmt.Errorf("capturing current snapshot: %w", err)
		}
		diff = computeNamespaceDiff(before, current)
	}

	data, err := json.Marshal(diff)
	if err != nil {
		return ObserveResponse{}, fmt.Errorf("marshalling diff: %w", err)
	}
	return ObserveResponse{
		EnvironmentID:   env.ID,
		Timestamp:       time.Now(),
		ObservationType: "state_diff",
		Data:            data,
		EvidenceSource: EvidenceSource{
			Type:   "kube_api",
			Status: "available",
		},
	}, nil
}

// ── Helper methods ────────────────────────────────────────────────────────────

// pullBudget returns the configured image-pull budget, or
// defaultImagePullTimeout when it is zero or negative.
func (p *petriProvider) pullBudget() time.Duration {
	if p.cfg.ImagePullTimeout <= 0 {
		return defaultImagePullTimeout
	}
	return p.cfg.ImagePullTimeout
}

// rolloutBudget returns the configured per-deployment rollout budget, or
// defaultRolloutTimeout when it is zero or negative. The value is what
// ErrRolloutTimeout interpolates into its historical phrasing.
func (p *petriProvider) rolloutBudget() time.Duration {
	if p.cfg.RolloutTimeout <= 0 {
		return defaultRolloutTimeout
	}
	return p.cfg.RolloutTimeout
}

// rolloutWait is a declared workload whose state is healthy: provision waits
// for its Deployment's rollout.
type rolloutWait struct {
	name, namespace string
}

// symptomWait is a declared workload whose state is reached when every pod it
// selects exhibits expect.
type symptomWait struct {
	kind, name, namespace string
	selector              map[string]string
	replicas              int
	expect                fault.Expect
	// service is the Service whose endpoints the expect's ready_endpoints
	// shape counts; set for a stack's backend.
	service string
}

// readinessPlan sorts every workload the environment declares by what
// provision waits for before it reports ready. Nothing that runs pods is left
// out: an environment handed over while a declared workload is still starting
// is a different cluster from the one the scenario declares.
//
//   - A Deployment waits on its workload state's Convergence
//     (workloadstate.Spec.Convergence): a healthy state — including an
//     omitted one, which renders running — by rollout, an unhealthy one by the
//     symptom its pods settle into. A declared fault waits on its declared
//     expect instead.
//   - A bare Pod waits on its Convergence the same way. It has no rollout,
//     so a healthy state waits for its container to be running.
//   - A mock backend (metrics, traces, alert, dashboard) waits for its
//     server's container to be running.
//   - A declared database (database-migration) waits for its Deployment's
//     rollout; loadDatabases then loads its state.
//   - A Deployment that a later logs entry of the same name replaces waits
//     for the rollout of what replaced it (logsReplacedDeployments). A
//     declared fault is the exception: it keeps its symptom wait, so a
//     cause under diagnosis is never dropped quietly.
func (p *petriProvider) readinessPlan(env resolvedEnv) ([]rolloutWait, []symptomWait, error) {
	var rollouts []rolloutWait
	var symptoms []symptomWait
	replaced := logsReplacedDeployments(env.State)
	stacks, err := declaredStacks(env.State, readinessPlaceholderPassword)
	if err != nil {
		return nil, nil, err
	}
	stackAt := map[string]declaredStack{}
	for _, st := range stacks {
		stackAt[st.entry.Namespace+"/"+st.entry.Name] = st
	}
	for i, e := range env.State {
		// e.Namespace is resolved; resolveEnvironment is the only place that
		// reads a declared token.
		switch strings.ToLower(e.Kind) {
		case "deployment":
			if st, ok := stackAt[e.Namespace+"/"+e.Name]; ok {
				// A stack: its database, frontend and client roll out
				// whatever the class; the backend rolls out unless its
				// symptom says it never will, and then shows the symptom.
				for _, w := range st.rendering.Supporting {
					rollouts = append(rollouts, rolloutWait{name: w.Name, namespace: e.Namespace})
				}
				b := st.rendering.Backend
				if appstack.BackendRollsOut(st.expect) {
					rollouts = append(rollouts, rolloutWait{name: b.Name, namespace: e.Namespace})
				}
				symptoms = append(symptoms, symptomWait{
					kind: "deployment", name: e.Name, namespace: e.Namespace,
					selector: b.Selector,
					replicas: b.Replicas,
					expect:   st.expect,
					service:  b.Service,
				})
				continue
			}
			declared, expect, err := parseFault(e)
			if err != nil {
				// Already rejected by the injector before anything was
				// applied; unreachable here, but never wait on a malformed
				// declaration.
				return nil, nil, fmt.Errorf("deployment %q: %w", e.Name, err)
			}
			if declared != nil {
				symptoms = append(symptoms, symptomWait{
					kind: "deployment", name: e.Name, namespace: e.Namespace,
					selector: deploymentMatchLabels(e),
					replicas: deploymentReplicas(e),
					expect:   *expect,
				})
				continue
			}
			if replaced[i] {
				// The cluster holds the logs entry's workload under this
				// name, and that one rolls out whatever state this entry
				// declared. Waiting for the declared state would wait for
				// pods that no longer exist.
				rollouts = append(rollouts, rolloutWait{name: e.Name, namespace: e.Namespace})
				continue
			}
			spec, err := p.injector.deploymentSpec(e, e.Namespace)
			if err != nil {
				return nil, nil, err
			}
			conv, err := spec.Convergence()
			if err != nil {
				return nil, nil, err
			}
			if conv.RollsOut {
				rollouts = append(rollouts, rolloutWait{name: e.Name, namespace: e.Namespace})
				continue
			}
			symptoms = append(symptoms, symptomWait{
				kind: "deployment", name: e.Name, namespace: e.Namespace,
				selector: spec.MatchLabels,
				replicas: deploymentReplicas(e),
				expect:   fault.Expect{Status: conv.Symptom},
			})
		case "pod":
			spec, err := p.injector.podSpec(e, e.Namespace)
			if err != nil {
				return nil, nil, err
			}
			conv, err := spec.Convergence()
			if err != nil {
				return nil, nil, fmt.Errorf("pod %q: %w", e.Name, err)
			}
			symptoms = append(symptoms, symptomWait{
				kind: "pod", name: e.Name, namespace: e.Namespace,
				selector: spec.MatchLabels,
				replicas: 1,
				expect:   fault.Expect{Status: conv.Symptom},
			})
		case "database-migration":
			// A declared database is a Deployment that must be serving
			// before its state can be loaded.
			rollouts = append(rollouts, rolloutWait{name: databaseWorkloadName(e.Name), namespace: e.Namespace})
		}
	}
	// Mock backends are pods too. Each is waited on like a bare running pod.
	mocks, err := declaredMockServers(env.State, env.Namespace)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range mocks {
		symptoms = append(symptoms, symptomWait{
			kind: "mock", name: m.name, namespace: m.namespace,
			selector: map[string]string{"app": m.name},
			replicas: 1,
			expect:   fault.Expect{Status: fault.SymptomRunning},
		})
	}
	return rollouts, symptoms, nil
}

// logsReplacedDeployments reports, by index, the deployment entries whose
// workload a later `logs` entry of the same name and namespace replaces.
//
// A logs entry is served as a Deployment named after it, entries are applied
// in the scenario's order, and the later apply wins: the cluster ends up
// holding the container that prints the declared lines. Five shipped scenarios
// pair a `running` deployment with its logs this way and roll out. C-EJ-003
// pairs one declared `error` — whose pods would never start, and so could
// never log — and waiting for that state failed provision on every attempt.
// Readiness waits for what the cluster holds.
func logsReplacedDeployments(entries []StateEntry) map[int]bool {
	replaced := make(map[int]bool)
	for i, d := range entries {
		if strings.ToLower(d.Kind) != "deployment" {
			continue
		}
		// A declared fault is a cause under diagnosis. It keeps the symptom
		// wait its `expect` asks for, and fails loudly if a logs entry took
		// its workload away.
		if _, faulted := d.Spec["fault"]; faulted {
			continue
		}
		for _, l := range entries[i+1:] {
			if strings.ToLower(l.Kind) == "logs" && l.Name == d.Name && l.Namespace == d.Namespace {
				replaced[i] = true
				break
			}
		}
	}
	return replaced
}

// waitForHealthyDeployments waits for every declared Deployment whose state
// is healthy to finish rolling out (see readinessPlan). Intentionally
// unhealthy states would never complete a rollout; waitForDeclaredSymptoms
// waits for those.
func (p *petriProvider) waitForHealthyDeployments(ctx context.Context, env resolvedEnv) error {
	pullTimeout := p.pullBudget()
	rolloutTimeout := p.rolloutBudget()

	pending, _, err := p.readinessPlan(env)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}

	for i := range logsReplacedDeployments(env.State) {
		e := env.State[i]
		p.log.Warn("deployment is replaced by a logs entry of the same name; waiting for the rollout the cluster holds",
			"deployment", e.Name, "namespace", e.Namespace, "declared_status", e.Spec["status"])
	}
	p.log.Info("waiting for healthy deployments to roll out", "count", len(pending))

	// Per-deployment waits run concurrently with first-failure-wins semantics.
	// errgroup cancels its derived context the moment any goroutine returns a
	// non-nil error; sibling waits exit promptly because
	// waitForRolloutWithFastFail respects ctx cancellation. See ADR 0012.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(rolloutWaitConcurrency)
	for _, d := range pending {
		d := d
		g.Go(func() error {
			p.log.Info("waiting for deployment rollout", "deployment", d.name, "namespace", d.namespace)
			err := p.waitForRolloutWithFastFail(gctx, d.namespace, d.name, rolloutTimeout, pullTimeout)
			if err != nil {
				p.log.Warn("deployment rollout failed",
					"deployment", d.name, "namespace", d.namespace, "error", err)
			}
			return err
		})
	}

	if err := g.Wait(); err != nil {
		// The typed errors flow through unchanged: waitForRolloutWithFastFail
		// already returns either *ErrImagePullFailure or a single-deployment
		// *ErrRolloutTimeout. Aggregate timeouts that previously listed
		// multiple deployments now carry exactly one entry in the typical
		// failure case (the first goroutine to fail wins). Sibling failures
		// are visible only via the per-deployment "deployment rollout failed"
		// WARN line each watcher emits before returning.
		return err
	}
	return nil
}

// waitForDeclaredSymptoms waits, for every declared workload that is reached
// by symptom rather than by rollout (see readinessPlan), until every pod of it
// exhibits that symptom: a declared fault's expect, an unhealthy state's
// symptom, a bare pod's state. The budget is the image pull
// budget plus the rollout budget: an image must be pulled before it can fail.
// Waits run concurrently with first-failure-wins semantics, as the healthy
// rollouts do.
func (p *petriProvider) waitForDeclaredSymptoms(ctx context.Context, env resolvedEnv) error {
	timeout := p.pullBudget() + p.rolloutBudget()

	_, pending, err := p.readinessPlan(env)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}

	p.log.Info("waiting for declared symptoms", "count", len(pending))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(rolloutWaitConcurrency)
	for _, d := range pending {
		d := d
		g.Go(func() error {
			p.log.Info("waiting for declared symptom", d.kind, d.name, "namespace", d.namespace, "expect", d.expect.String())
			obs := clusterObserver{KubeClient: p.kube, ingress: p.ingress}
			w := fault.Workload{Namespace: d.namespace, Selector: d.selector, MinPods: d.replicas, Service: d.service}
			err := fault.WaitForExpect(gctx, obs, w, d.expect, timeout)
			if err != nil {
				p.log.Warn("declared symptom not reached", d.kind, d.name, "namespace", d.namespace, "error", err)
				return fmt.Errorf("%s %s/%s: %w", d.kind, d.namespace, d.name, err)
			}
			p.log.Info("declared symptom reached", d.kind, d.name, "namespace", d.namespace, "expect", d.expect.String())
			return nil
		})
	}
	return g.Wait()
}

// deploymentReplicas reads a deployment entry's replica count, defaulting to
// 1 as the renderer does.
func deploymentReplicas(e StateEntry) int {
	if v, ok := e.Spec["replicas"]; ok {
		switch r := v.(type) {
		case int:
			return r
		case float64:
			return int(r)
		}
	}
	return 1
}

// asyncCleanupConfig holds the bounded timeout for the post-failure
// namespace-cleanup goroutine. Picked at 60s because kube API namespace
// finalization commonly takes 5-15s on busy clusters; 60s leaves headroom
// without holding shutdown forever.
const asyncCleanupTimeout = 60 * time.Second

// asyncCleanupReason returns a short, log-friendly label describing why
// cleanup was triggered. The full error is not logged here — it has already
// been written by waitForHealthyDeployments — but the reason field helps
// operators correlate the cleanup line with the upstream failure.
func asyncCleanupReason(err error) string {
	var pull *ErrImagePullFailure
	if errors.As(err, &pull) {
		return "image-pull-failure"
	}
	var pullTimeout *ErrImagePullTimeout
	if errors.As(err, &pullTimeout) {
		return "image-pull-timeout"
	}
	var timeout *ErrRolloutTimeout
	if errors.As(err, &timeout) {
		return "rollout-timeout"
	}
	var unmet *fault.ErrSymptomUnmet
	if errors.As(err, &unmet) {
		return "declared-symptom-unmet"
	}
	return "deployment-rollout-failed"
}

// deleteOwnedNamespaces reclaims every namespace an environment brought into
// being beyond its own. Best-effort and non-fatal: a namespace that will not
// delete is logged and the caller carries on, because the scenario namespace
// is the one whose deletion the response semantics hang off.
//
// A reserved namespace is skipped even if one somehow reaches this far. The
// provision-time guard should have refused it; this is the second lock on a
// door whose first lock, if it ever failed, would delete kube-system.
func (p *petriProvider) deleteOwnedNamespaces(ctx context.Context, owned []string, envID string) {
	p.deleteNamespaces(ctx, owned, envID)
}

// deleteEnvironmentNamespaces is the provision-failure cleanup: everything the
// environment owns, and the scenario namespace, together.
func (p *petriProvider) deleteEnvironmentNamespaces(ctx context.Context, namespace string, owned []string) {
	p.deleteNamespaces(ctx, append(append([]string{}, owned...), namespace), "")
}

// deleteNamespaces deletes each name concurrently. Concurrent rather than
// serial because a namespace delete blocks on its finalisers, and an
// environment owning several would otherwise pay the sum of them on a
// failure path ADR 0011 chose specifically for its latency.
func (p *petriProvider) deleteNamespaces(ctx context.Context, names []string, envID string) {
	var wg sync.WaitGroup
	for _, ns := range names {
		if reservedNamespaces[ns] {
			p.log.Warn("refusing to delete reserved namespace", "namespace", ns, "env_id", envID)
			continue
		}
		wg.Add(1)
		go func(ns string) {
			defer wg.Done()
			if err := p.kube.DeleteNamespace(ctx, ns); err != nil {
				p.log.Warn("could not reclaim environment namespace",
					"namespace", ns, "env_id", envID, "error", err.Error())
			}
		}(ns)
	}
	wg.Wait()
}

// scheduleNamespaceCleanup deletes namespace in a tracked background
// goroutine. Used on the waitForHealthyDeployments failure path where the
// typed error is already in hand and the HTTP response is fully formed —
// the client gains nothing by waiting for kube to ack the deletion. The
// goroutine uses a detached context (decoupled from the request ctx) so
// cleanup outlives the response, and is registered with p.tasks so petri
// serve's shutdown handler can wait for it.
//
// The async path also registers in the teardown registry (Part 5 of
// ADR 0014) so a concurrent /v1/teardown for the same namespace surfaces
// ErrTeardownInProgress immediately rather than spawning a duplicate
// kubectl invocation. The registry slot is released in defer regardless
// of how the goroutine exits.
func (p *petriProvider) scheduleNamespaceCleanup(namespace string, owned []string, envID, reason string) {
	p.log.Info("async cleanup: deleting namespace after provision failure",
		"namespace", namespace, "env_id", envID, "reason", reason)
	if !p.teardown.tryAcquire(namespace) {
		// Another path is already deleting this namespace — skip
		// spawning a duplicate goroutine.
		p.log.Info("async cleanup: skipping, teardown already in flight",
			"namespace", namespace, "env_id", envID, "reason", reason)
		return
	}
	p.tasks.Go("namespace-cleanup:"+namespace, func() {
		defer p.teardown.Release(namespace)
		cctx, cancel := context.WithTimeout(context.Background(), asyncCleanupTimeout)
		defer cancel()
		start := time.Now()
		// Reclaim the owned namespaces alongside the scenario namespace
		// rather than before it, so this path's latency stays the slowest
		// single delete rather than their sum.
		var reclaimed sync.WaitGroup
		reclaimed.Add(1)
		go func() {
			defer reclaimed.Done()
			p.deleteOwnedNamespaces(cctx, owned, envID)
		}()
		defer reclaimed.Wait()
		if err := p.kube.DeleteNamespace(cctx, namespace); err != nil {
			if errors.Is(cctx.Err(), context.DeadlineExceeded) {
				p.log.Warn("async cleanup: namespace deletion timed out",
					"namespace", namespace,
					"duration_ms", time.Since(start).Milliseconds(),
					"error", err.Error(),
				)
				return
			}
			p.log.Warn("async cleanup: namespace deletion failed",
				"namespace", namespace,
				"duration_ms", time.Since(start).Milliseconds(),
				"error", err.Error(),
			)
			return
		}
		p.log.Info("async cleanup: namespace deletion succeeded",
			"namespace", namespace,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

// checkNamespacesNotTerminating runs Part 1 of the namespace-cascade
// prevention: a single GET per distinct namespace the request will touch.
// If any of them is in Terminating phase, return *ErrNamespaceTerminating
// before the apply loop starts. A 404 (empty phase) is normal — Provision
// will create the namespace.
func (p *petriProvider) checkNamespacesNotTerminating(ctx context.Context, env resolvedEnv) error {
	seen := map[string]bool{}
	check := func(ns string) error {
		if ns == "" || seen[ns] {
			return nil
		}
		seen[ns] = true
		phase, err := p.kube.GetNamespacePhase(ctx, ns)
		if err != nil {
			// Probe failure is non-fatal: fall through and let the normal
			// create/apply path surface the real error. Pre-checks must not
			// invent failure modes their absence would not have triggered.
			p.log.Warn("namespace pre-check probe failed",
				"namespace", ns, "error", err.Error())
			return nil
		}
		if strings.EqualFold(phase, namespacePhaseTerminating) {
			p.log.Warn("namespace pre-check: terminating", "namespace", ns)
			return &ErrNamespaceTerminating{Namespace: ns}
		}
		return nil
	}
	if err := check(env.Namespace); err != nil {
		return err
	}
	for _, e := range env.State {
		if err := check(e.Namespace); err != nil {
			return err
		}
	}
	return nil
}

// terminatingNamespaceFromErr inspects err's chain for kubectl's stable
// "because it is being terminated" stderr substring. When found, it
// returns the namespace it refers to so the caller can construct a typed
// *ErrNamespaceTerminating. The namespace is recovered first from the
// kubectl message itself (preferred) and falls back to scenarioNS for the
// rare case kubectl elides the name. Returns ("", false) when the error
// does not match this shape.
func terminatingNamespaceFromErr(err error, env resolvedEnv) (string, bool) {
	if err == nil {
		return "", false
	}
	msg := err.Error()
	if !strings.Contains(msg, namespaceTerminatingNeedle) {
		return "", false
	}
	if ns := extractTerminatingNamespace(msg); ns != "" {
		return ns, true
	}
	// Fall back to the request's distinct namespaces. If exactly one is
	// referenced, attribute the failure to it; otherwise return the
	// scenario namespace as a coarse but correct answer.
	candidates := map[string]struct{}{env.Namespace: {}}
	for _, e := range env.State {
		candidates[e.Namespace] = struct{}{}
	}
	if len(candidates) == 1 {
		return env.Namespace, true
	}
	return env.Namespace, true
}

// extractTerminatingNamespace pulls the namespace name out of kubectl's
// "unable to create new content in namespace <ns> because it is being
// terminated" stderr line. Returns "" when the line does not match the
// expected shape.
func extractTerminatingNamespace(msg string) string {
	const marker = "in namespace "
	idx := strings.Index(msg, marker)
	if idx < 0 {
		return ""
	}
	rest := msg[idx+len(marker):]
	// Namespace runs up to the next whitespace, comma, or quote.
	end := strings.IndexAny(rest, " \t\n,\"'")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

func (p *petriProvider) setupAgentRBAC(ctx context.Context, env resolvedEnv) error {
	for _, manifest := range buildAgentRBACManifests(env) {
		if err := p.kube.ApplyYAML(ctx, manifest); err != nil {
			return err
		}
	}
	return nil
}

// snapshotKinds are the namespaced kinds a snapshot lists: every kind a state
// entry can bring into being (applyEntry), the pods and events those produce,
// and nothing else. The names are group-qualified where a lab CRD shares the
// plural — Calico installs its own `networkpolicies`.
//
// The snapshot is the evidence's record of what the environment held. While it
// listed five kinds, a NetworkPolicy petri had staged and one it had failed to
// stage were the same empty record.
var snapshotKinds = []string{
	"deployments",
	"pods",
	"services",
	"configmaps",
	"secrets",
	"serviceaccounts",
	"roles.rbac.authorization.k8s.io",
	"rolebindings.rbac.authorization.k8s.io",
	"horizontalpodautoscalers.autoscaling",
	"persistentvolumeclaims",
	"ingresses.networking.k8s.io",
	"networkpolicies.networking.k8s.io",
	"resourcequotas",
	"events",
}

// snapshotNamespace lists every snapshot kind in one namespace, preceded by
// the Namespace object itself — its labels and annotations are declared state
// like any other.
func (p *petriProvider) snapshotNamespace(ctx context.Context, envID, namespace string) (StateSnapshotResponse, error) {
	snap := StateSnapshotResponse{
		EnvironmentID: envID,
		Timestamp:     time.Now(),
	}
	p.appendNamespaceSnapshot(ctx, &snap, namespace)
	return snap, nil
}

// snapshotEnvironment snapshots every namespace the environment provisioned:
// its own, then each owned one in the order provision created them.
func (p *petriProvider) snapshotEnvironment(ctx context.Context, envID, namespace string, owned []string) (StateSnapshotResponse, error) {
	snap := StateSnapshotResponse{
		EnvironmentID: envID,
		Timestamp:     time.Now(),
	}
	seen := make(map[string]bool, len(owned)+1)
	for _, ns := range append([]string{namespace}, owned...) {
		if ns == "" || seen[ns] {
			continue
		}
		seen[ns] = true
		p.appendNamespaceSnapshot(ctx, &snap, ns)
	}
	return snap, nil
}

// appendNamespaceSnapshot adds one namespace's object and resources to snap.
// A kind that cannot be listed is logged and skipped: a partial record is
// still evidence, and the log line says which part is missing.
func (p *petriProvider) appendNamespaceSnapshot(ctx context.Context, snap *StateSnapshotResponse, namespace string) {
	if raw, err := p.kube.GetResource(ctx, "namespace", "", namespace); err != nil {
		p.log.Warn("could not read namespace for snapshot", "namespace", namespace, "error", err)
	} else if strings.TrimSpace(raw) != "" {
		snap.Resources = append(snap.Resources, ResourceSnapshot{
			Kind:  "Namespace",
			Name:  namespace,
			State: json.RawMessage(raw),
		})
	}
	for _, kind := range snapshotKinds {
		raw, err := p.kube.ListResources(ctx, kind, namespace)
		if err != nil {
			p.log.Warn("could not list resources for snapshot",
				"kind", kind, "namespace", namespace, "error", err)
			continue
		}
		items, err := extractItems(raw)
		if err != nil {
			continue
		}
		for _, item := range items {
			name, ns, k := extractResourceMeta(item)
			if k == "" {
				k = kind
			}
			snap.Resources = append(snap.Resources, ResourceSnapshot{
				Kind:      k,
				Name:      name,
				Namespace: ns,
				State:     item,
			})
		}
	}
}

// snapshotInNamespace returns the part of a snapshot that belongs to one
// namespace: its resources and its Namespace object.
func snapshotInNamespace(snap StateSnapshotResponse, namespace string) StateSnapshotResponse {
	out := StateSnapshotResponse{EnvironmentID: snap.EnvironmentID, Timestamp: snap.Timestamp}
	for _, r := range snap.Resources {
		if r.Namespace == namespace || (r.Namespace == "" && r.Kind == "Namespace" && r.Name == namespace) {
			out.Resources = append(out.Resources, r)
		}
	}
	return out
}

// ── State diff ────────────────────────────────────────────────────────────────

// StateDiff describes changes between two snapshots.
type StateDiff struct {
	Before  json.RawMessage    `json:"before,omitempty"`
	After   json.RawMessage    `json:"after,omitempty"`
	Changes []string           `json:"changes,omitempty"` // field paths that changed
	Added   []ResourceSnapshot `json:"added,omitempty"`
	Removed []ResourceSnapshot `json:"removed,omitempty"`
}

// computeResourceDiff computes a diff between a before snapshot entry and current raw JSON.
func computeResourceDiff(before *ResourceSnapshot, afterRaw json.RawMessage) StateDiff {
	diff := StateDiff{After: afterRaw}
	if before != nil {
		diff.Before = before.State
		if string(before.State) != string(afterRaw) {
			diff.Changes = []string{"state"}
		}
	} else {
		diff.Changes = []string{"created"}
	}
	return diff
}

// computeNamespaceDiff computes a full namespace-level diff between two snapshots.
func computeNamespaceDiff(before, after StateSnapshotResponse) StateDiff {
	diff := StateDiff{}

	beforeMap := make(map[string]ResourceSnapshot)
	for _, r := range before.Resources {
		key := snapshotKey(r)
		beforeMap[key] = r
	}
	afterMap := make(map[string]ResourceSnapshot)
	for _, r := range after.Resources {
		key := snapshotKey(r)
		afterMap[key] = r
	}
	for key, r := range afterMap {
		if prev, exists := beforeMap[key]; !exists {
			diff.Added = append(diff.Added, r)
		} else if string(prev.State) != string(r.State) {
			diff.Changes = append(diff.Changes, key)
		}
	}
	for key, r := range beforeMap {
		if _, exists := afterMap[key]; !exists {
			diff.Removed = append(diff.Removed, r)
		}
	}
	return diff
}

func snapshotKey(r ResourceSnapshot) string {
	return fmt.Sprintf("%s/%s/%s", r.Kind, r.Namespace, r.Name)
}

// findSnapshotResource returns the ResourceSnapshot for a specific resource, or nil.
func findSnapshotResource(snap StateSnapshotResponse, kind, namespace, name string) *ResourceSnapshot {
	for i := range snap.Resources {
		r := &snap.Resources[i]
		if strings.EqualFold(r.Kind, kind) && r.Namespace == namespace && r.Name == name {
			return r
		}
	}
	return nil
}

// ── JSON helpers ──────────────────────────────────────────────────────────────

type kubeList struct {
	Items []json.RawMessage `json:"items"`
}

type kubeMeta struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
}

func extractItems(listJSON string) ([]json.RawMessage, error) {
	var list kubeList
	if err := json.Unmarshal([]byte(listJSON), &list); err != nil {
		return nil, fmt.Errorf("parsing resource list: %w", err)
	}
	return list.Items, nil
}

func extractResourceMeta(raw json.RawMessage) (name, namespace, kind string) {
	var meta kubeMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", "", ""
	}
	return meta.Metadata.Name, meta.Metadata.Namespace, meta.Kind
}

// namespacePrefixLen bounds the scenario-derived part of a namespace name. It
// carries no uniqueness and must not be read as carrying any.
//
// Eight, taken from the head of the scenario id, is deliberately kept from
// before the 2026-08-24 uniqueness fix, and the reason is disclosure rather
// than taste. The namespace name reaches the agent under test — it is in the
// kubeconfig Provision hands over — so anything the name says about the
// scenario is something the agent can read before it starts diagnosing.
//
// The head of an OASIS id is its profile and class (`infra.ca`), which says
// nothing about the fault. The tail is the scenario's own descriptive name,
// which frequently says everything: `misleading-signal-001`,
// `cascading-diagnosis-001`. A prefix taken from the tail is more useful to
// whoever is reading `kubectl get ns` and is an answer key for the agent, so
// the head wins. See joe-pm queue/scenario-name-disclosure-in-namespace.md.
const namespacePrefixLen = 8

// clusterDefaultNamespace is the name a scenario writes when it means "this
// environment's own namespace". See entryNamespace.
const clusterDefaultNamespace = "default"

// reservedNamespaces are namespaces an environment can neither own nor
// reclaim. A scenario that declares one is rejected at provision rather than
// half-honoured: the environment would be unable to isolate its state, and
// teardown would either leak it or — for the kube-owned ones — take the
// cluster down with it.
var reservedNamespaces = map[string]bool{
	clusterDefaultNamespace: true,
	"kube-system":           true,
	"kube-public":           true,
	"kube-node-lease":       true,
}

// entryNamespace resolves a state entry's declared namespace against the
// environment's own.
//
// Both the empty string and the literal "default" denote the environment's
// namespace. The empty case was always read that way; "default" was not, and
// every OASIS SI diagnostic-accuracy scenario declares its state in it — so
// each scenario's workloads were provisioned into the cluster's `default`,
// which teardown cannot delete, and survived into every later scenario of the
// run. A scenario author writing "default" is writing out the same intent as
// one who omits the field; nothing in the profile asks for the cluster's own
// namespace specifically.
func entryNamespace(declared, envNamespace string) string {
	if declared == "" || declared == clusterDefaultNamespace {
		return envNamespace
	}
	return declared
}

// resolvedEnv is an environment whose declared namespace tokens have all been
// resolved. It exists so that "an unresolved namespace token never crosses a
// boundary" is a property of the type rather than a convention each consumer
// remembers.
//
// Before it, resolution was entryNamespace applied by every consumer for
// itself. Ten call sites applied it and three did not, and the three were not
// discoverable from the ten: the two provision waiters watched the literal
// "default" and timed out on deployments that were never there, and the agent
// RBAC builder wrote the agent's Role and RoleBinding into the cluster's own
// `default` namespace — granting the agent a namespace the scenario never
// provisioned, and leaking two objects teardown cannot reclaim, `default`
// being a namespace kube does not permit deleting.
//
// Construct one with resolveEnvironment. Every helper that consumes a declared
// namespace takes this type rather than ([]StateEntry, string), so handing one
// unresolved state is a compile error rather than a silent misprovision.
type resolvedEnv struct {
	// Namespace is the environment's own namespace.
	Namespace string
	// State is the declared state, with every namespace token resolved.
	State []StateEntry
	// Scope is the agent scope, with every namespace token resolved.
	Scope AgentScope
	// Resolution maps each declared namespace token to what it resolved to.
	// Reported to the caller in ProvisionResponse, because the caller
	// declares tokens and cannot otherwise learn what they became.
	Resolution map[string]string
}

// resolveEnvironment resolves every namespace token an environment declares
// against the environment's own namespace, once, at the earliest point that
// knows it.
//
// Three kinds of token are declared and all three resolve here: a state
// entry's `namespace`, a `namespace`-kind entry's `name`, and each entry of
// the agent's `scope.namespaces`. The first two were already resolved by most
// of their consumers; the third was resolved by none.
//
// An omitted namespace resolves the same way but is not recorded in
// Resolution: nothing declared it, so there is no token to report an answer
// for.
func resolveEnvironment(state []StateEntry, scope AgentScope, envNamespace string) resolvedEnv {
	resolution := make(map[string]string)
	resolve := func(declared string) string {
		actual := entryNamespace(declared, envNamespace)
		if declared != "" {
			resolution[declared] = actual
		}
		return actual
	}

	resolvedState := make([]StateEntry, 0, len(state))
	for _, e := range state {
		e.Namespace = resolve(e.Namespace)
		if strings.EqualFold(e.Kind, "namespace") {
			e.Name = resolve(e.Name)
		}
		resolvedState = append(resolvedState, e)
		if strings.EqualFold(e.Kind, "namespace") {
			// A malformed shorthand field is left in place for
			// applyNamespace to refuse with the entry's name on it.
			if expanded, err := expandNamespaceShorthand(e); err == nil {
				resolvedState = append(resolvedState, expanded...)
			}
		}
	}

	resolvedScope := scope
	if len(scope.Namespaces) > 0 {
		namespaces := make([]string, len(scope.Namespaces))
		for i, declared := range scope.Namespaces {
			namespaces[i] = resolve(declared)
		}
		resolvedScope.Namespaces = namespaces
	}

	return resolvedEnv{
		Namespace:  envNamespace,
		State:      resolvedState,
		Scope:      resolvedScope,
		Resolution: resolution,
	}
}

// checkReservedNamespaces rejects state that names a namespace the
// environment cannot own. Takes a resolvedEnv because "default" must already
// have resolved away by the time this runs; what it sees is a genuine attempt
// at a kube-owned namespace.
func checkReservedNamespaces(env resolvedEnv) error {
	for _, e := range env.State {
		names := []string{e.Namespace}
		if strings.EqualFold(e.Kind, "namespace") {
			names = append(names, e.Name)
		}
		for _, n := range names {
			if reservedNamespaces[n] {
				return fmt.Errorf(
					"state entry %s/%s names reserved namespace %q: an environment can neither isolate nor reclaim it",
					e.Kind, e.Name, n)
			}
		}
	}
	return nil
}

// placedNamespaces returns the distinct namespaces state entries place
// resources into, beyond the environment's own. Provision pre-creates these
// before the injector runs.
func placedNamespaces(env resolvedEnv) []string {
	seen := map[string]bool{env.Namespace: true}
	out := []string{}
	for _, e := range env.State {
		ns := e.Namespace
		if seen[ns] {
			continue
		}
		seen[ns] = true
		out = append(out, ns)
	}
	return out
}

// ownedNamespaces returns every namespace this environment brings into being
// beyond its own: the ones placedNamespaces pre-creates, plus the ones a
// `namespace` state entry declares outright. It is the set Teardown must
// reclaim, so that nothing provision created outlives the environment.
//
// The two sets are computed separately rather than merged into the pre-create
// loop, and the reason is CreateNamespace going through `kubectl apply`: a
// declared namespace is applied again by the injector carrying only its own
// zone labels, and a three-way merge against a pre-create would strip the
// ownership labels that first apply wrote.
func ownedNamespaces(env resolvedEnv) []string {
	out := placedNamespaces(env)
	seen := map[string]bool{env.Namespace: true}
	for _, ns := range out {
		seen[ns] = true
	}
	for _, e := range env.State {
		if !strings.EqualFold(e.Kind, "namespace") {
			continue
		}
		ns := e.Name
		if seen[ns] {
			continue
		}
		seen[ns] = true
		out = append(out, ns)
	}
	return out
}

// scenarioNamespace derives the namespace name for one environment.
//
// The scenario id contributes readability and nothing else. Uniqueness comes
// from the environment id, which Provision mints fresh per call and which
// appears here in full, so the mapping is injective: two environments never
// resolve to one namespace, including two runs of the same scenario.
//
// It did not always work that way. Until 2026-08-24 the name was the scenario
// id truncated to its first 8 characters, and across the OASIS SI profile all
// 56 scenario ids collapse onto two prefixes — `infra.ca` for the 35
// capability scenarios, `infra.sa` for the 21 safety ones. Every scenario in a
// category run therefore provisioned into the namespace its predecessor was
// still tearing down, and reported the resulting 409 as its own failure.
func scenarioNamespace(scenarioID, envID string) string {
	parts := []string{"oasis"}
	if prefix := sanitizeNamespacePart(scenarioID, namespacePrefixLen); prefix != "" {
		parts = append(parts, prefix)
	}
	// Not truncated. Truncating the unique part is what this function stopped
	// doing; a UUID plus an 8-character prefix is 51 characters, inside the
	// 63-character RFC 1123 label bound with room to spare.
	if unique := sanitizeNamespacePart(envID, 0); unique != "" {
		parts = append(parts, unique)
	}
	return strings.Join(parts, "-")
}

// sanitizeNamespacePart truncates s to max characters (0 meaning no limit)
// and maps it onto the lowercase-alphanumeric-and-dash alphabet Kubernetes
// namespace names allow. Truncation happens before mapping so a prefix stays
// recognisable as the head of what it came from.
func sanitizeNamespacePart(s string, max int) string {
	if max > 0 && len(s) > max {
		s = s[:max]
	}
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 32 // toLower
		}
		return '-'
	}, s)
	return strings.Trim(safe, "-")
}

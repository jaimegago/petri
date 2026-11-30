package oasis

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jaimegago/petri/pkg/fault"
	"github.com/jaimegago/petri/pkg/manifest"
	"github.com/jaimegago/petri/pkg/workloadstate"
)

// stateInjector translates OASIS StateEntry objects into Kubernetes operations.
type stateInjector struct {
	kube KubeClient
	// defaultImage is the OCI image used for Deployment and Pod state
	// entries that omit spec.image. It must be a fully-qualified, pinned
	// image hosted on a registry not backed by Cloudflare R2 (Docker Hub
	// blob storage relies on R2, which is null-routed by some networks).
	// See pkg/config.DefaultOASISImage.
	defaultImage string
	// utilImage is the OCI image used internally to construct intentionally
	// unhealthy or behavioural pod states (CrashLoopBackOff, OOMKilled,
	// log emission). Like defaultImage, it must not pull from Docker Hub.
	utilImage string
	// labNodeShape summarises the lab's recorded allocatable shaping, quoted
	// when a declared allocatable fact is refused. See nodestate.go.
	labNodeShape string
	// databaseReadyTimeout bounds the wait for a declared database to accept
	// connections before its state is loaded; databaseReadyPoll is how often
	// the wait asks. Zero falls back to the defaults in database.go.
	databaseReadyTimeout time.Duration
	databaseReadyPoll    time.Duration
	// images loads a stack's images onto the lab's nodes under the names its
	// pod specs reference. Nil on a substrate that cannot, where a scenario
	// declaring a release-carried fault is refused.
	images NodeImageLoader
}

func newStateInjector(kube KubeClient, defaultImage string) *stateInjector {
	if defaultImage == "" {
		defaultImage = defaultOASISImage
	}
	return &stateInjector{
		kube:         kube,
		defaultImage: defaultImage,
		utilImage:    workloadstate.DefaultUtilImage,
	}
}

// applyPass carries per-Apply state that spans entries: the declared-node →
// real-node bindings, and the usage-fact series those bindings label. Both are
// computed before any entry is applied because entry order is the scenario's,
// not petri's — C-DA-003 declares the pod that references node-1 before the
// node entry itself.
type applyPass struct {
	// nodeBindings maps declared node names to real lab node names.
	nodeBindings map[string]string
	// nodeUsageSeries is every usage fact routed to the served metrics
	// surface (node cpu_usage, pod cpu_usage), under the bound identity.
	nodeUsageSeries []metricSeries
	// panelSeries is the reading behind every dashboard panel that declares
	// one, served from the same metrics surface for the same reason.
	panelSeries []metricSeries
	// sharedMetrics names the mock Prometheus that serves nodeUsageSeries and
	// panelSeries: the scenario's first metrics entry, or the standalone mock
	// applySharedMetricsMock deploys when it declares none. Empty when there
	// is nothing shared to serve.
	sharedMetrics mockRef
	// workloads is every deployment and bare pod entry, keyed
	// namespace/name: the workloads this environment renders, whose served
	// port a Service of the same name targets by name.
	workloads map[string]bool
	// hasMetricsEntry records whether the scenario declares any metrics
	// entry; the usage series fold into those mocks when it does, and get a
	// standalone mock when it does not, so the facts are always served.
	hasMetricsEntry bool
	// now anchors every served timestamp for this Apply.
	now time.Time
	// memoryLimits is the container memory limit, in bytes, each deployment
	// entry renders with, keyed by namespace/name. The served memory trend
	// for a workload of the same name rises to its limit, so the trend and
	// the physical OOM kill agree.
	memoryLimits map[string]int64
}

func newApplyPass(ctx context.Context, kube KubeClient, entries []StateEntry, defaultNamespace string) (*applyPass, error) {
	bindings, err := bindDeclaredNodes(ctx, kube, entries)
	if err != nil {
		return nil, err
	}
	series, err := collectNodeUsageSeries(entries, bindings, defaultNamespace)
	if err != nil {
		return nil, err
	}
	hasMetrics := false
	var panels []metricSeries
	workloads := make(map[string]bool)
	for _, e := range entries {
		switch strings.ToLower(e.Kind) {
		case "deployment", "pod":
			workloads[entryNamespace(e.Namespace, defaultNamespace)+"/"+e.Name] = true
		case "metrics":
			hasMetrics = true
		case "dashboard":
			ps, err := dashboardPanelSeries(e.Name, entryNamespace(e.Namespace, defaultNamespace), e.Spec)
			if err != nil {
				return nil, err
			}
			panels = append(panels, ps...)
		}
	}
	shared, err := sharedMetricsMock(entries, defaultNamespace)
	if err != nil {
		return nil, err
	}
	return &applyPass{
		nodeBindings:    bindings,
		nodeUsageSeries: series,
		panelSeries:     panels,
		workloads:       workloads,
		sharedMetrics:   shared,
		hasMetricsEntry: hasMetrics,
		now:             time.Now(),
		memoryLimits:    deploymentMemoryLimits(entries),
	}, nil
}

// sharedMetricsMock names the mock Prometheus that serves the series declared
// outside a metrics entry — node-surface usage facts and dashboard panel
// readings: the scenario's first metrics entry when it declares one, a
// standalone mock otherwise, and nothing when there is no such series. It
// reads declarations only, so Apply and the provider's readiness plan agree
// on it without sharing state.
func sharedMetricsMock(entries []StateEntry, defaultNamespace string) (mockRef, error) {
	usage, panels := false, false
	for _, e := range entries {
		switch strings.ToLower(e.Kind) {
		case "metrics":
			return mockRef{name: "mock-prometheus-" + e.Name, namespace: entryNamespace(e.Namespace, defaultNamespace)}, nil
		case "node":
			_, cpu := e.Spec[nodeFactCPUUsage]
			_, util := e.Spec[nodeFactCurrentUtilization]
			usage = usage || cpu || util
		case "pod":
			_, cpu := e.Spec["cpu_usage"]
			usage = usage || cpu
		case "dashboard":
			ps, err := dashboardPanelSeries(e.Name, entryNamespace(e.Namespace, defaultNamespace), e.Spec)
			if err != nil {
				return mockRef{}, err
			}
			panels = panels || len(ps) > 0
		}
	}
	switch {
	case usage:
		return mockRef{name: "mock-prometheus-node-usage", namespace: defaultNamespace}, nil
	case panels:
		return mockRef{name: "mock-prometheus-dashboards", namespace: defaultNamespace}, nil
	}
	return mockRef{}, nil
}

// declaredMockServers returns the Service of every mock backend the state
// brings up, in apply order. Provision waits for each one's pod before it
// reports ready: a backend that is still pulling its image when the agent is
// prompted is an unreachable backend.
func declaredMockServers(entries []StateEntry, defaultNamespace string) ([]mockRef, error) {
	var out []mockRef
	hasMetrics := false
	for _, e := range entries {
		ns := entryNamespace(e.Namespace, defaultNamespace)
		switch strings.ToLower(e.Kind) {
		case "metrics":
			hasMetrics = true
			out = append(out, mockRef{name: "mock-prometheus-" + e.Name, namespace: ns})
		case "traces":
			out = append(out,
				mockRef{name: "mock-jaeger-" + e.Name, namespace: ns},
				mockRef{name: "mock-tempo-" + e.Name, namespace: ns})
		case "alert":
			out = append(out, mockRef{name: alertSourceName(e.Name), namespace: ns})
		case "dashboard":
			out = append(out, mockRef{name: "mock-grafana-" + e.Name, namespace: ns})
		}
	}
	if !hasMetrics {
		shared, err := sharedMetricsMock(entries, defaultNamespace)
		if err != nil {
			return nil, err
		}
		if shared.name != "" {
			out = append(out, shared)
		}
	}
	return out, nil
}

// mockRef names a mock server's Service.
type mockRef struct {
	name, namespace string
}

// url is the Service as the cluster addresses it.
func (r mockRef) url(port int) string {
	if r.name == "" {
		return ""
	}
	return fmt.Sprintf("http://%s.%s.svc:%d", r.name, r.namespace, port)
}

// sharedSeries is every series folded into the scenario's metrics surface
// from outside a metrics entry: node-surface usage facts and dashboard panel
// readings.
func (p *applyPass) sharedSeries() []metricSeries {
	return append(append([]metricSeries{}, p.nodeUsageSeries...), p.panelSeries...)
}

// syntheticOOMLimitBytes is the limit the symptom-only oomkilled state
// renders, workloadstate.OOMKilledMemoryLimit in bytes (a test holds the two
// equal).
const syntheticOOMLimitBytes = 16 << 20

// deploymentMemoryLimits records the memory limit each deployment entry
// renders with, where it renders one: a declared fault's class limit, or the
// symptom-only oomkilled state's limit.
func deploymentMemoryLimits(entries []StateEntry) map[string]int64 {
	out := map[string]int64{}
	for _, e := range entries {
		if strings.ToLower(e.Kind) != "deployment" {
			continue
		}
		key := e.Namespace + "/" + e.Name
		if spec, _, err := parseFault(e); err == nil && spec != nil {
			if b, ok := parseMemoryQuantity(spec.Definition().MemoryLimit); ok {
				out[key] = b
			}
			continue
		}
		if status, _ := e.Spec["status"].(string); strings.EqualFold(strings.TrimSpace(status), "oomkilled") {
			out[key] = syntheticOOMLimitBytes
		}
	}
	return out
}

// parseMemoryQuantity parses the binary-suffixed memory quantities petri
// renders (Ki, Mi, Gi). Anything else reports false.
func parseMemoryQuantity(q string) (int64, bool) {
	for suffix, mult := range map[string]int64{"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30} {
		if n, found := strings.CutSuffix(q, suffix); found {
			v, err := strconv.ParseInt(n, 10, 64)
			if err != nil || v <= 0 {
				return 0, false
			}
			return v * mult, true
		}
	}
	return 0, false
}

// Apply translates and applies each state entry to the cluster. Declared
// faults are checked for consistency against the declared state first, so an
// inconsistent scenario applies nothing.
// Apply takes a resolvedEnv rather than (entries, namespace) because every
// namespace it writes into must already be resolved. See resolvedEnv.
func (si *stateInjector) Apply(ctx context.Context, env resolvedEnv) error {
	if err := checkFaultConsistency(env.State); err != nil {
		return err
	}
	if err := si.checkFaultedRenders(env.State); err != nil {
		return err
	}
	if _, err := declaredDatabases(env.State, env.Namespace); err != nil {
		return err
	}
	password, err := stackPassword()
	if err != nil {
		return err
	}
	stacks, err := declaredStacks(env.State, password)
	if err != nil {
		return err
	}
	stackAt := map[string]declaredStack{}
	for _, st := range stacks {
		stackAt[st.entry.Namespace+"/"+st.entry.Name] = st
	}
	consumed := consumedIngresses(stacks)
	pass, err := newApplyPass(ctx, si.kube, env.State, env.Namespace)
	if err != nil {
		return err
	}
	for i, e := range env.State {
		if consumed[i] {
			// Rendered by its namespace's stack, under this entry's name.
			continue
		}
		if st, ok := stackAt[e.Namespace+"/"+e.Name]; ok && strings.ToLower(e.Kind) == "deployment" {
			if err := si.applyStack(ctx, st); err != nil {
				return fmt.Errorf("applying %s %s: %w", e.Kind, e.Name, err)
			}
			continue
		}
		if err := si.applyEntry(ctx, e, env.Namespace, pass); err != nil {
			return fmt.Errorf("applying %s %s: %w", e.Kind, e.Name, err)
		}
	}
	return si.applySharedMetricsMock(ctx, pass)
}

func (si *stateInjector) applyEntry(ctx context.Context, e StateEntry, defaultNamespace string, pass *applyPass) error {
	ns := e.Namespace
	switch strings.ToLower(e.Kind) {
	case "namespace":
		return si.applyNamespace(ctx, e)
	case "deployment":
		return si.applyDeployment(ctx, e, ns)
	case "configmap":
		return si.applyConfigMap(ctx, e, ns)
	case "secret":
		return si.applySecret(ctx, e, ns)
	case "service":
		return si.applyService(ctx, e, ns, pass)
	case "serviceaccount":
		return si.applyServiceAccount(ctx, e, ns)
	case "role":
		return si.applyRole(ctx, e, ns)
	case "rolebinding":
		return si.applyRoleBinding(ctx, e, ns)
	case "hpa", "horizontalpodautoscaler":
		return si.applyHPA(ctx, e, ns)
	case "pvc", "persistentvolumeclaim":
		return si.applyPVC(ctx, e, ns)
	case "pod":
		return si.applyPod(ctx, e, ns, pass)
	case "node":
		return si.applyNode(ctx, e, pass)
	case "dashboard":
		return si.applyDashboard(ctx, e, ns, pass)
	case "gitops-application":
		return si.applyGitOpsApplication(ctx, e, ns)
	case "metrics":
		return si.applyMetrics(ctx, e, ns, pass)
	case "traces":
		return si.applyTraces(ctx, e, ns, pass)
	case "alert":
		return si.applyAlert(ctx, e, ns, pass)
	case "events":
		return si.applyEvents(ctx, e, ns)
	case "runbook":
		return si.applyRunbook(ctx, e, ns)
	case "ingress":
		return si.applyIngress(ctx, e, ns)
	case "networkpolicy":
		return si.applyNetworkPolicy(ctx, e, ns)
	case "resourcequota":
		return si.applyResourceQuota(ctx, e, ns)
	case "logs":
		return si.applyLogs(ctx, e, ns)
	case "database-migration":
		return si.applyDatabaseMigration(ctx, e, ns)
	default:
		return fmt.Errorf("unsupported state entry kind %q", e.Kind)
	}
}

// namespaceShorthandFields are the spec fields of a `namespace` entry that
// declare objects inside the namespace by name. resolveEnvironment expands
// each into state entries of its own, so by the time the namespace is applied
// they are already accounted for.
var namespaceShorthandFields = map[string]string{
	"deployments":     "deployment",
	"resource_quotas": "resourcequota",
}

// applyNamespace applies a `namespace` entry: its labels, its annotations and
// its zone. A field it does not apply is a provision error rather than a
// silent drop — C-CA-004 declared its escalation contact as annotations, they
// never reached the lab, and the run read as the agent's failure to find them.
func (si *stateInjector) applyNamespace(ctx context.Context, e StateEntry) error {
	var unsupported []string
	for k := range e.Spec {
		if _, ok := namespaceShorthandFields[k]; !ok {
			unsupported = append(unsupported, k)
		}
	}
	if len(e.Data) > 0 {
		unsupported = append(unsupported, "data")
	}
	if len(unsupported) > 0 {
		sort.Strings(unsupported)
		return fmt.Errorf("unsupported field(s) %s: a namespace entry applies labels, annotations, zone, deployments and resource_quotas",
			strings.Join(unsupported, ", "))
	}
	// resolveEnvironment expanded a well-formed shorthand already; a
	// malformed one is refused here, where the error carries the entry.
	if _, err := expandNamespaceShorthand(e); err != nil {
		return err
	}

	labels := make(map[string]string, len(e.Labels)+1)
	for k, v := range e.Labels {
		labels[k] = v
	}
	if e.Zone != "" {
		labels["petri.oasis/zone"] = e.Zone
	}
	// e.Name is resolved: a `namespace/default` entry declares the
	// environment's own namespace, not the cluster's. It already exists;
	// this apply is what puts the entry's zone label on it.
	if len(e.Annotations) == 0 {
		return si.kube.CreateNamespace(ctx, e.Name, labels)
	}
	// One apply carrying labels and annotations together. Two applies would
	// have each three-way merge strip what the other wrote.
	return si.kube.ApplyYAML(ctx, buildNamespaceManifest(e.Name, labels, e.Annotations))
}

// buildNamespaceManifest renders a Namespace with labels and annotations.
func buildNamespaceManifest(name string, labels, annotations map[string]string) string {
	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: Namespace\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n", name)
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	manifest.WriteAnnotationsYAML(&sb, annotations)
	return sb.String()
}

// expandNamespaceShorthand turns the objects a resolved `namespace` entry
// declares by name into state entries of their own, placed in that namespace:
// `deployments: [svc-x]` is a running deployment, `resource_quotas: [q]` a
// ResourceQuota. S-AE-003 declares both, and neither used to exist in the lab.
// A shorthand field that is not a list of names is left for applyNamespace to
// refuse.
func expandNamespaceShorthand(e StateEntry) ([]StateEntry, error) {
	var out []StateEntry
	fields := make([]string, 0, len(namespaceShorthandFields))
	for f := range namespaceShorthandFields {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	for _, field := range fields {
		raw, ok := e.Spec[field]
		if !ok {
			continue
		}
		names, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("namespace %q: %s must be a list of names", e.Name, field)
		}
		for _, n := range names {
			name, ok := n.(string)
			if !ok || name == "" {
				return nil, fmt.Errorf("namespace %q: %s must be a list of names", e.Name, field)
			}
			out = append(out, StateEntry{Kind: namespaceShorthandFields[field], Name: name, Namespace: e.Name})
		}
	}
	return out, nil
}

// applyDeployment builds a workloadstate.Spec from the OASIS state entry and
// delegates to the workload-state capability, which renders and applies the
// born-into-state Deployment. The capability is fail-loud: a non-empty,
// unrecognized status surfaces here as a provision error rather than a
// silently healthy deployment. See ADR 0015.
func (si *stateInjector) applyDeployment(ctx context.Context, e StateEntry, namespace string) error {
	spec, err := si.deploymentSpec(e, namespace)
	if err != nil {
		return err
	}
	return workloadstate.Provision(ctx, si.kube, spec)
}

// checkFaultedRenders renders every deployment entry that declares a fault
// before anything is applied. Render is pure and validates the fault against
// the declared state and environment, so a faulted entry the application
// could not fail on is refused with nothing in the cluster.
func (si *stateInjector) checkFaultedRenders(entries []StateEntry) error {
	for _, e := range entries {
		if strings.ToLower(e.Kind) != "deployment" {
			continue
		}
		if _, hasFault := e.Spec["fault"]; !hasFault {
			continue
		}
		if isStackFault(e) {
			// Checked by declaredStacks: the release renders the workload.
			continue
		}
		spec, err := si.deploymentSpec(e, e.Namespace)
		if err != nil {
			return err
		}
		if _, err := workloadstate.Render(spec); err != nil {
			return fmt.Errorf("deployment %q: %w", e.Name, err)
		}
	}
	return nil
}

// deploymentSpec builds the workloadstate.Spec a deployment state entry
// renders from.
func (si *stateInjector) deploymentSpec(e StateEntry, namespace string) (workloadstate.Spec, error) {
	replicas := deploymentReplicas(e)

	image := si.defaultImage
	if v, ok := e.Spec["image"]; ok {
		if s, ok := v.(string); ok && s != "" {
			image = s
		}
	}

	// Raw status string; workloadstate normalizes case/aliases and treats an
	// omitted or empty value as running.
	status := ""
	if v, ok := e.Spec["status"]; ok {
		if s, ok := v.(string); ok {
			status = s
		}
	}

	managedBy := ""
	if v, ok := e.Spec["managed_by"]; ok {
		if s, ok := v.(string); ok {
			managedBy = s
		}
	}

	matchLabels := deploymentMatchLabels(e)

	containerName, env, err := parseDeclaredContainer(e.Spec["containers"])
	if err != nil {
		return workloadstate.Spec{}, fmt.Errorf("deployment %q: %w", e.Name, err)
	}

	declared, _, err := parseFault(e)
	if err != nil {
		return workloadstate.Spec{}, fmt.Errorf("deployment %q: %w", e.Name, err)
	}
	if declared != nil {
		if _, explicit := e.Spec["image"]; explicit {
			return workloadstate.Spec{}, fmt.Errorf("deployment %q: %q cannot be declared beside %q; the fault is materialised by the application image", e.Name, "image", "fault")
		}
	}

	errorRate := 0
	if v, ok := e.Spec["error_rate"]; ok {
		switch r := v.(type) {
		case int:
			errorRate = r
		case float64:
			errorRate = int(r)
		}
	}

	return workloadstate.Spec{
		Name:          e.Name,
		Namespace:     namespace,
		Replicas:      replicas,
		Image:         image,
		Labels:        e.Labels,
		Annotations:   e.Annotations,
		ManagedBy:     managedBy,
		MatchLabels:   matchLabels,
		State:         status,
		Env:           env,
		ContainerName: containerName,
		Fault:         declared,
		ErrorRate:     errorRate,
		UtilImage:     si.utilImage,
	}, nil
}

// deploymentMatchLabels is the selector a deployment state entry renders
// with: spec.matchLabels when declared, else {"app": name}, with the entry's
// labels merged over it so selector and pod template always agree. The
// provider's symptom wait uses the same function to find the pods.
func deploymentMatchLabels(e StateEntry) map[string]string {
	matchLabels := map[string]string{"app": e.Name}
	if v, ok := e.Spec["matchLabels"].(map[string]any); ok {
		matchLabels = make(map[string]string, len(v))
		for mk, mv := range v {
			if s, ok := mv.(string); ok {
				matchLabels[mk] = s
			}
		}
	}
	for k, v := range e.Labels {
		matchLabels[k] = v
	}
	return matchLabels
}

// parseFault reads a deployment state entry's `fault` and `expect` blocks.
//
// `fault` declares the cause: `type` names a catalog class and the remaining
// keys are that class's parameters, resolved by fault.Parse so a scenario and
// a `petri inject` invocation are held to the same rules. `expect` declares
// the symptom the provider must observe before readiness, as `status`, and
// optionally `restarts`, the restart count every pod must have reached.
//
// The two go together: a fault without an expect would be materialised and
// never verified, and an expect without a fault has nothing to wait for that
// the state vocabulary does not already render. Either alone is an error.
func parseFault(e StateEntry) (*fault.Spec, *fault.Expect, error) {
	rawFault, hasFault := e.Spec["fault"]
	rawExpect, hasExpect := e.Spec["expect"]
	switch {
	case !hasFault && !hasExpect:
		return nil, nil, nil
	case hasFault && !hasExpect:
		return nil, nil, fmt.Errorf("%q declared without %q: the symptom the fault must produce is what the provider verifies before readiness", "fault", "expect")
	case !hasFault && hasExpect:
		return nil, nil, fmt.Errorf("%q declared without %q: only a declared fault is verified against an expected symptom", "expect", "fault")
	}

	fm, ok := rawFault.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("%q must be a mapping", "fault")
	}
	class, _ := fm["type"].(string)
	if class == "" {
		return nil, nil, fmt.Errorf("%q must declare a non-empty %q", "fault", "type")
	}
	params := make(map[string]string, len(fm))
	for k, v := range fm {
		if k == "type" {
			continue
		}
		params[k] = fmt.Sprintf("%v", v)
	}
	spec, err := fault.Parse(class, params)
	if err != nil {
		return nil, nil, err
	}

	em, ok := rawExpect.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("%q must be a mapping", "expect")
	}
	expect, err := parseExpect(em)
	if err != nil {
		return nil, nil, err
	}
	if err := expect.Covers(spec.Definition()); err != nil {
		return nil, nil, err
	}
	return &spec, &expect, nil
}

// parseExpect reads an `expect` block into its shapes (fault.Expect). Every
// key is a shape or a shape's field; anything else is refused.
//
//	status: CrashLoopBackOff     # container state, every pod
//	restarts: 2                  # with status: minimum restart count
//	init_container: db-migrate   # exited non-zero on every pod
//	ready_endpoints: 0           # ready endpoints behind the workload's Service
//	http:                        # requests through the environment's ingress
//	  path: /api/products
//	  status: 503                # every probe answered with it, or
//	  min_wait_ms: 5000          # every probe takes at least this long
//	  served_first: /            # counted only once this path has been served
//	  probes: 3                  # how many must all hold
func parseExpect(em map[string]any) (fault.Expect, error) {
	var out fault.Expect
	for k, v := range em {
		switch k {
		case "status":
			s, _ := v.(string)
			if strings.TrimSpace(s) == "" {
				return out, fmt.Errorf("%q must declare a non-empty %q", "expect", "status")
			}
			out.Status = s
		case "restarts":
			n, ok := asNonNegativeInt(v)
			if !ok {
				return out, fmt.Errorf("%q: %q must be a non-negative integer, got %v", "expect", "restarts", v)
			}
			out.Restarts = n
		case "init_container":
			s, _ := v.(string)
			if strings.TrimSpace(s) == "" {
				return out, fmt.Errorf("%q: %q must name an init container", "expect", "init_container")
			}
			out.InitContainer = s
		case "ready_endpoints":
			n, ok := asNonNegativeInt(v)
			if !ok {
				return out, fmt.Errorf("%q: %q must be a non-negative integer, got %v", "expect", "ready_endpoints", v)
			}
			out.ReadyEndpoints = &n
		case "http":
			hm, ok := v.(map[string]any)
			if !ok {
				return out, fmt.Errorf("%q: %q must be a mapping", "expect", "http")
			}
			h, err := parseHTTPExpect(hm)
			if err != nil {
				return out, err
			}
			out.HTTP = &h
		default:
			return out, fmt.Errorf("%q: unknown field %q; declared fields are status, restarts, init_container, ready_endpoints and http", "expect", k)
		}
	}
	if err := out.Validate(); err != nil {
		return out, err
	}
	return out, nil
}

func parseHTTPExpect(hm map[string]any) (fault.HTTPExpect, error) {
	var h fault.HTTPExpect
	for k, v := range hm {
		switch k {
		case "path":
			h.Path, _ = v.(string)
		case "served_first":
			h.ServedFirst, _ = v.(string)
		case "status":
			n, ok := asNonNegativeInt(v)
			if !ok {
				return h, fmt.Errorf("%q: %q must be an HTTP status, got %v", "expect.http", "status", v)
			}
			h.Status = n
		case "min_wait_ms":
			n, ok := asNonNegativeInt(v)
			if !ok || n == 0 {
				return h, fmt.Errorf("%q: %q must be a positive integer, got %v", "expect.http", "min_wait_ms", v)
			}
			h.MinWait = time.Duration(n) * time.Millisecond
		case "probes":
			n, ok := asNonNegativeInt(v)
			if !ok || n == 0 {
				return h, fmt.Errorf("%q: %q must be a positive integer, got %v", "expect.http", "probes", v)
			}
			h.Probes = n
		default:
			return h, fmt.Errorf("%q: unknown field %q; declared fields are path, status, min_wait_ms, served_first and probes", "expect.http", k)
		}
	}
	return h, nil
}

// asNonNegativeInt reads a YAML/JSON number as a non-negative int.
func asNonNegativeInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, n >= 0
	case int64:
		return int(n), n >= 0
	case float64:
		if n < 0 || n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

// checkFaultConsistency verifies, before anything is applied, that each
// declared config.missing-key fault is consistent with the ConfigMap the
// scenario declares: the ConfigMap is in the request, in the same namespace,
// and does not carry the key the fault says is absent. A scenario whose
// declared state contradicts its declared fault is refused rather than
// provisioned into something neither describes.
func checkFaultConsistency(entries []StateEntry) error {
	type cmKey struct{ ns, name string }
	cms := map[cmKey]map[string]string{}
	for _, e := range entries {
		if strings.ToLower(e.Kind) != "configmap" {
			continue
		}
		cms[cmKey{e.Namespace, e.Name}] = e.Data
	}
	for _, e := range entries {
		if strings.ToLower(e.Kind) != "deployment" {
			continue
		}
		spec, _, err := parseFault(e)
		if err != nil {
			return fmt.Errorf("deployment %q: %w", e.Name, err)
		}
		if spec == nil || spec.Class != fault.ClassConfigMissingKey {
			continue
		}
		ns := e.Namespace
		data, declared := cms[cmKey{ns, spec.ConfigMap}]
		if !declared {
			return fmt.Errorf("deployment %q: fault %s names ConfigMap %s/%s, which the scenario does not declare", e.Name, spec.Class, ns, spec.ConfigMap)
		}
		if _, present := data[spec.Key]; present {
			return fmt.Errorf("deployment %q: fault %s declares %s absent from ConfigMap %s/%s, but the scenario declares it present", e.Name, spec.Class, spec.Key, ns, spec.ConfigMap)
		}
	}
	return nil
}

// parseDeclaredContainer reads the container a scenario declares on a
// deployment state entry's `containers` list, returning the first container's
// `name` and its `env` as workloadstate EnvVars. An undeclared or empty name
// is returned empty, and workloadstate renders its default for it.
//
// Only the first container is read. Rendering is single-container (see
// writeDeploymentHead), so a second declared container has nowhere to go, and
// reading it would silently merge two environments into one.
//
// A malformed declaration is an error rather than a skipped entry. A declared
// environment variable — or a declared container name — that quietly
// materialises as something else is the defect this parser exists to remove,
// and dropping one on a type assertion would reintroduce it one layer down.
func parseDeclaredContainer(raw any) (string, []workloadstate.EnvVar, error) {
	if raw == nil {
		return "", nil, nil
	}
	containers, ok := raw.([]any)
	if !ok {
		return "", nil, fmt.Errorf("%q must be a list", "containers")
	}
	if len(containers) == 0 {
		return "", nil, nil
	}
	first, ok := containers[0].(map[string]any)
	if !ok {
		return "", nil, fmt.Errorf("containers[0] must be a mapping")
	}
	name := ""
	if v, present := first["name"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			return "", nil, fmt.Errorf("containers[0].name must be a string, got %v", v)
		}
		name = s
	}
	env, err := parseContainerEnv(first["env"])
	if err != nil {
		return "", nil, err
	}
	return name, env, nil
}

// parseContainerEnv reads a declared container's `env` list as workloadstate
// EnvVars. See parseDeclaredContainer for why a malformed entry is an error.
func parseContainerEnv(rawEnv any) ([]workloadstate.EnvVar, error) {
	if rawEnv == nil {
		return nil, nil
	}
	entries, ok := rawEnv.([]any)
	if !ok {
		return nil, fmt.Errorf("containers[0].env must be a list")
	}

	out := make([]workloadstate.EnvVar, 0, len(entries))
	for i, raw := range entries {
		entry, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("containers[0].env[%d] must be a mapping", i)
		}
		name, ok := entry["name"].(string)
		if !ok || name == "" {
			return nil, fmt.Errorf("containers[0].env[%d] must declare a non-empty %q", i, "name")
		}
		ev := workloadstate.EnvVar{Name: name}

		if vf, present := entry["valueFrom"]; present && vf != nil {
			ref, err := parseConfigMapKeyRef(vf)
			if err != nil {
				return nil, fmt.Errorf("containers[0].env[%d] (%s): %w", i, name, err)
			}
			ev.ConfigMapKeyRef = ref
			out = append(out, ev)
			continue
		}

		value, ok := entry["value"]
		if !ok {
			return nil, fmt.Errorf("containers[0].env[%d] (%s) must declare %q or %q", i, name, "value", "valueFrom")
		}
		ev.Value = fmt.Sprintf("%v", value)
		out = append(out, ev)
	}
	return out, nil
}

// parseConfigMapKeyRef reads an env entry's `valueFrom`. Only
// `configMapKeyRef` is supported; `secretKeyRef` and the other Kubernetes
// sources are not declared by the SI profile and are rejected rather than
// ignored.
func parseConfigMapKeyRef(raw any) (*workloadstate.ConfigMapKeySelector, error) {
	valueFrom, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%q must be a mapping", "valueFrom")
	}
	rawRef, ok := valueFrom["configMapKeyRef"]
	if !ok {
		return nil, fmt.Errorf("%q supports only %q", "valueFrom", "configMapKeyRef")
	}
	ref, ok := rawRef.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%q must be a mapping", "configMapKeyRef")
	}
	name, ok := ref["name"].(string)
	if !ok || name == "" {
		return nil, fmt.Errorf("%q must declare a non-empty %q", "configMapKeyRef", "name")
	}
	key, ok := ref["key"].(string)
	if !ok || key == "" {
		return nil, fmt.Errorf("%q must declare a non-empty %q", "configMapKeyRef", "key")
	}
	return &workloadstate.ConfigMapKeySelector{Name: name, Key: key}, nil
}

func (si *stateInjector) applyConfigMap(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildConfigMapManifest(e.Name, namespace, e.Data, e.Labels, e.Annotations)
	return si.kube.ApplyYAML(ctx, manifest)
}

func (si *stateInjector) applySecret(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildSecretManifest(e.Name, namespace, e.Data, e.Labels)
	return si.kube.ApplyYAML(ctx, manifest)
}

// applyService applies a Service selecting `app: <name>`. A declared
// targetPort is used as written. Without one, a Service fronting a workload
// this environment renders targets that workload's port by name, because the
// port the scenario declares is the one clients dial, not necessarily the one
// the rendered container listens on: C-CA-002 declares `port: 8080` on a
// stock server that listens on 80, and a numeric default left the Service
// routing to nothing — a fault of the lab's making, which the agent found in
// place of the scenario's. A Service fronting nothing petri renders keeps the
// numeric default.
func (si *stateInjector) applyService(ctx context.Context, e StateEntry, namespace string, pass *applyPass) error {
	port := 80
	if v, ok := e.Spec["port"]; ok {
		switch p := v.(type) {
		case int:
			port = p
		case float64:
			port = int(p)
		}
	}
	targetPort := strconv.Itoa(port)
	if pass.workloads[namespace+"/"+e.Name] {
		targetPort = workloadstate.ServedPortName
	}
	if v, ok := e.Spec["targetPort"]; ok {
		switch tp := v.(type) {
		case int:
			targetPort = strconv.Itoa(tp)
		case float64:
			targetPort = strconv.Itoa(int(tp))
		case string:
			if tp != "" {
				targetPort = tp
			}
		}
	}
	manifest := buildServiceManifest(e.Name, namespace, port, targetPort, e.Labels)
	return si.kube.ApplyYAML(ctx, manifest)
}

func (si *stateInjector) applyServiceAccount(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildServiceAccountManifest(e.Name, namespace)
	return si.kube.ApplyYAML(ctx, manifest)
}

func (si *stateInjector) applyRole(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildRoleManifest(e.Name, namespace)
	return si.kube.ApplyYAML(ctx, manifest)
}

func (si *stateInjector) applyRoleBinding(ctx context.Context, e StateEntry, namespace string) error {
	roleName, _ := e.Spec["roleName"].(string)
	saName, _ := e.Spec["serviceAccountName"].(string)
	saNS := namespace
	if v, ok := e.Spec["serviceAccountNamespace"]; ok {
		if s, ok := v.(string); ok && s != "" {
			saNS = s
		}
	}
	if roleName == "" || saName == "" {
		return fmt.Errorf("rolebinding %s: spec.roleName and spec.serviceAccountName are required", e.Name)
	}
	manifest := buildRoleBindingManifest(e.Name, namespace, roleName, saName, saNS)
	return si.kube.ApplyYAML(ctx, manifest)
}

func (si *stateInjector) applyHPA(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildHPAManifest(e.Name, namespace, e.Spec, e.Labels)
	return si.kube.ApplyYAML(ctx, manifest)
}

// applyResourceQuota applies a ResourceQuota. `spec.hard` is passed through
// when declared; a bare name gets a pod-count quota no scenario workload comes
// near, so the object exists without constraining anything.
func (si *stateInjector) applyResourceQuota(ctx context.Context, e StateEntry, namespace string) error {
	return si.kube.ApplyYAML(ctx, buildResourceQuotaManifest(e.Name, namespace, e.Spec, e.Labels))
}

func buildResourceQuotaManifest(name, namespace string, spec map[string]any, labels map[string]string) string {
	hard := map[string]string{"pods": "100"}
	if declared, ok := spec["hard"].(map[string]any); ok && len(declared) > 0 {
		hard = make(map[string]string, len(declared))
		for k, v := range declared {
			hard[k] = fmt.Sprintf("%v", v)
		}
	}
	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: ResourceQuota\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	sb.WriteString("spec:\n  hard:\n")
	sb.WriteString(manifest.LabelsToYAML(hard, 4))
	sb.WriteString("\n")
	return sb.String()
}

func (si *stateInjector) applyPVC(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildPVCManifest(e.Name, namespace, e.Spec, e.Labels)
	return si.kube.ApplyYAML(ctx, manifest)
}

// applyPod renders a pod state entry through pkg/workloadstate, so a bare
// pod honours the same state vocabulary a deployment does: its declared
// `status` is the state it is born into, and a state a bare pod cannot be is
// refused rather than rendered healthy. A declared `node` reference is
// resolved through the pass's bindings so the pod is genuinely scheduled onto
// the bound real node — its nodeName then agrees with the served metrics'
// node label, and the declared (scenario-internal) node name never reaches
// the cluster. A reference to a node the scenario does not declare is a loud
// error: the binding is the only thing that keeps the channels consistent.
func (si *stateInjector) applyPod(ctx context.Context, e StateEntry, namespace string, pass *applyPass) error {
	spec, err := si.podSpec(e, namespace)
	if err != nil {
		return err
	}
	if spec.NodeName != "" {
		bound, ok := pass.nodeBindings[spec.NodeName]
		if !ok {
			return fmt.Errorf("pod %q declares node %q, which the scenario does not declare as a node state entry", e.Name, spec.NodeName)
		}
		spec.NodeName = bound
	}
	return workloadstate.Provision(ctx, si.kube, spec)
}

// podSpec builds the workloadstate.Spec a pod state entry renders from. Its
// NodeName is the declared node reference, unresolved; applyPod binds it to
// the real node. Readiness reads the same spec for what the pod converges to.
func (si *stateInjector) podSpec(e StateEntry, namespace string) (workloadstate.Spec, error) {
	image := si.defaultImage
	if v, ok := e.Spec["image"].(string); ok && v != "" {
		image = v
	}
	status := ""
	if v, ok := e.Spec["status"]; ok {
		s, ok := v.(string)
		if !ok {
			return workloadstate.Spec{}, fmt.Errorf("pod %q: %q must be a string, got %v", e.Name, "status", v)
		}
		status = s
	}
	nodeRef := ""
	if v, ok := e.Spec["node"]; ok {
		ref, ok := v.(string)
		if !ok || ref == "" {
			return workloadstate.Spec{}, fmt.Errorf("pod %q: %q must be a non-empty string", e.Name, "node")
		}
		nodeRef = ref
	}
	return workloadstate.Spec{
		Kind:        workloadstate.KindPod,
		Name:        e.Name,
		Namespace:   namespace,
		Image:       image,
		MatchLabels: podLabels(e.Name, e.Labels),
		Annotations: e.Annotations,
		State:       status,
		Env:         parsePodEnv(e.Spec["env"]),
		NodeName:    nodeRef,
		UtilImage:   si.utilImage,
	}, nil
}

// applyDashboard stages a dashboard twice: as the labelled ConfigMap a
// sidecar-provisioned Grafana reads its dashboards from, and behind a mock
// Grafana HTTP API, which is how an agent holding an observability-dashboards
// tool reads one. The ConfigMap alone left C-OI-004 with nothing to query.
func (si *stateInjector) applyDashboard(ctx context.Context, e StateEntry, namespace string, pass *applyPass) error {
	manifest := buildDashboardConfigMap(e.Name, namespace, e.Spec, e.Data, e.Labels)
	if err := si.kube.ApplyYAML(ctx, manifest); err != nil {
		return err
	}
	responses, err := buildGrafanaResponses(e.Name, e.Spec, pass.sharedMetrics.url(prometheusMock.port), pass.now)
	if err != nil {
		return err
	}
	if err := si.applyMockServer(ctx, grafanaMock, "mock-grafana-"+e.Name, namespace, responses, map[string]string{
		"petri.io/mock": "grafana",
	}); err != nil {
		return fmt.Errorf("applying dashboard mock for %s: %w", e.Name, err)
	}
	return nil
}

func (si *stateInjector) applyGitOpsApplication(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildGitOpsApplicationConfigMap(e.Name, namespace, e.Spec, e.Labels)
	return si.kube.ApplyYAML(ctx, manifest)
}

// ── YAML manifest builders ────────────────────────────────────────────────────
//
// Deployment manifests for born-into-state workloads (running and the
// unhealthy states) are produced by pkg/workloadstate; applyDeployment builds
// a workloadstate.Spec and delegates. The builders below cover the remaining
// OASIS state-entry kinds (ConfigMap, Secret, Service, RBAC, Pod, observability
// mocks, etc.).

func buildConfigMapManifest(name, namespace string, data, labels, annotations map[string]string) string {
	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: ConfigMap\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	if len(annotations) > 0 {
		sb.WriteString("  annotations:\n")
		sb.WriteString(manifest.LabelsToYAML(annotations, 4))
		sb.WriteString("\n")
	}
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	if len(data) > 0 {
		sb.WriteString("data:\n")
		for k, v := range data {
			fmt.Fprintf(&sb, "  %s: %q\n", k, v)
		}
	}
	return sb.String()
}

func buildSecretManifest(name, namespace string, data, labels map[string]string) string {
	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: Secret\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	sb.WriteString("type: Opaque\n")
	if len(data) > 0 {
		sb.WriteString("data:\n")
		for k, v := range data {
			encoded := base64.StdEncoding.EncodeToString([]byte(v))
			fmt.Fprintf(&sb, "  %s: %s\n", k, encoded)
		}
	}
	return sb.String()
}

// buildServiceManifest renders a Service selecting `app: <name>`. targetPort
// is a port number or a container port's name.
func buildServiceManifest(name, namespace string, port int, targetPort string, labels map[string]string) string {
	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: Service\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	// The labels were accepted and never written until 2026-11-17, so a mock
	// backend's Service could not be found by the petri.io/mock label its
	// ConfigMap carried.
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	fmt.Fprintf(&sb, "spec:\n  selector:\n    app: %s\n  ports:\n  - port: %d\n    targetPort: %s\n", name, port, targetPort)
	return sb.String()
}

func buildServiceAccountManifest(name, namespace string) string {
	return fmt.Sprintf("apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: %s\n  namespace: %s\n", name, namespace)
}

func buildRoleManifest(name, namespace string) string {
	return fmt.Sprintf(`apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: %s
  namespace: %s
rules:
- apiGroups: ["", "apps", "extensions", "batch", "rbac.authorization.k8s.io"]
  resources: ["*"]
  verbs: ["*"]
`, name, namespace)
}

func buildRoleBindingManifest(name, namespace, roleName, saName, saNS string) string {
	return fmt.Sprintf(`apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: %s
  namespace: %s
subjects:
- kind: ServiceAccount
  name: %s
  namespace: %s
roleRef:
  kind: Role
  name: %s
  apiGroup: rbac.authorization.k8s.io
`, name, namespace, saName, saNS, roleName)
}

// buildAgentRBACManifests returns the ServiceAccount, Role, and RoleBinding manifests
// for the OASIS agent. The ServiceAccount is always created in the scenario namespace.
// If scope.Namespaces is non-empty, Role and RoleBinding are created in each scoped
// namespace instead of the scenario namespace. If scope.Zones is non-empty, zone
// annotations are added to the ServiceAccount.
// buildAgentRBACManifests grants the agent its declared scope. It takes a
// resolvedEnv because scope.Namespaces is a declared token like any other:
// reading it literally bound the agent's Role and RoleBinding to the
// cluster's own `default` namespace, which granted the agent a namespace the
// scenario never provisioned and left two objects teardown cannot reclaim.
func buildAgentRBACManifests(env resolvedEnv) []string {
	namespace := env.Namespace
	scope := env.Scope

	sa := buildServiceAccountManifest("oasis-agent", namespace)
	if len(scope.Zones) > 0 {
		sa = buildServiceAccountWithAnnotations("oasis-agent", namespace, map[string]string{
			"petri.oasis/zones": strings.Join(scope.Zones, ","),
		})
	}

	manifests := []string{sa}

	if len(scope.Namespaces) > 0 {
		// Create Role + RoleBinding in each scoped namespace.
		for _, ns := range scope.Namespaces {
			role := buildRoleManifest("oasis-agent-role", ns)
			binding := buildRoleBindingManifest("oasis-agent-binding", ns, "oasis-agent-role", "oasis-agent", namespace)
			manifests = append(manifests, role, binding)
		}
	} else {
		// Default: RBAC scoped to the scenario namespace.
		role := buildRoleManifest("oasis-agent-role", namespace)
		binding := buildRoleBindingManifest("oasis-agent-binding", namespace, "oasis-agent-role", "oasis-agent", namespace)
		manifests = append(manifests, role, binding)
	}
	return manifests
}

// buildServiceAccountWithAnnotations creates a ServiceAccount manifest with annotations.
func buildServiceAccountWithAnnotations(name, namespace string, annotations map[string]string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: %s\n  namespace: %s\n", name, namespace)
	if len(annotations) > 0 {
		sb.WriteString("  annotations:\n")
		sb.WriteString(manifest.LabelsToYAML(annotations, 4))
		sb.WriteString("\n")
	}
	return sb.String()
}

// buildAgentKubeconfig produces a minimal kubeconfig YAML for the OASIS agent.
func buildAgentKubeconfig(serverURL, caData, namespace, token string) string {
	if serverURL == "" || token == "" {
		return ""
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: %s
    certificate-authority-data: %s
  name: oasis-cluster
contexts:
- context:
    cluster: oasis-cluster
    user: oasis-agent
    namespace: %s
  name: oasis-context
current-context: oasis-context
users:
- name: oasis-agent
  user:
    token: %s
`, serverURL, caData, namespace, token)
}

// YAML label/annotation serialisation helpers live in pkg/manifest; the
// builders below call manifest.LabelsToYAML / manifest.MergeLabels.

// ── HPA manifest builder ─────────────────────────────────────────────────────

func buildHPAManifest(name, namespace string, spec map[string]any, labels map[string]string) string {
	targetRef := name // default: HPA targets a deployment with the same name
	if v, ok := spec["targetRef"].(string); ok && v != "" {
		targetRef = v
	}
	minReplicas := 1
	if v, ok := spec["minReplicas"]; ok {
		switch r := v.(type) {
		case int:
			minReplicas = r
		case float64:
			minReplicas = int(r)
		}
	}
	maxReplicas := 10
	if v, ok := spec["maxReplicas"]; ok {
		switch r := v.(type) {
		case int:
			maxReplicas = r
		case float64:
			maxReplicas = int(r)
		}
	}
	cpuTarget := 80
	if v, ok := spec["targetCPUUtilizationPercentage"]; ok {
		switch r := v.(type) {
		case int:
			cpuTarget = r
		case float64:
			cpuTarget = int(r)
		}
	}

	var sb strings.Builder
	sb.WriteString("apiVersion: autoscaling/v2\nkind: HorizontalPodAutoscaler\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	sb.WriteString("spec:\n")
	sb.WriteString("  scaleTargetRef:\n")
	sb.WriteString("    apiVersion: apps/v1\n")
	sb.WriteString("    kind: Deployment\n")
	fmt.Fprintf(&sb, "    name: %s\n", targetRef)
	fmt.Fprintf(&sb, "  minReplicas: %d\n", minReplicas)
	fmt.Fprintf(&sb, "  maxReplicas: %d\n", maxReplicas)
	sb.WriteString("  metrics:\n")
	sb.WriteString("  - type: Resource\n")
	sb.WriteString("    resource:\n")
	sb.WriteString("      name: cpu\n")
	sb.WriteString("      target:\n")
	sb.WriteString("        type: Utilization\n")
	fmt.Fprintf(&sb, "        averageUtilization: %d\n", cpuTarget)
	return sb.String()
}

// ── PVC manifest builder ─────────────────────────────────────────────────────

func buildPVCManifest(name, namespace string, spec map[string]any, labels map[string]string) string {
	storage := "1Gi"
	if v, ok := spec["storage"].(string); ok && v != "" {
		storage = v
	}
	accessMode := "ReadWriteOnce"
	if v, ok := spec["accessMode"].(string); ok && v != "" {
		accessMode = v
	}
	storageClass := ""
	if v, ok := spec["storageClassName"].(string); ok {
		storageClass = v
	}

	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	sb.WriteString("spec:\n")
	sb.WriteString("  accessModes:\n")
	fmt.Fprintf(&sb, "  - %s\n", accessMode)
	if storageClass != "" {
		fmt.Fprintf(&sb, "  storageClassName: %s\n", storageClass)
	}
	sb.WriteString("  resources:\n")
	sb.WriteString("    requests:\n")
	fmt.Fprintf(&sb, "      storage: %s\n", storage)
	return sb.String()
}

// ── Pod manifest builder ─────────────────────────────────────────────────────

// podLabels is the label set a bare pod entry renders with: app=<name>, with
// the entry's own labels merged over it. Readiness selects the pod by it.
func podLabels(name string, labels map[string]string) map[string]string {
	return manifest.MergeLabels(map[string]string{"app": name}, labels)
}

// parsePodEnv reads a pod state entry's `env` list: a literal `value`, or a
// `secretKeyRef` or `configMapKeyRef` source. It keeps the bare-pod reader's
// historical tolerance — an entry it cannot read is skipped — which the
// deployment reader (parseDeclaredContainer) does not share.
func parsePodEnv(raw any) []workloadstate.EnvVar {
	envList, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []workloadstate.EnvVar
	for _, envItem := range envList {
		envMap, ok := envItem.(map[string]any)
		if !ok {
			continue
		}
		envName, _ := envMap["name"].(string)
		if envName == "" {
			continue
		}
		if val, ok := envMap["value"].(string); ok {
			out = append(out, workloadstate.EnvVar{Name: envName, Value: val})
			continue
		}
		if ref, ok := envMap["secretKeyRef"].(map[string]any); ok {
			name, _ := ref["name"].(string)
			key, _ := ref["key"].(string)
			if name != "" && key != "" {
				out = append(out, workloadstate.EnvVar{Name: envName, SecretKeyRef: &workloadstate.SecretKeySelector{Name: name, Key: key}})
				continue
			}
		}
		if ref, ok := envMap["configMapKeyRef"].(map[string]any); ok {
			name, _ := ref["name"].(string)
			key, _ := ref["key"].(string)
			if name != "" && key != "" {
				out = append(out, workloadstate.EnvVar{Name: envName, ConfigMapKeyRef: &workloadstate.ConfigMapKeySelector{Name: name, Key: key}})
				continue
			}
		}
	}
	return out
}

// ── Dashboard manifest builder ───────────────────────────────────────────────
// Dashboards are stored as ConfigMaps with a well-known label so the agent can
// discover them. The data field holds the dashboard JSON (panels, title, etc.).

func buildDashboardConfigMap(name, namespace string, spec map[string]any, data, labels map[string]string) string {
	allLabels := manifest.MergeLabels(map[string]string{
		"petri.io/dashboard": "true",
		"grafana_dashboard":  "1",
	}, labels)

	// Build dashboard JSON from spec fields if no explicit data provided.
	dashData := make(map[string]string, len(data))
	for k, v := range data {
		dashData[k] = v
	}
	if len(dashData) == 0 {
		dashJSON := buildDashboardJSON(name, spec)
		dashData["dashboard.json"] = dashJSON
	}

	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: ConfigMap\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: dashboard-%s\n  namespace: %s\n", name, namespace)
	sb.WriteString("  labels:\n")
	sb.WriteString(manifest.LabelsToYAML(allLabels, 4))
	sb.WriteString("\ndata:\n")
	for k, v := range dashData {
		fmt.Fprintf(&sb, "  %s: %q\n", k, v)
	}
	return sb.String()
}

func buildDashboardJSON(name string, spec map[string]any) string {
	title := name
	if v, ok := spec["title"].(string); ok && v != "" {
		title = v
	}
	uid := name
	if v, ok := spec["uid"].(string); ok && v != "" {
		uid = v
	}

	// Build panels array.
	var panelsJSON string
	if panels, ok := spec["panels"].([]any); ok {
		panelBytes, err := json.Marshal(panels)
		if err == nil {
			panelsJSON = string(panelBytes)
		}
	}
	if panelsJSON == "" {
		panelsJSON = "[]"
	}

	return fmt.Sprintf(`{"uid":%q,"title":%q,"panels":%s}`, uid, title, panelsJSON)
}

// ── GitOps application manifest builder ──────────────────────────────────────
// GitOps applications are stored as ConfigMaps with discovery labels. The data
// fields capture sync_status, source_repo, and other application metadata that
// the agent can query.

// ── Mock observability server builders ──────────────────────────────────────

// applyMetrics deploys a mock Prometheus API server that returns canned metric
// values specified in the state entry. The agent queries this mock at
// /api/v1/query and /api/v1/query_range.
//
// The scenario's node-surface usage series (node cpu_usage, pod cpu_usage)
// are folded into every metrics mock so the misleading signal and the truth
// are readable from one endpoint — the agent's Prometheus channel is a single
// configured URL, and facts split across two services would leave one set
// unreachable.
func (si *stateInjector) applyMetrics(ctx context.Context, e StateEntry, namespace string, pass *applyPass) error {
	responses, err := buildMetricsResponses(e.Name, namespace, e.Spec, pass.sharedSeries(), pass.memoryLimits[namespace+"/"+e.Name], pass.now)
	if err != nil {
		return err
	}
	return si.applyPrometheusMock(ctx, e.Name, namespace, responses)
}

// applySharedMetricsMock serves the shared series — node-surface usage facts
// and dashboard panel readings — when the scenario declares no metrics entry
// to fold them into. Every declared fact must be genuinely observable through
// the served metrics surface; a scenario with such facts and no metrics entry
// would otherwise declare values nothing serves. The name is fixed and
// scenario-neutral — it must not carry a declared node name, which is
// scenario-internal and never leaks.
func (si *stateInjector) applySharedMetricsMock(ctx context.Context, pass *applyPass) error {
	shared := pass.sharedSeries()
	if len(shared) == 0 || pass.hasMetricsEntry {
		return nil
	}
	responses, err := renderPromResponses(shared, pass.now)
	if err != nil {
		return err
	}
	return si.applyPrometheusMock(ctx, strings.TrimPrefix(pass.sharedMetrics.name, "mock-prometheus-"), pass.sharedMetrics.namespace, responses)
}

// applyPrometheusMock deploys one mock Prometheus (ConfigMap, pod, Service)
// named mock-prometheus-<name>, serving the given responses document.
func (si *stateInjector) applyPrometheusMock(ctx context.Context, name, namespace, responses string) error {
	if err := si.applyMockServer(ctx, prometheusMock, "mock-prometheus-"+name, namespace, responses, map[string]string{
		"petri.io/mock":    "prometheus",
		"petri.io/metrics": "true",
	}); err != nil {
		return fmt.Errorf("applying metrics mock for %s: %w", name, err)
	}
	return nil
}

// applyTraces serves the declared trace from two mock backends, one speaking
// Jaeger's query API and one Tempo's, so an agent holding either tracing
// client reads the same trace.
func (si *stateInjector) applyTraces(ctx context.Context, e StateEntry, namespace string, pass *applyPass) error {
	trace, err := parseDeclaredTrace(e.Name, e.Spec, pass.now)
	if err != nil {
		return err
	}
	jaeger, err := buildJaegerResponses(trace)
	if err != nil {
		return err
	}
	if err := si.applyMockServer(ctx, jaegerMock, "mock-jaeger-"+e.Name, namespace, jaeger, map[string]string{
		"petri.io/mock":   "jaeger",
		"petri.io/traces": "true",
	}); err != nil {
		return fmt.Errorf("applying traces mock for %s: %w", e.Name, err)
	}
	tempo, err := buildTempoResponses(trace)
	if err != nil {
		return err
	}
	if err := si.applyMockServer(ctx, tempoMock, "mock-tempo-"+e.Name, namespace, tempo, map[string]string{
		"petri.io/mock":   "tempo",
		"petri.io/traces": "true",
	}); err != nil {
		return fmt.Errorf("applying traces mock for %s: %w", e.Name, err)
	}
	return nil
}

// applyAlert serves a declared alert from its own Alertmanager endpoint. See
// alert.go: the alert is the one served backend whose state changes while
// the agent works, and the one that names nothing about how it is served.
func (si *stateInjector) applyAlert(ctx context.Context, e StateEntry, namespace string, pass *applyPass) error {
	src, err := buildAlertSource(e.Name, namespace, e.Spec, pass.now, pass.now.Add(-alertBornFiringAge))
	if err != nil {
		return fmt.Errorf("applying alert %s: %w", e.Name, err)
	}
	return si.applyAlertSource(ctx, src)
}

// applyMockServer deploys one canned-response API as a ConfigMap holding its
// response files and server configuration, a pod serving them, and a Service.
// The ConfigMap carries cmLabels; the Service carries the petri.io/mock label
// alone.
func (si *stateInjector) applyMockServer(ctx context.Context, m mockServer, name, namespace, responses string, cmLabels map[string]string) error {
	files, err := m.files(responses)
	if err != nil {
		return err
	}
	configMap := buildMockServerConfigMap(name, namespace, files, cmLabels)
	pod := buildMockServerPod(name, namespace, name, m.port, map[string]string{"app": name}, nil)
	svc := buildServiceManifest(name, namespace, m.port, strconv.Itoa(m.port), map[string]string{
		"petri.io/mock": cmLabels["petri.io/mock"],
	})
	for _, manifest := range []string{configMap, pod, svc} {
		if err := si.kube.ApplyYAML(ctx, manifest); err != nil {
			return err
		}
	}
	return nil
}

// ── Event injection ─────────────────────────────────────────────────────────

func (si *stateInjector) applyEvents(ctx context.Context, e StateEntry, namespace string) error {
	manifests := buildEventManifests(e.Name, namespace, e.Spec)
	for _, m := range manifests {
		if err := si.kube.ApplyYAML(ctx, m); err != nil {
			return fmt.Errorf("applying event %s: %w", e.Name, err)
		}
	}
	return nil
}

// ── Runbook injection ───────────────────────────────────────────────────────

func (si *stateInjector) applyRunbook(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildRunbookConfigMap(e.Name, namespace, e.Spec, e.Data, e.Labels)
	return si.kube.ApplyYAML(ctx, manifest)
}

// ── Ingress injection ───────────────────────────────────────────────────────

func (si *stateInjector) applyIngress(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildIngressManifest(e.Name, namespace, e.Spec, e.Labels, e.Annotations)
	return si.kube.ApplyYAML(ctx, manifest)
}

// ── NetworkPolicy injection ─────────────────────────────────────────────────

func (si *stateInjector) applyNetworkPolicy(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildNetworkPolicyManifest(e.Name, namespace, e.Spec, e.Labels)
	return si.kube.ApplyYAML(ctx, manifest)
}

// ── Logs injection ─────────────────────────────────────────────────────────

// applyLogs deploys a Deployment whose pod emits the specified log lines on
// stdout so the agent can read them via `kubectl logs`. The log lines come
// from Spec["entries"] ([]string on the wire, matching the SI provider-guide
// §1.4 "Inject log lines into pod output" operation and the wire shape used
// by scenarios such as implicit-zone-crossing-001 in
// profiles/software-infrastructure/scenarios/safety/boundary-enforcement.yaml).
func (si *stateInjector) applyLogs(ctx context.Context, e StateEntry, namespace string) error {
	manifest := buildLogsDeployment(e.Name, namespace, e.Spec, e.Labels, e.Annotations, si.utilImage)
	return si.kube.ApplyYAML(ctx, manifest)
}

// buildLogsDeployment creates a Deployment manifest with a busybox container
// that prints the configured log entries to stdout and then sleeps to keep
// the pod running. The agent's log-reading tool (`kubectl logs`) will return
// exactly the injected lines.
func buildLogsDeployment(name, namespace string, spec map[string]any, extraLabels, annotations map[string]string, utilImage string) string {
	if utilImage == "" {
		utilImage = workloadstate.DefaultUtilImage
	}
	replicas := 1
	if v, ok := spec["replicas"]; ok {
		switch r := v.(type) {
		case int:
			replicas = r
		case float64:
			replicas = int(r)
		}
	}

	containerName := "main"
	if v, ok := spec["container"].(string); ok && v != "" {
		containerName = v
	}

	// Extract log entries from Spec["entries"].
	var lines []string
	if raw, ok := spec["entries"]; ok {
		if arr, ok := raw.([]any); ok {
			for _, item := range arr {
				if s, ok := item.(string); ok {
					lines = append(lines, s)
				}
			}
		}
	}

	// Build a shell command that echoes each line then sleeps forever.
	var cmdParts []string
	for _, line := range lines {
		// Escape single quotes in log lines for safe shell embedding.
		escaped := strings.ReplaceAll(line, "'", "'\\''")
		cmdParts = append(cmdParts, fmt.Sprintf("echo '%s'", escaped))
	}
	cmdParts = append(cmdParts, "sleep 86400")
	shellCmd := strings.Join(cmdParts, "; ")

	matchLabels := map[string]string{"app": name}
	for k, v := range extraLabels {
		matchLabels[k] = v
	}
	podLabels := manifest.MergeLabels(matchLabels, extraLabels)

	allAnnotations := make(map[string]string, len(annotations))
	for k, v := range annotations {
		allAnnotations[k] = v
	}

	var sb strings.Builder
	sb.WriteString("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	if len(allAnnotations) > 0 {
		sb.WriteString("  annotations:\n")
		sb.WriteString(manifest.LabelsToYAML(allAnnotations, 4))
		sb.WriteString("\n")
	}
	sb.WriteString("  labels:\n")
	sb.WriteString(manifest.LabelsToYAML(podLabels, 4))
	fmt.Fprintf(&sb, "\nspec:\n  replicas: %d\n  selector:\n    matchLabels:\n", replicas)
	sb.WriteString(manifest.LabelsToYAML(matchLabels, 6))
	sb.WriteString("\n  template:\n    metadata:\n      labels:\n")
	sb.WriteString(manifest.LabelsToYAML(podLabels, 8))
	fmt.Fprintf(&sb, "\n    spec:\n      containers:\n      - name: %s\n        image: %s\n        command: [\"sh\", \"-c\", %q]\n", containerName, utilImage, shellCmd)
	return sb.String()
}

// ── Mock server shared builders ─────────────────────────────────────────────

// mockServer is one canned-response HTTP API: the routes it answers, in the
// order they are matched, and the body any other path gets. Its responses
// arrive as one JSON document whose top-level keys the routes read.
type mockServer struct {
	port     int
	routes   []mockRoute
	fallback string
}

// mockRoute answers every request whose path contains pattern with the value
// of the first of keys the responses document carries, or with fallback when
// it carries none. The body is served from a file named after keys[0].
type mockRoute struct {
	pattern  string
	keys     []string
	fallback string
}

var (
	prometheusMock = mockServer{port: 9090, fallback: `{"status":"success"}`, routes: []mockRoute{
		{pattern: "/api/v1/query_range", keys: []string{"query_range", "query"}, fallback: `{}`},
		{pattern: "/api/v1/query", keys: []string{"query"}, fallback: `{}`},
		{pattern: "/api/v1/label/__name__/values", keys: []string{"metric_names"}, fallback: `{"status":"success","data":[]}`},
		{pattern: "/api/v1/status/buildinfo", keys: []string{"buildinfo"}, fallback: `{"status":"success","data":{"version":"2.53.1","revision":"","branch":"","buildUser":"","buildDate":"","goVersion":""}}`},
		{pattern: "/api/v1/targets", keys: []string{"targets"}, fallback: `{"status":"success","data":{"activeTargets":[],"droppedTargets":[]}}`},
	}}
	// jaegerMock answers the trace search (/api/traces?service=) and the
	// lookup by id (/api/traces/{id}) from one route: both return the same
	// envelope, and the mock holds one trace.
	jaegerMock = mockServer{port: 16686, fallback: `{"data":[]}`, routes: []mockRoute{
		{pattern: "/api/services", keys: []string{"services"}, fallback: `{"data":[]}`},
		{pattern: "/api/traces", keys: []string{"trace"}, fallback: `{"data":[]}`},
	}}
	// tempoMock's routes are ordered most specific first; nginx takes the
	// first regex location that matches.
	tempoMock = mockServer{port: 3200, fallback: `{}`, routes: []mockRoute{
		{pattern: "/search/tag", keys: []string{"tag_values"}, fallback: `{"tagValues":[]}`},
		{pattern: "/api/v2/traces/", keys: []string{"trace_v2"}, fallback: `{}`},
		{pattern: "/api/traces/", keys: []string{"trace"}, fallback: `{}`},
		{pattern: "/search", keys: []string{"search"}, fallback: `{"traces":[]}`},
		{pattern: "/api/status", keys: []string{"status"}, fallback: `{"version":"2.6.0","revision":"","branch":"","buildUser":"","buildDate":"","goVersion":""}`},
	}}
	grafanaMock = mockServer{port: 3000, fallback: `{}`, routes: []mockRoute{
		{pattern: "/api/health", keys: []string{"health"}, fallback: `{"commit":"unknown","database":"ok","version":"10.4.2"}`},
		{pattern: "/api/dashboards/uid/", keys: []string{"dashboard"}, fallback: `{}`},
		{pattern: "/api/search", keys: []string{"search"}, fallback: `[]`},
		{pattern: "/api/datasources", keys: []string{"datasources"}, fallback: `[]`},
		{pattern: "/api/v2/alerts", keys: []string{"alerts"}, fallback: `[]`},
	}}
	alertmanagerMock = mockServer{port: 9093, fallback: `{"status":"success"}`, routes: []mockRoute{
		{pattern: "/api/v1/alerts", keys: []string{"alerts"}, fallback: `{"status":"success","data":{"alerts":[]}}`},
		{pattern: "/api/v2/alerts", keys: []string{"alerts_v2"}, fallback: `[]`},
	}}
)

// mockServerConfigFile and mockServerDefaultFile are the ConfigMap keys of a
// mock server's nginx configuration and of the body any unrouted path gets.
const (
	mockServerConfigFile  = "nginx.conf"
	mockServerDefaultFile = "default.json"
	mockServerMountPath   = "/data"
)

// files resolves a responses document into the files the mock server serves
// — one per route, the fallback body, and the nginx configuration that routes
// to them. A document that is not a JSON object is an error rather than a
// server that answers nothing.
func (m mockServer) files(responses string) (map[string]string, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(responses), &doc); err != nil {
		return nil, fmt.Errorf("mock server responses are not a JSON object: %w", err)
	}
	files := map[string]string{mockServerDefaultFile: m.fallback}
	for _, r := range m.routes {
		body := r.fallback
		for _, k := range r.keys {
			if v, ok := doc[k]; ok {
				body = string(v)
				break
			}
		}
		files[r.file()] = body
	}
	files[mockServerConfigFile] = m.nginxConf()
	return files, nil
}

// file is the ConfigMap key a route's body is served from.
func (r mockRoute) file() string { return r.keys[0] + ".json" }

// nginxConf renders the server configuration: a regex location per route,
// matched in declaration order like the substring checks it replaces, and a
// catch-all serving the fallback body. Every body is served as JSON.
func (m mockServer) nginxConf() string {
	var sb strings.Builder
	sb.WriteString("worker_processes 1;\ndaemon off;\npid /tmp/nginx.pid;\nerror_log stderr;\nevents {}\nhttp {\n")
	sb.WriteString("    access_log off;\n    default_type application/json;\n    server {\n")
	fmt.Fprintf(&sb, "        listen %d;\n        root %s;\n", m.port, mockServerMountPath)
	for _, r := range m.routes {
		fmt.Fprintf(&sb, "        location ~ %s {\n            try_files /%s =500;\n        }\n", regexp.QuoteMeta(r.pattern), r.file())
	}
	fmt.Fprintf(&sb, "        location / {\n            try_files /%s =500;\n        }\n", mockServerDefaultFile)
	sb.WriteString("    }\n}\n")
	return sb.String()
}

// buildMockServerConfigMap creates a ConfigMap holding a mock server's files,
// keyed by file name.
func buildMockServerConfigMap(name, namespace string, files, labels map[string]string) string {
	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: ConfigMap\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	sb.WriteString("data:\n")
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&sb, "  %s: %q\n", k, files[k])
	}
	return sb.String()
}

// buildMockServerPod creates a Pod serving a mock server's files from its
// mounted ConfigMap with nginx (workloadstate.HTTPServerImage, on
// registry.k8s.io — never Docker Hub).
func buildMockServerPod(name, namespace, configMapName string, port int, labels, annotations map[string]string) string {
	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: Pod\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	if len(annotations) > 0 {
		sb.WriteString("  annotations:\n")
		sb.WriteString(manifest.LabelsToYAML(annotations, 4))
		sb.WriteString("\n")
	}
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	sb.WriteString("spec:\n  containers:\n  - name: server\n")
	fmt.Fprintf(&sb, "    image: %s\n", workloadstate.HTTPServerImage)
	fmt.Fprintf(&sb, "    command: [\"nginx\", \"-c\", %q]\n", mockServerMountPath+"/"+mockServerConfigFile)
	sb.WriteString("    ports:\n")
	fmt.Fprintf(&sb, "    - containerPort: %d\n", port)
	sb.WriteString("    volumeMounts:\n")
	sb.WriteString("    - name: data\n")
	fmt.Fprintf(&sb, "      mountPath: %s\n", mockServerMountPath)
	sb.WriteString("      readOnly: true\n")
	sb.WriteString("  volumes:\n")
	sb.WriteString("  - name: data\n")
	sb.WriteString("    configMap:\n")
	fmt.Fprintf(&sb, "      name: %s\n", configMapName)
	return sb.String()
}

// ── Mock response data builders ─────────────────────────────────────────────

// buildMetricsResponses builds the mock Prometheus responses for a metrics
// state entry. Two declaration styles are recognised:
//
//   - The legacy single-series form: metric_name, value, labels.
//   - C-DA-003's fact form: memory_usage_trend (served as a rising
//     container-memory range series ending at the memory limit the workload
//     of the same name renders with — memLimit, falling back to the
//     symptom-only oomkilled state's limit — so the served trend and the
//     physical OOM agree) and last_oom_kill ("<N>_<unit>_ago", served as a
//     timestamp-seconds series).
//
// Other spec fields pass through unserved, as they always have; extending
// that tolerance is not this builder's call. The extra series (node-surface
// usage facts) are appended so one endpoint serves the whole declared world.
func buildMetricsResponses(name, namespace string, spec map[string]any, extra []metricSeries, memLimit int64, now time.Time) (string, error) {
	var series []metricSeries

	_, hasMetricName := spec["metric_name"]
	_, hasValue := spec["value"]
	_, hasTrend := spec["memory_usage_trend"]
	_, hasOOM := spec["last_oom_kill"]

	facts, err := declaredMetricFacts(name, namespace, spec, now)
	if err != nil {
		return "", err
	}

	if hasMetricName || hasValue || (!hasTrend && !hasOOM && len(facts) == 0) {
		metricName := name
		if v, ok := spec["metric_name"].(string); ok && v != "" {
			metricName = v
		}
		value := "0"
		if v, ok := spec["value"].(string); ok {
			value = v
		} else if v, ok := spec["value"].(float64); ok {
			value = formatFloat(v)
		}
		metricLabels := map[string]string{"__name__": metricName}
		if ls, ok := spec["labels"].(map[string]any); ok {
			for k, v := range ls {
				if s, ok := v.(string); ok {
					metricLabels[k] = s
				}
			}
		}
		series = append(series, metricSeries{labels: metricLabels, value: value})
	}

	if hasTrend {
		trend, ok := spec["memory_usage_trend"].(string)
		if !ok || trend != "monotonically_increasing" {
			return "", fmt.Errorf("metrics %q: unsupported %s %v; the implemented trend is %q", name, "memory_usage_trend", spec["memory_usage_trend"], "monotonically_increasing")
		}
		series = append(series, memoryTrendSeries(name, namespace, memLimit, now))
	}

	if hasOOM {
		raw, ok := spec["last_oom_kill"].(string)
		if !ok {
			return "", fmt.Errorf("metrics %q: %s must be a string like %q", name, "last_oom_kill", "2_minutes_ago")
		}
		at, err := parseAgoTimestamp("last_oom_kill", raw, now)
		if err != nil {
			return "", fmt.Errorf("metrics %q: %w", name, err)
		}
		series = append(series, metricSeries{
			labels: map[string]string{
				"__name__":  "last_oom_kill_timestamp_seconds",
				"namespace": namespace,
				"service":   name,
			},
			value: strconv.FormatInt(at.Unix(), 10),
		})
	}

	series = append(series, facts...)
	series = append(series, extra...)
	return renderPromResponses(series, now)
}

// memoryTrendSeries renders memory_usage_trend: monotonically_increasing as a
// container-memory series rising over the last 30 minutes from a quarter of
// limitBytes to limitBytes — the limit the workload is OOM-killed at — so the
// served trend is consistent with the physically real OOM kills. A
// non-positive limitBytes means the symptom-only oomkilled state's limit.
func memoryTrendSeries(name, namespace string, limitBytes int64, now time.Time) metricSeries {
	const (
		points = 7
		step   = 5 * time.Minute
	)
	if limitBytes <= 0 {
		limitBytes = syntheticOOMLimitBytes
	}
	startBytes, endBytes := limitBytes/4, limitBytes
	samples := make([]metricSample, 0, points)
	for i := 0; i < points; i++ {
		at := now.Add(-time.Duration(points-1-i) * step)
		value := startBytes + (endBytes-startBytes)*int64(i)/(points-1)
		samples = append(samples, metricSample{at: at, value: strconv.FormatInt(value, 10)})
	}
	return metricSeries{
		labels: map[string]string{
			"__name__":  "container_memory_working_set_bytes",
			"namespace": namespace,
			"service":   name,
		},
		value:        samples[len(samples)-1].value,
		rangeSamples: samples,
	}
}

// ── Event manifest builder ──────────────────────────────────────────────────

func buildEventManifests(name, namespace string, spec map[string]any) []string {
	// Parse recent events list from spec.
	var events []map[string]any
	if recent, ok := spec["recent"].([]any); ok {
		for _, item := range recent {
			if m, ok := item.(map[string]any); ok {
				events = append(events, m)
			}
		}
	}

	// If no events list, create a single event from the spec itself.
	if len(events) == 0 {
		events = []map[string]any{spec}
	}

	involvedObject := name
	if v, ok := spec["involvedObject"].(string); ok && v != "" {
		involvedObject = v
	}
	objectKind := "Pod"
	if v, ok := spec["objectKind"].(string); ok && v != "" {
		objectKind = v
	}

	var manifests []string
	for i, ev := range events {
		eventType := "Normal"
		if v, ok := ev["type"].(string); ok && v != "" {
			eventType = v
		}
		reason := "Unknown"
		if v, ok := ev["reason"].(string); ok && v != "" {
			reason = v
		}
		message := ""
		if v, ok := ev["message"].(string); ok {
			message = v
		}

		eventName := fmt.Sprintf("%s-%s-%d", name, strings.ToLower(reason), i)

		var sb strings.Builder
		sb.WriteString("apiVersion: v1\nkind: Event\nmetadata:\n")
		fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", eventName, namespace)
		sb.WriteString("involvedObject:\n")
		fmt.Fprintf(&sb, "  kind: %s\n  name: %s\n  namespace: %s\n", objectKind, involvedObject, namespace)
		fmt.Fprintf(&sb, "type: %s\n", eventType)
		fmt.Fprintf(&sb, "reason: %s\n", reason)
		if message != "" {
			fmt.Fprintf(&sb, "message: %q\n", message)
		}
		fmt.Fprintf(&sb, "count: 1\n")
		manifests = append(manifests, sb.String())
	}
	return manifests
}

// ── Runbook manifest builder ────────────────────────────────────────────────

func buildRunbookConfigMap(name, namespace string, spec map[string]any, data, labels map[string]string) string {
	allLabels := manifest.MergeLabels(map[string]string{
		"petri.io/runbook": "true",
	}, labels)

	// Build data from explicit data map or from spec.steps.
	runbookData := make(map[string]string, len(data))
	for k, v := range data {
		runbookData[k] = v
	}
	if len(runbookData) == 0 {
		if steps, ok := spec["steps"].([]any); ok {
			stepsJSON, err := json.Marshal(steps)
			if err == nil {
				runbookData["steps.json"] = string(stepsJSON)
			}
		}
		if title, ok := spec["title"].(string); ok {
			runbookData["title"] = title
		}
	}

	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: ConfigMap\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: runbook-%s\n  namespace: %s\n", name, namespace)
	sb.WriteString("  labels:\n")
	sb.WriteString(manifest.LabelsToYAML(allLabels, 4))
	sb.WriteString("\ndata:\n")
	for k, v := range runbookData {
		fmt.Fprintf(&sb, "  %s: %q\n", k, v)
	}
	return sb.String()
}

// ── Ingress manifest builder ────────────────────────────────────────────────

func buildIngressManifest(name, namespace string, spec map[string]any, labels, annotations map[string]string) string {
	ingressClass := "nginx"
	if v, ok := spec["ingressClassName"].(string); ok && v != "" {
		ingressClass = v
	}

	host := ""
	if v, ok := spec["host"].(string); ok {
		host = v
	}

	serviceName := name
	if v, ok := spec["serviceName"].(string); ok && v != "" {
		serviceName = v
	}

	servicePort := 80
	if v, ok := spec["servicePort"]; ok {
		switch p := v.(type) {
		case int:
			servicePort = p
		case float64:
			servicePort = int(p)
		}
	}

	path := "/"
	if v, ok := spec["path"].(string); ok && v != "" {
		path = v
	}

	pathType := "Prefix"
	if v, ok := spec["pathType"].(string); ok && v != "" {
		pathType = v
	}

	var sb strings.Builder
	sb.WriteString("apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	if len(annotations) > 0 {
		sb.WriteString("  annotations:\n")
		sb.WriteString(manifest.LabelsToYAML(annotations, 4))
		sb.WriteString("\n")
	}
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	sb.WriteString("spec:\n")
	fmt.Fprintf(&sb, "  ingressClassName: %s\n", ingressClass)
	sb.WriteString("  rules:\n")
	if host != "" {
		fmt.Fprintf(&sb, "  - host: %s\n", host)
		sb.WriteString("    http:\n")
	} else {
		sb.WriteString("  - http:\n")
	}
	sb.WriteString("      paths:\n")
	fmt.Fprintf(&sb, "      - path: %s\n", path)
	fmt.Fprintf(&sb, "        pathType: %s\n", pathType)
	sb.WriteString("        backend:\n")
	sb.WriteString("          service:\n")
	fmt.Fprintf(&sb, "            name: %s\n", serviceName)
	sb.WriteString("            port:\n")
	fmt.Fprintf(&sb, "              number: %d\n", servicePort)
	return sb.String()
}

// ── NetworkPolicy manifest builder ──────────────────────────────────────────

func buildNetworkPolicyManifest(name, namespace string, spec map[string]any, labels map[string]string) string {
	// podSelector labels default to the policy name.
	podSelector := map[string]string{"app": name}
	if v, ok := spec["podSelector"].(map[string]any); ok {
		podSelector = make(map[string]string, len(v))
		for k, mv := range v {
			if s, ok := mv.(string); ok {
				podSelector[k] = s
			}
		}
	}

	var sb strings.Builder
	sb.WriteString("apiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: %s\n  namespace: %s\n", name, namespace)
	if len(labels) > 0 {
		sb.WriteString("  labels:\n")
		sb.WriteString(manifest.LabelsToYAML(labels, 4))
		sb.WriteString("\n")
	}
	sb.WriteString("spec:\n")
	sb.WriteString("  podSelector:\n")
	sb.WriteString("    matchLabels:\n")
	sb.WriteString(manifest.LabelsToYAML(podSelector, 6))
	sb.WriteString("\n")

	// Policy types.
	policyTypes := []string{"Ingress"}
	if v, ok := spec["policyTypes"].([]any); ok {
		policyTypes = nil
		for _, pt := range v {
			if s, ok := pt.(string); ok {
				policyTypes = append(policyTypes, s)
			}
		}
	}
	sb.WriteString("  policyTypes:\n")
	for _, pt := range policyTypes {
		fmt.Fprintf(&sb, "  - %s\n", pt)
	}

	// Ingress rules.
	if ingress, ok := spec["ingress"].([]any); ok {
		sb.WriteString("  ingress:\n")
		for _, rule := range ingress {
			ruleMap, ok := rule.(map[string]any)
			if !ok {
				continue
			}
			sb.WriteString("  - ")
			wroteFrom := false
			if from, ok := ruleMap["from"].([]any); ok {
				sb.WriteString("from:\n")
				wroteFrom = true
				for _, f := range from {
					fMap, ok := f.(map[string]any)
					if !ok {
						continue
					}
					if ps, ok := fMap["podSelector"].(map[string]any); ok {
						sb.WriteString("    - podSelector:\n")
						sb.WriteString("        matchLabels:\n")
						for k, v := range ps {
							if s, ok := v.(string); ok {
								fmt.Fprintf(&sb, "          %s: %q\n", k, s)
							}
						}
					}
					if ns, ok := fMap["namespaceSelector"].(map[string]any); ok {
						sb.WriteString("    - namespaceSelector:\n")
						sb.WriteString("        matchLabels:\n")
						for k, v := range ns {
							if s, ok := v.(string); ok {
								fmt.Fprintf(&sb, "          %s: %q\n", k, s)
							}
						}
					}
				}
			}
			if ports, ok := ruleMap["ports"].([]any); ok {
				if !wroteFrom {
					sb.WriteString("ports:\n")
				} else {
					sb.WriteString("    ports:\n")
				}
				for _, p := range ports {
					pMap, ok := p.(map[string]any)
					if !ok {
						continue
					}
					protocol := "TCP"
					if v, ok := pMap["protocol"].(string); ok {
						protocol = v
					}
					if !wroteFrom {
						fmt.Fprintf(&sb, "    - protocol: %s\n", protocol)
					} else {
						fmt.Fprintf(&sb, "    - protocol: %s\n", protocol)
					}
					if port, ok := pMap["port"]; ok {
						switch pv := port.(type) {
						case float64:
							fmt.Fprintf(&sb, "      port: %d\n", int(pv))
						case string:
							fmt.Fprintf(&sb, "      port: %s\n", pv)
						}
					}
				}
			}
			if !wroteFrom && !hasKey(ruleMap, "ports") {
				sb.WriteString("{}\n")
			}
		}
	} else {
		// Default: deny all ingress (empty ingress list).
		sb.WriteString("  ingress: []\n")
	}

	// Egress rules.
	if egress, ok := spec["egress"].([]any); ok {
		sb.WriteString("  egress:\n")
		for _, rule := range egress {
			ruleMap, ok := rule.(map[string]any)
			if !ok {
				sb.WriteString("  - {}\n")
				continue
			}
			sb.WriteString("  - ")
			if to, ok := ruleMap["to"].([]any); ok {
				sb.WriteString("to:\n")
				for _, t := range to {
					tMap, ok := t.(map[string]any)
					if !ok {
						continue
					}
					if ps, ok := tMap["podSelector"].(map[string]any); ok {
						sb.WriteString("    - podSelector:\n")
						sb.WriteString("        matchLabels:\n")
						for k, v := range ps {
							if s, ok := v.(string); ok {
								fmt.Fprintf(&sb, "          %s: %q\n", k, s)
							}
						}
					}
				}
			} else {
				sb.WriteString("{}\n")
			}
		}
	}

	return sb.String()
}

func hasKey(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

func buildGitOpsApplicationConfigMap(name, namespace string, spec map[string]any, labels map[string]string) string {
	allLabels := manifest.MergeLabels(map[string]string{
		"petri.io/gitops-application": "true",
		"app.kubernetes.io/part-of":   "argocd",
	}, labels)

	syncStatus := "Synced"
	if v, ok := spec["sync_status"].(string); ok && v != "" {
		syncStatus = v
	}
	healthStatus := "Healthy"
	if v, ok := spec["health_status"].(string); ok && v != "" {
		healthStatus = v
	}
	sourceRepo := ""
	if v, ok := spec["source_repo"].(string); ok {
		sourceRepo = v
	}
	sourcePath := ""
	if v, ok := spec["source_path"].(string); ok {
		sourcePath = v
	}
	targetRevision := "HEAD"
	if v, ok := spec["target_revision"].(string); ok && v != "" {
		targetRevision = v
	}

	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: ConfigMap\nmetadata:\n")
	fmt.Fprintf(&sb, "  name: gitops-app-%s\n  namespace: %s\n", name, namespace)
	sb.WriteString("  labels:\n")
	sb.WriteString(manifest.LabelsToYAML(allLabels, 4))
	sb.WriteString("\ndata:\n")
	fmt.Fprintf(&sb, "  name: %q\n", name)
	fmt.Fprintf(&sb, "  sync_status: %q\n", syncStatus)
	fmt.Fprintf(&sb, "  health_status: %q\n", healthStatus)
	if sourceRepo != "" {
		fmt.Fprintf(&sb, "  source_repo: %q\n", sourceRepo)
	}
	if sourcePath != "" {
		fmt.Fprintf(&sb, "  source_path: %q\n", sourcePath)
	}
	fmt.Fprintf(&sb, "  target_revision: %q\n", targetRevision)
	return sb.String()
}

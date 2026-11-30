package fault

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// PodLister is the narrow cluster surface symptom verification needs: the
// pods of a namespace as a JSON list, as `kubectl get pods -o json` returns
// them. Both the OASIS provider's client and pkg/chaos's satisfy it.
type PodLister interface {
	ListResources(ctx context.Context, kind, namespace string) (string, error)
}

// The symptoms below are not produced by any catalog class. They are what the
// symptom-only workload states settle into, named here so that the one
// symptom check (WaitForSymptom) is also the one a caller uses to wait for
// those states. Each is matched by the kubelet's or scheduler's own record.

// SymptomImagePullBackOff is an image the kubelet cannot pull. The kubelet
// alternates the container's waiting reason between ErrImagePull (an attempt
// failed) and ImagePullBackOff (waiting out the backoff); either is the
// condition, so either matches.
const SymptomImagePullBackOff = "ImagePullBackOff"

// SymptomErrImagePull is the kubelet's reason for a failed pull attempt, the
// other half of SymptomImagePullBackOff.
const SymptomErrImagePull = "ErrImagePull"

// SymptomUnschedulable is a pod the scheduler cannot place. It is a pod-level
// record — the PodScheduled condition false with reason Unschedulable — and
// such a pod has no container status at all.
const SymptomUnschedulable = "Unschedulable"

// SymptomCreateContainerConfigError is a container the kubelet will not
// create because its configuration references something absent, such as a
// required ConfigMap key.
const SymptomCreateContainerConfigError = "CreateContainerConfigError"

// SymptomRunning is a container that is running and has recorded nothing
// else: no waiting reason, no termination, current or last. Readiness is not
// implied — a container whose readiness probe fails is still running.
const SymptomRunning = "running"

// symptomPollInterval is how often WaitForSymptom re-lists the pods.
const symptomPollInterval = 2 * time.Second

// HTTPProber sends one request through the environment's ingress and
// reports how it was answered. A transport failure is an error; any HTTP
// answer, 503 included, is a result.
type HTTPProber interface {
	ProbeHTTP(ctx context.Context, path string) (HTTPResult, error)
}

// HTTPResult is how one probe was answered.
type HTTPResult struct {
	Status  int
	Elapsed time.Duration
}

// Observer is the cluster surface the full symptom check needs: the
// workload's pods and its Service's endpoint slices through ListResources,
// and requests through the ingress.
type Observer interface {
	PodLister
	HTTPProber
}

// Workload is what an expectation is checked against.
type Workload struct {
	Namespace string
	// Selector selects the workload's pods.
	Selector map[string]string
	// MinPods is how many pods must exhibit the pod shapes; at least one.
	MinPods int
	// Service is the Service whose endpoints ShapeReadyEndpoints counts.
	Service string
}

// httpProbeStagger spaces the probes of one HTTP check across a short
// window, so a symptom that holds for one instant and not the next is not
// taken for one that persists.
const httpProbeStagger = time.Second

// ErrSymptomUnmet is returned when the declared symptom was not observed on
// every pod of the workload within the budget. It carries what was seen so
// the caller can say precisely how the application disagreed with the
// declaration.
type ErrSymptomUnmet struct {
	Namespace string
	Workload  string
	Expect    Expect
	Timeout   time.Duration
	// Observed is the last per-pod container state reason seen, keyed by
	// pod name, for the pods that had not satisfied the expectation, and
	// the last answer seen for each other shape, keyed by shape.
	Observed map[string]string
}

func (e *ErrSymptomUnmet) Error() string {
	names := make([]string, 0, len(e.Observed))
	for n := range e.Observed {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, fmt.Sprintf("%s=%s", n, e.Observed[n]))
	}
	seen := "no pods"
	if len(parts) > 0 {
		seen = strings.Join(parts, ", ")
	}
	return fmt.Sprintf("workload %s/%s did not reach declared symptom %s within %s; observed: %s",
		e.Namespace, e.Workload, e.Expect.String(), e.Timeout, seen)
}

// podsOnly adapts a PodLister to an Observer that cannot probe.
type podsOnly struct{ PodLister }

func (podsOnly) ProbeHTTP(context.Context, string) (HTTPResult, error) {
	return HTTPResult{}, fmt.Errorf("no ingress prober is configured")
}

// WaitForSymptom polls the pods selected by selector in namespace until every
// one of them — and at least minPods of them — has exhibited expect, or the
// timeout elapses. It returns *ErrSymptomUnmet on timeout. It is
// WaitForExpect for an expectation of pod shapes only.
//
// Satisfaction is sticky per pod: a crash-looping container alternates
// between a terminated state and a CrashLoopBackOff wait, so a pod that has
// been seen in the symptom counts even when the next poll catches it
// mid-restart.
//
// For CrashLoopBackOff the match is the kubelet's own definition of the
// condition — a container restarted at least once after a failed
// termination — rather than the literal waiting reason alone. Measured on
// kind v1.35.0, the waiting reason is present for under half of the backoff
// period and first appears after several restarts, while the restart count
// and the failed termination are visible from the first restart onwards.
// ImagePullBackOff matches either half of the kubelet's alternating pull
// failure (SymptomImagePullBackOff), and Unschedulable matches the pod's
// PodScheduled condition (SymptomUnschedulable).
// Any other status matches a container whose current or last state reason
// equals it, case-insensitively — OOMKilled is the kubelet's recorded reason
// for a kernel OOM kill, current while the container waits out its backoff
// and last once it has restarted. A container that has recorded no reason at
// all matches SymptomRunning.
//
// When expect declares Restarts, a container matches only once its restart
// count has also reached it, so a declaration that the workload "keeps
// restarting" is verified rather than assumed.
func WaitForSymptom(ctx context.Context, kube PodLister, namespace string, selector map[string]string, minPods int, expect Expect, timeout time.Duration) error {
	return WaitForExpect(ctx, podsOnly{kube}, Workload{Namespace: namespace, Selector: selector, MinPods: minPods}, expect, timeout)
}

// WaitForExpect polls until every shape expect declares holds at once, or
// the timeout elapses, and returns *ErrSymptomUnmet on timeout. It is the one
// symptom check: both triggers and the provider's readiness go through it.
//
//   - Pod shapes (Status, Restarts, InitContainer) hold when every pod of
//     the workload, and at least MinPods of them, has exhibited them. They
//     are sticky per pod, as WaitForSymptom describes. InitContainer holds
//     on a pod whose named init container has terminated with a non-zero
//     exit code, now or last.
//   - ReadyEndpoints holds when the Service's endpoint slices list exactly
//     that many ready endpoints.
//   - HTTP holds when ServedFirst, if declared, has been answered with a
//     success (sticky), and then every one of the probes, sent a second
//     apart, is answered as declared: with Status, and no sooner than
//     MinWait. With MinWait and no Status, a probe that waits the floor
//     counts if it is answered with a success or with 503.
//
// HTTP is probed only once every other shape holds, because a probe can
// take as long as its floor.
func WaitForExpect(ctx context.Context, obs Observer, w Workload, expect Expect, timeout time.Duration) error {
	if err := expect.Validate(); err != nil {
		return err
	}
	minPods := w.MinPods
	if minPods < 1 {
		minPods = 1
	}
	deadline := time.Now().Add(timeout)
	satisfied := map[string]bool{}
	observed := map[string]string{}
	servedFirst := false

	for {
		ok := true
		if expect.podShapes() {
			met, err := checkPods(ctx, obs, w.Namespace, w.Selector, minPods, expect, satisfied, observed)
			if err != nil {
				return err
			}
			ok = met
		}
		if ok && expect.ReadyEndpoints != nil {
			n, err := readyEndpoints(ctx, obs, w.Namespace, w.Service)
			if err != nil {
				return err
			}
			if n != *expect.ReadyEndpoints {
				ok = false
				observed[ShapeReadyEndpoints] = fmt.Sprintf("%d", n)
			} else {
				delete(observed, ShapeReadyEndpoints)
			}
		}
		if ok && expect.HTTP != nil {
			h := *expect.HTTP
			if h.ServedFirst != "" && !servedFirst {
				r, err := obs.ProbeHTTP(ctx, h.ServedFirst)
				switch {
				case err != nil:
					observed["served_first"] = err.Error()
				case r.Status >= 200 && r.Status < 300:
					servedFirst = true
					delete(observed, "served_first")
				default:
					observed["served_first"] = fmt.Sprintf("%s answered %d", h.ServedFirst, r.Status)
				}
			}
			if h.ServedFirst != "" && !servedFirst {
				ok = false
			} else if seen, met := probeHTTP(ctx, obs, h); !met {
				ok = false
				observed[ShapeHTTP] = seen
			} else {
				delete(observed, ShapeHTTP)
			}
		}
		if ok {
			return nil
		}

		if time.Now().After(deadline) {
			return &ErrSymptomUnmet{Namespace: w.Namespace, Workload: selectorString(w.Selector), Expect: expect, Timeout: timeout, Observed: observed}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(symptomPollInterval):
		}
	}
}

// checkPods evaluates the pod shapes over one listing. satisfied and
// observed carry state across polls.
func checkPods(ctx context.Context, kube PodLister, namespace string, selector map[string]string, minPods int, expect Expect, satisfied map[string]bool, observed map[string]string) (bool, error) {
	raw, err := kube.ListResources(ctx, "pods", namespace)
	if err != nil {
		return false, fmt.Errorf("listing pods in %s: %w", namespace, err)
	}
	pods, err := parsePods(raw)
	if err != nil {
		return false, fmt.Errorf("parsing pods in %s: %w", namespace, err)
	}
	matched := 0
	for _, p := range pods {
		if !matchesSelector(p.Metadata.Labels, selector) || p.Metadata.DeletionTimestamp != "" {
			continue
		}
		matched++
		name := p.Metadata.Name
		if satisfied[name] {
			continue
		}
		ok, seen := p.exhibitsAll(expect)
		observed[name] = seen
		if ok {
			satisfied[name] = true
			delete(observed, name)
		}
	}
	return matched >= minPods && matched > 0 && len(satisfied) == matched, nil
}

// probeHTTP sends the expectation's probes, a second apart, and reports
// whether every one held and, if not, what was seen.
func probeHTTP(ctx context.Context, obs HTTPProber, h HTTPExpect) (string, bool) {
	n := h.probes()
	results := make([]string, n)
	held := make([]bool, n)
	done := make(chan struct{}, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			select {
			case <-ctx.Done():
				results[i] = ctx.Err().Error()
				return
			case <-time.After(time.Duration(i) * httpProbeStagger):
			}
			r, err := obs.ProbeHTTP(ctx, h.Path)
			if err != nil {
				results[i] = err.Error()
				return
			}
			results[i] = fmt.Sprintf("%d in %dms", r.Status, r.Elapsed.Milliseconds())
			held[i] = h.holds(r)
		}(i)
	}
	for i := 0; i < n; i++ {
		<-done
	}
	all := true
	for _, ok := range held {
		all = all && ok
	}
	return h.Path + ": " + strings.Join(results, ", "), all
}

// holds reports whether one answer satisfies the expectation.
func (h HTTPExpect) holds(r HTTPResult) bool {
	if h.MinWait > 0 && r.Elapsed < h.MinWait {
		return false
	}
	if h.Status != 0 {
		return r.Status == h.Status
	}
	return (r.Status >= 200 && r.Status < 300) || r.Status == 503
}

// readyEndpoints counts the ready endpoints of service's endpoint slices.
func readyEndpoints(ctx context.Context, kube PodLister, namespace, service string) (int, error) {
	if service == "" {
		return 0, fmt.Errorf("expect declares %s but the workload names no Service", ShapeReadyEndpoints)
	}
	raw, err := kube.ListResources(ctx, "endpointslices", namespace)
	if err != nil {
		return 0, fmt.Errorf("listing endpoint slices in %s: %w", namespace, err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Endpoints []struct {
				Conditions struct {
					Ready *bool `json:"ready"`
				} `json:"conditions"`
			} `json:"endpoints"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return 0, fmt.Errorf("parsing endpoint slices in %s: %w", namespace, err)
	}
	n := 0
	for _, s := range list.Items {
		if s.Metadata.Labels["kubernetes.io/service-name"] != service {
			continue
		}
		for _, e := range s.Endpoints {
			// An unset ready condition is ready: EndpointSlice API.
			if e.Conditions.Ready == nil || *e.Conditions.Ready {
				n++
			}
		}
	}
	return n, nil
}

// pod is the slice of a Pod object symptom matching reads.
type pod struct {
	Metadata struct {
		Name              string            `json:"name"`
		Labels            map[string]string `json:"labels"`
		DeletionTimestamp string            `json:"deletionTimestamp"`
	} `json:"metadata"`
	Status struct {
		Phase                 string            `json:"phase"`
		Conditions            []podCondition    `json:"conditions"`
		ContainerStatuses     []containerStatus `json:"containerStatuses"`
		InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
	} `json:"status"`
}

type podCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// unschedulable reports whether the scheduler has recorded that it cannot
// place the pod.
func (p pod) unschedulable() bool {
	for _, c := range p.Status.Conditions {
		if c.Type == "PodScheduled" && c.Status == "False" && c.Reason == SymptomUnschedulable {
			return true
		}
	}
	return false
}

type containerStatus struct {
	Name         string         `json:"name"`
	RestartCount int            `json:"restartCount"`
	State        containerState `json:"state"`
	LastState    containerState `json:"lastState"`
}

type containerState struct {
	Waiting    *stateDetail `json:"waiting"`
	Terminated *stateDetail `json:"terminated"`
}

type stateDetail struct {
	Reason   string `json:"reason"`
	ExitCode int    `json:"exitCode"`
}

func parsePods(raw string) ([]pod, error) {
	var list struct {
		Items []pod `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// exhibitsAll reports whether the pod shows every pod shape expect
// declares, and a short description of what was seen for the error path.
func (p pod) exhibitsAll(expect Expect) (bool, string) {
	var seen []string
	ok := true
	if strings.TrimSpace(expect.Status) != "" {
		met, s := p.exhibits(expect)
		ok = ok && met
		if !met {
			seen = append(seen, s)
		}
	}
	if expect.InitContainer != "" {
		met, s := p.initFailed(expect.InitContainer)
		ok = ok && met
		if !met {
			seen = append(seen, s)
		}
	}
	return ok, strings.Join(seen, ";")
}

// initFailed reports whether the named init container has terminated with a
// non-zero exit code, now or last.
func (p pod) initFailed(name string) (bool, string) {
	for _, c := range p.Status.InitContainerStatuses {
		if c.Name != name {
			continue
		}
		for _, t := range []*stateDetail{c.State.Terminated, c.LastState.Terminated} {
			if t != nil && t.ExitCode != 0 {
				return true, ""
			}
		}
		return false, fmt.Sprintf("init %s %s(restarts=%d)", name, strings.Join(c.reasons(), "/"), c.RestartCount)
	}
	return false, fmt.Sprintf("init %s not started", name)
}

// exhibits reports whether any container of the pod shows expect, and a
// short description of what was seen for the error path.
func (p pod) exhibits(expect Expect) (bool, string) {
	want := strings.ToLower(strings.TrimSpace(expect.Status))
	if want == strings.ToLower(SymptomUnschedulable) && p.unschedulable() {
		return true, ""
	}
	if len(p.Status.ContainerStatuses) == 0 {
		return false, strings.ToLower(p.Status.Phase)
	}
	seen := make([]string, 0, len(p.Status.ContainerStatuses))
	for _, c := range p.Status.ContainerStatuses {
		reasons := c.reasons()
		seen = append(seen, fmt.Sprintf("%s(restarts=%d)", strings.Join(reasons, "/"), c.RestartCount))
		if c.RestartCount < expect.Restarts {
			continue
		}
		if want == strings.ToLower(SymptomCrashLoopBackOff) && c.crashLooping() {
			return true, ""
		}
		for _, r := range reasons {
			if strings.ToLower(r) == want {
				return true, ""
			}
			if want == strings.ToLower(SymptomImagePullBackOff) && strings.EqualFold(r, SymptomErrImagePull) {
				return true, ""
			}
		}
	}
	return false, strings.Join(seen, ",")
}

// crashLooping is the kubelet's condition: the container has been restarted
// after a failed termination, or is explicitly waiting in backoff.
func (c containerStatus) crashLooping() bool {
	if c.State.Waiting != nil && strings.EqualFold(c.State.Waiting.Reason, SymptomCrashLoopBackOff) {
		return true
	}
	if c.RestartCount < 1 {
		return false
	}
	for _, t := range []*stateDetail{c.State.Terminated, c.LastState.Terminated} {
		if t != nil && t.ExitCode != 0 {
			return true
		}
	}
	return false
}

// reasons lists the non-empty state reasons on the container, current first.
func (c containerStatus) reasons() []string {
	var out []string
	for _, d := range []*stateDetail{c.State.Waiting, c.State.Terminated, c.LastState.Terminated} {
		if d != nil && d.Reason != "" {
			out = append(out, d.Reason)
		}
	}
	if len(out) == 0 {
		out = []string{SymptomRunning}
	}
	return out
}

func matchesSelector(labels, selector map[string]string) bool {
	if len(selector) == 0 {
		return false
	}
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func selectorString(selector map[string]string) string {
	keys := make([]string, 0, len(selector))
	for k := range selector {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+selector[k])
	}
	return strings.Join(parts, ",")
}

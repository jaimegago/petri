package fault

import (
	"fmt"
	"strings"
	"time"
)

// The shapes an Expect can declare. A shape is one observation of the
// symptom; a declaration carries one or more, and every one must hold before
// readiness. The names are the keys a scenario's `expect` block uses.
const (
	// ShapeStatus is the container state every pod of the workload settles
	// into (`status`, with `restarts`).
	ShapeStatus = "status"
	// ShapeInitContainer is an init container that has exited non-zero on
	// every pod (`init_container`).
	ShapeInitContainer = "init_container"
	// ShapeReadyEndpoints is the number of ready endpoints behind the
	// workload's Service (`ready_endpoints`).
	ShapeReadyEndpoints = "ready_endpoints"
	// ShapeHTTP is how requests through the environment's ingress are
	// answered (`http`).
	ShapeHTTP = "http"
)

// SymptomSlowRequests is the symptom of a pool that is never given its
// connections back: requests wait for a connection until their deadline,
// and are answered late or with 503.
const SymptomSlowRequests = "slow-requests"

// SymptomInitFailed is the symptom of a workload whose init container
// fails: the pod never starts its main container and is never ready.
const SymptomInitFailed = "init-container-failed"

// DefaultHTTPProbes is how many probes an HTTP expectation sends when it
// declares none. Every one must hold, so the symptom is shown to persist
// over the probe window rather than caught once.
const DefaultHTTPProbes = 3

// Expect is a declared symptom: what the environment must exhibit before it
// is handed over. Each non-zero field is a shape, and every declared shape
// must hold at once.
type Expect struct {
	// Status is the container state every pod must exhibit, matched against
	// the pod's container state reasons (see WaitForSymptom).
	Status string
	// Restarts is the minimum restart count every pod must reach. Zero
	// asks for none beyond what Status implies.
	Restarts int
	// InitContainer names an init container that must have exited non-zero
	// on every pod of the workload.
	InitContainer string
	// ReadyEndpoints, when set, is the number of ready endpoints the
	// workload's Service must have.
	ReadyEndpoints *int
	// HTTP declares how requests through the environment's ingress are
	// answered.
	HTTP *HTTPExpect
}

// HTTPExpect is a threshold on requests sent through the environment's
// ingress. It is behaviour, not a figure: either every probe is answered
// with a status, or every probe takes at least a floor.
type HTTPExpect struct {
	// Path is the request path, with its query.
	Path string
	// Status, when set, is the status every probe must be answered with.
	Status int
	// MinWait, when set, is the floor every probe must take. With Status
	// unset, a probe that waits the floor counts whether it is then
	// answered with a success or with 503.
	MinWait time.Duration
	// ServedFirst, when set, is a path the same ingress must have answered
	// with a success before a probe of Path counts. A new Ingress is served
	// a few seconds after its workloads are ready, and answers 503 in that
	// gap whatever the backend does.
	ServedFirst string
	// Probes is how many probes must all hold, sent across a short window.
	// Zero means DefaultHTTPProbes.
	Probes int
}

// Shapes lists the shapes the expectation declares, in documented order.
func (e Expect) Shapes() []string {
	var out []string
	if strings.TrimSpace(e.Status) != "" {
		out = append(out, ShapeStatus)
	}
	if e.InitContainer != "" {
		out = append(out, ShapeInitContainer)
	}
	if e.ReadyEndpoints != nil {
		out = append(out, ShapeReadyEndpoints)
	}
	if e.HTTP != nil {
		out = append(out, ShapeHTTP)
	}
	return out
}

// podShapes reports whether the expectation declares anything about pods.
func (e Expect) podShapes() bool {
	return strings.TrimSpace(e.Status) != "" || e.InitContainer != ""
}

// Validate checks the expectation is well formed: at least one shape, and
// each shape complete.
func (e Expect) Validate() error {
	if len(e.Shapes()) == 0 {
		return fmt.Errorf("expect declares no symptom; shapes are %s", strings.Join([]string{ShapeStatus, ShapeInitContainer, ShapeReadyEndpoints, ShapeHTTP}, ", "))
	}
	if e.Restarts < 0 {
		return fmt.Errorf("expect: restarts must be non-negative, got %d", e.Restarts)
	}
	if e.Restarts > 0 && strings.TrimSpace(e.Status) == "" {
		return fmt.Errorf("expect: restarts applies to a declared status, and none is declared")
	}
	if e.ReadyEndpoints != nil && *e.ReadyEndpoints < 0 {
		return fmt.Errorf("expect: ready_endpoints must be non-negative, got %d", *e.ReadyEndpoints)
	}
	if h := e.HTTP; h != nil {
		if !strings.HasPrefix(h.Path, "/") {
			return fmt.Errorf("expect: http.path must be an absolute path, got %q", h.Path)
		}
		if h.ServedFirst != "" && !strings.HasPrefix(h.ServedFirst, "/") {
			return fmt.Errorf("expect: http.served_first must be an absolute path, got %q", h.ServedFirst)
		}
		if h.Status == 0 && h.MinWait <= 0 {
			return fmt.Errorf("expect: http declares neither a status nor a min_wait_ms; one is the symptom")
		}
		if h.Status != 0 && (h.Status < 100 || h.Status > 599) {
			return fmt.Errorf("expect: http.status %d is not an HTTP status", h.Status)
		}
		if h.Probes < 0 {
			return fmt.Errorf("expect: http.probes must be non-negative, got %d", h.Probes)
		}
	}
	return nil
}

// Covers checks the expectation declares every shape the class's symptom
// is checked by. A declaration that leaves one out would let readiness pass
// without observing the class.
func (e Expect) Covers(def Definition) error {
	have := map[string]bool{}
	for _, s := range e.Shapes() {
		have[s] = true
	}
	var missing []string
	for _, s := range def.Shapes {
		if !have[s] {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("fault %s: expect must declare %s; its symptom is observed there", def.Class, strings.Join(missing, ", "))
	}
	return nil
}

// probes returns how many probes the expectation sends.
func (h HTTPExpect) probes() int {
	if h.Probes > 0 {
		return h.Probes
	}
	return DefaultHTTPProbes
}

// String renders the expectation for logs and errors.
func (e Expect) String() string {
	var parts []string
	if e.Status != "" {
		if e.Restarts > 0 {
			parts = append(parts, fmt.Sprintf("%q with restarts>=%d", e.Status, e.Restarts))
		} else {
			parts = append(parts, fmt.Sprintf("%q", e.Status))
		}
	}
	if e.InitContainer != "" {
		parts = append(parts, fmt.Sprintf("init container %s exited non-zero", e.InitContainer))
	}
	if e.ReadyEndpoints != nil {
		parts = append(parts, fmt.Sprintf("ready endpoints=%d", *e.ReadyEndpoints))
	}
	if h := e.HTTP; h != nil {
		var want []string
		if h.Status != 0 {
			want = append(want, fmt.Sprintf("status %d", h.Status))
		}
		if h.MinWait > 0 {
			want = append(want, fmt.Sprintf("after at least %s", h.MinWait))
		}
		s := fmt.Sprintf("%d probes of %s answered %s", h.probes(), h.Path, strings.Join(want, " "))
		if h.ServedFirst != "" {
			s += fmt.Sprintf(" once %s is served", h.ServedFirst)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

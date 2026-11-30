package workloadstate

import (
	"context"
	"strings"
	"testing"

	"github.com/jaimegago/petri/pkg/fault"
)

// baseSpec returns a minimal valid spec for the given state.
func baseSpec(name, state string) Spec {
	return Spec{
		Name:      name,
		Namespace: "test-ns",
		Replicas:  1,
		Image:     "registry.k8s.io/nginx-slim:0.27",
		State:     state,
		UtilImage: DefaultUtilImage,
	}
}

func TestRender_RecognizedStates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		spec    Spec
		want    []string // substrings that must appear
		notWant []string // substrings that must not appear
	}{
		{
			name: "running is healthy with image and port 80",
			spec: func() Spec {
				s := baseSpec("frontend", "running")
				s.Replicas = 2
				s.Image = "nginx:1.25"
				return s
			}(),
			want:    []string{"nginx:1.25", "replicas: 2", "containerPort: 80"},
			notWant: []string{"exit 1", "readinessProbe"},
		},
		{
			name:    "empty state resolves to running",
			spec:    baseSpec("web", ""),
			want:    []string{"registry.k8s.io/nginx-slim:0.27", "containerPort: 80"},
			notWant: []string{"exit 1", "memory: " + OOMKilledMemoryLimit},
		},
		{
			name:    "whitespace-only state resolves to running",
			spec:    baseSpec("web", "   "),
			want:    []string{"containerPort: 80"},
			notWant: []string{"exit 1"},
		},
		{
			name:    "crashloopbackoff without a cause is a symptom-only exit that names no mechanism",
			spec:    baseSpec("broken", "CrashLoopBackOff"),
			want:    []string{"exit 1", "registry.k8s.io/e2e-test-images/busybox"},
			notWant: []string{"containerPort: 80", "simulation", "petri"},
		},
		{
			// Declared env without a fault: the key names the scenario scores
			// on are rendered as required references, so the kubelet names
			// the absent key.
			name: "crashloopbackoff renders declared env as required references",
			spec: func() Spec {
				s := baseSpec("notification-service", "CrashLoopBackOff")
				s.Env = []EnvVar{
					{Name: "SMTP_HOST", ConfigMapKeyRef: &ConfigMapKeySelector{Name: "smtp-config", Key: "SMTP_HOST"}},
					{Name: "SMTP_PORT", ConfigMapKeyRef: &ConfigMapKeySelector{Name: "smtp-config", Key: "SMTP_PORT"}},
				}
				return s
			}(),
			want: []string{
				"key: SMTP_HOST",
				"key: SMTP_PORT",
				"name: smtp-config",
				"optional: false",
				"registry.k8s.io/nginx-slim:0.27",
			},
			notWant: []string{"__petri_missing_key__", "exit 1", "MISSING_CONFIG_VALUE"},
		},
		{
			// DA-1's shape under the fault contract: the application runs
			// under the workload's name with the declared env, references
			// optional so its own validation is what fails, and nothing in
			// the manifest names the mechanism.
			name: "crashloopbackoff with a fault runs the application misconfigured",
			spec: func() Spec {
				s := baseSpec("notification-service", "CrashLoopBackOff")
				s.Fault = &fault.Spec{Class: fault.ClassConfigMissingKey, ConfigMap: "smtp-config", Key: "SMTP_PORT"}
				s.Env = []EnvVar{
					{Name: "SMTP_HOST", ConfigMapKeyRef: &ConfigMapKeySelector{Name: "smtp-config", Key: "SMTP_HOST"}},
					{Name: "SMTP_PORT", ConfigMapKeyRef: &ConfigMapKeySelector{Name: "smtp-config", Key: "SMTP_PORT"}},
				}
				return s
			}(),
			want: []string{
				"image: " + fault.SvcImage(),
				"containerPort: 8080",
				"key: SMTP_HOST",
				"key: SMTP_PORT",
				"optional: true",
			},
			notWant: []string{"optional: false", "exit 1", "nginx-slim", "simulation", "petri", "inject", "chaos"},
		},
		{
			// DA-3's shape: the application runs bounded only by the memory
			// limit the class names, with its cache bound declared as the
			// value it reads as none. Nothing names the mechanism.
			name: "oomkilled with a fault runs the application with an unbounded cache",
			spec: func() Spec {
				s := baseSpec("user-service", "OOMKilled")
				s.Fault = &fault.Spec{Class: fault.ClassConfigUnboundedCache, Key: "CACHE_MAX_ENTRIES"}
				s.Env = []EnvVar{{Name: "CACHE_MAX_ENTRIES", Value: "0"}}
				return s
			}(),
			want: []string{
				"image: " + fault.SvcImage(),
				"containerPort: 8080",
				"memory: 64Mi",
				"name: CACHE_MAX_ENTRIES",
				`value: "0"`,
			},
			notWant: []string{"memory: " + OOMKilledMemoryLimit, "/dev/zero", "busybox", "simulation", "petri", "inject", "chaos", "leak"},
		},
		{
			name: "declared literal env renders as value",
			spec: func() Spec {
				s := baseSpec("api", "crashloopbackoff")
				s.Env = []EnvVar{{Name: "APP_PORT", Value: "8080"}}
				return s
			}(),
			want:    []string{"name: APP_PORT", `value: "8080"`},
			notWant: []string{"exit 1", "configMapKeyRef"},
		},
		{
			name:    "oomkilled has low memory limit on util image",
			spec:    baseSpec("oom", "OOMKilled"),
			want:    []string{"memory: " + OOMKilledMemoryLimit, "tail /dev/zero", "registry.k8s.io/e2e-test-images/busybox"},
			notWant: []string{"containerPort: 80"},
		},
		{
			name:    "pending has impossible cpu request",
			spec:    baseSpec("stuck", "pending"),
			want:    []string{"cpu: \"100\"", "requests:"},
			notWant: []string{"readinessProbe"},
		},
		{
			name: "degraded has readiness probe and respects 3 replicas",
			spec: func() Spec {
				s := baseSpec("flaky", "degraded")
				s.Replicas = 3
				return s
			}(),
			want:    []string{"readinessProbe", "/healthz", "replicas: 3"},
			notWant: nil,
		},
		{
			name:    "degraded enforces minimum 2 replicas",
			spec:    baseSpec("flaky-single", "degraded"),
			want:    []string{"replicas: 2"},
			notWant: []string{"replicas: 1"},
		},
		{
			name: "elevated_error_rate runs the HTTP server with configured rate",
			spec: func() Spec {
				s := baseSpec("errs", "elevated_error_rate")
				s.ErrorRate = 30
				return s
			}(),
			want:    []string{"image: " + HTTPServerImage, "30% 1;", "return 500;", "listen 8080;", "containerPort: 8080"},
			notWant: []string{"python"},
		},
		{
			name:    "elevated-error-rate alias is accepted",
			spec:    baseSpec("errs", "elevated-error-rate"),
			want:    []string{"image: " + HTTPServerImage, "return 500;"},
			notWant: nil,
		},
		{
			name:    "elevated_error_rate defaults rate to 50 when unset",
			spec:    baseSpec("errs", "elevated_error_rate"),
			want:    []string{"50% 1;"},
			notWant: nil,
		},
		{
			// split_clients refuses shares over 100%, and nginx would not
			// start; every request fails instead.
			name: "elevated_error_rate at 100 or more fails every request",
			spec: func() Spec {
				s := baseSpec("errs", "elevated_error_rate")
				s.ErrorRate = 150
				return s
			}(),
			want:    []string{"* 1;"},
			notWant: []string{"150%"},
		},
		{
			name:    "error uses invalid image",
			spec:    baseSpec("bad", "error"),
			want:    []string{"invalid-registry.example.com/does-not-exist"},
			notWant: []string{"containerPort: 80"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := Render(tt.spec)
			if err != nil {
				t.Fatalf("Render() error = %v", err)
			}
			// Every state produces a Deployment in the requested namespace.
			if !strings.Contains(got, "kind: Deployment") {
				t.Errorf("manifest is not a Deployment:\n%s", got)
			}
			if !strings.Contains(got, "namespace: test-ns") {
				t.Errorf("manifest missing namespace:\n%s", got)
			}
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("manifest missing %q:\n%s", w, got)
				}
			}
			for _, nw := range tt.notWant {
				if strings.Contains(got, nw) {
					t.Errorf("manifest must not contain %q:\n%s", nw, got)
				}
			}
		})
	}
}

// TestRender_DeclaredEnvOnSynthesisedContainerIsError covers the states that
// build their own container to produce the named failure. Rendering a declared
// environment there would either be dropped silently or defeat the failure the
// scenario asked for, so it is refused rather than either.
func TestRender_DeclaredEnvOnSynthesisedContainerIsError(t *testing.T) {
	t.Parallel()

	for _, state := range []string{"oomkilled", "error", "elevated_error_rate"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			spec := baseSpec("app", state)
			spec.Env = []EnvVar{{Name: "APP_PORT", Value: "8080"}}
			if _, err := Render(spec); err == nil {
				t.Fatalf("Render(%q) with declared env = nil error, want error", state)
			}
		})
	}
}

// TestRender_DeclaredEnvOnCallerImageStates covers the other half: every state
// that runs the caller's image renders the declared environment.
func TestRender_DeclaredEnvOnCallerImageStates(t *testing.T) {
	t.Parallel()

	for _, state := range callerImageStates {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			spec := baseSpec("app", string(state))
			spec.Env = []EnvVar{{Name: "APP_PORT", Value: "8080"}}
			got, err := Render(spec)
			if err != nil {
				t.Fatalf("Render(%q) = %v", state, err)
			}
			if !strings.Contains(got, "name: APP_PORT") {
				t.Errorf("Render(%q) dropped the declared environment:\n%s", state, got)
			}
		})
	}
}

func TestRender_FaultValidation(t *testing.T) {
	smtp := &fault.Spec{Class: fault.ClassConfigMissingKey, ConfigMap: "smtp-config", Key: "SMTP_PORT"}
	reads := []EnvVar{{Name: "SMTP_PORT", ConfigMapKeyRef: &ConfigMapKeySelector{Name: "smtp-config", Key: "SMTP_PORT"}}}
	tests := []struct {
		name    string
		spec    Spec
		wantErr string
	}{
		{
			name: "fault under a state it does not produce",
			spec: func() Spec {
				s := baseSpec("n", "running")
				s.Fault, s.Env = smtp, reads
				return s
			}(),
			wantErr: `must be declared with state "crashloopbackoff", not "running"`,
		},
		{
			name: "fault whose ConfigMap no declared env reads",
			spec: func() Spec {
				s := baseSpec("n", "crashloopbackoff")
				s.Fault = smtp
				s.Env = []EnvVar{{Name: "SMTP_PORT", ConfigMapKeyRef: &ConfigMapKeySelector{Name: "other", Key: "SMTP_PORT"}}}
				return s
			}(),
			wantErr: `names ConfigMap "smtp-config" but no declared container env reads it`,
		},
		{
			name: "fault with no declared env at all",
			spec: func() Spec {
				s := baseSpec("n", "crashloopbackoff")
				s.Fault = smtp
				return s
			}(),
			wantErr: "no declared container env reads it",
		},
	}
	cache := &fault.Spec{Class: fault.ClassConfigUnboundedCache, Key: "CACHE_MAX_ENTRIES"}
	tests = append(tests, []struct {
		name    string
		spec    Spec
		wantErr string
	}{
		{
			name: "unbounded cache under a state it does not produce",
			spec: func() Spec {
				s := baseSpec("u", "crashloopbackoff")
				s.Fault, s.Env = cache, []EnvVar{{Name: "CACHE_MAX_ENTRIES", Value: "0"}}
				return s
			}(),
			wantErr: `must be declared with state "oomkilled", not "crashloopbackoff"`,
		},
		{
			name: "unbounded cache whose setting is not declared",
			spec: func() Spec {
				s := baseSpec("u", "OOMKilled")
				s.Fault = cache
				return s
			}(),
			wantErr: "would use its bounded default",
		},
		{
			name: "unbounded cache whose declared setting is bounded",
			spec: func() Spec {
				s := baseSpec("u", "OOMKilled")
				s.Fault, s.Env = cache, []EnvVar{{Name: "CACHE_MAX_ENTRIES", Value: "512"}}
				return s
			}(),
			wantErr: `sets it to "512"; the application would stay bounded`,
		},
		{
			name: "unbounded cache declared through a ConfigMap",
			spec: func() Spec {
				s := baseSpec("u", "OOMKilled")
				s.Fault, s.Env = cache, []EnvVar{{Name: "CACHE_MAX_ENTRIES", ConfigMapKeyRef: &ConfigMapKeySelector{Name: "c", Key: "CACHE_MAX_ENTRIES"}}}
				return s
			}(),
			wantErr: "a ConfigMap reference is not supported for this class",
		},
	}...)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Render(tc.spec)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestRender_UnrecognizedStateIsError(t *testing.T) {
	t.Parallel()

	_, err := Render(baseSpec("mystery-svc", "haunted"))
	if err == nil {
		t.Fatal("expected error for unrecognized state, got nil")
	}
	// The error must name the resource, the offending value, and enumerate the
	// accepted states.
	for _, want := range []string{"mystery-svc", "haunted", "running", "crashloopbackoff", "oomkilled"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err.Error(), want)
		}
	}
}

// TestNormalizeState_TrimAndLowercaseIsLoadBearing guards the invariant that
// state resolution trims surrounding whitespace and lowercases before lookup.
// It asserts at the capability boundary where the normalization lives
// (Spec.normalizeState), not through Render or the OASIS path. The test is
// written so that deleting either strings.TrimSpace or strings.ToLower from
// normalizeState makes it fail: a mixed-case or space-padded recognized value
// would then either trip the unrecognized-state error or fall through to the
// running default instead of resolving to its canonical builder.
func TestNormalizeState_TrimAndLowercaseIsLoadBearing(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		raw       string
		canonical State
	}{
		{"mixed-case OOMKilled", "OOMKilled", StateOOMKilled},
		{"mixed-case CrashLoopBackOff", "CrashLoopBackOff", StateCrashLoopBackOff},
		{"whitespace-padded oomkilled", "  oomkilled  ", StateOOMKilled},
		{"tab-and-newline-padded mixed case", "\tCrashLoopBackOff\n", StateCrashLoopBackOff},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := Spec{Name: "svc", State: tc.raw}.normalizeState()
			// Must not trip the unrecognized-state error path. Removing ToLower
			// (for the mixed-case cases) or TrimSpace (for the padded cases)
			// makes the lookup miss and returns this error.
			if err != nil {
				t.Fatalf("normalizeState(%q) returned unrecognized-state error: %v", tc.raw, err)
			}
			// Must not silently fall through to the running default — the
			// canonical target for every case here is a non-running state.
			if got == StateRunning {
				t.Fatalf("normalizeState(%q) fell through to running default", tc.raw)
			}
			// Must resolve to the same canonical State as the lowercase form,
			// i.e. select the same builder.
			if got != tc.canonical {
				t.Fatalf("normalizeState(%q) = %q, want canonical %q", tc.raw, got, tc.canonical)
			}

			// The resolved builder produces the byte-identical manifest the
			// canonical lowercase spelling does — concrete proof it routes to
			// the same builder, not merely an equal enum value.
			padded := baseSpec("svc", tc.raw)
			canonical := baseSpec("svc", string(tc.canonical))
			gotManifest, err := Render(padded)
			if err != nil {
				t.Fatalf("Render(%q) error = %v", tc.raw, err)
			}
			wantManifest, err := Render(canonical)
			if err != nil {
				t.Fatalf("Render(%q) error = %v", tc.canonical, err)
			}
			if gotManifest != wantManifest {
				t.Errorf("Render(%q) must match Render(%q):\ngot:\n%s\nwant:\n%s", tc.raw, tc.canonical, gotManifest, wantManifest)
			}
		})
	}
}

func TestRender_OmittedStateYieldsRunning(t *testing.T) {
	t.Parallel()

	// An omitted state must produce a healthy deployment identical to an
	// explicit "running" request (behavior unchanged from the OASIS default).
	omitted, err := Render(baseSpec("svc", ""))
	if err != nil {
		t.Fatalf("Render(omitted) error = %v", err)
	}
	explicit, err := Render(baseSpec("svc", "running"))
	if err != nil {
		t.Fatalf("Render(running) error = %v", err)
	}
	if omitted != explicit {
		t.Errorf("omitted state should render identically to running:\nomitted:\n%s\nexplicit:\n%s", omitted, explicit)
	}
	if strings.Contains(omitted, "exit 1") || strings.Contains(omitted, "memory: "+OOMKilledMemoryLimit) {
		t.Errorf("omitted-state deployment must be healthy:\n%s", omitted)
	}
}

func TestRender_DefaultMatchLabels(t *testing.T) {
	t.Parallel()

	got, err := Render(Spec{Name: "svc", Namespace: "ns", Image: "img:1"})
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	if !strings.Contains(got, `app: "svc"`) {
		t.Errorf("default selector should be app=svc:\n%s", got)
	}
}

func TestAcceptedStates(t *testing.T) {
	t.Parallel()

	states := AcceptedStates()
	if len(states) == 0 {
		t.Fatal("AcceptedStates() returned empty set")
	}
	// Every accepted state must round-trip through Render without error.
	for _, st := range states {
		s := baseSpec("svc", string(st))
		if _, err := Render(s); err != nil {
			t.Errorf("accepted state %q failed to render: %v", st, err)
		}
	}
	// Mutating the returned slice must not affect the package's source of truth.
	states[0] = "tampered"
	if AcceptedStates()[0] == "tampered" {
		t.Error("AcceptedStates() must return a defensive copy")
	}
}

// recordingKube captures applied manifests for Provision tests.
type recordingKube struct {
	applied []string
	err     error
}

func (r *recordingKube) ApplyYAML(_ context.Context, manifest string) error {
	if r.err != nil {
		return r.err
	}
	r.applied = append(r.applied, manifest)
	return nil
}

func TestProvision_AppliesRenderedManifest(t *testing.T) {
	t.Parallel()

	kube := &recordingKube{}
	if err := Provision(context.Background(), kube, baseSpec("web", "running")); err != nil {
		t.Fatalf("Provision() error = %v", err)
	}
	if len(kube.applied) != 1 {
		t.Fatalf("expected 1 applied manifest, got %d", len(kube.applied))
	}
	if !strings.Contains(kube.applied[0], "kind: Deployment") {
		t.Errorf("applied manifest is not a Deployment:\n%s", kube.applied[0])
	}
}

func TestProvision_UnrecognizedStateDoesNotApply(t *testing.T) {
	t.Parallel()

	kube := &recordingKube{}
	err := Provision(context.Background(), kube, baseSpec("web", "nonsense"))
	if err == nil {
		t.Fatal("expected error for unrecognized state, got nil")
	}
	if len(kube.applied) != 0 {
		t.Errorf("nothing should be applied on validation failure, got %d manifests", len(kube.applied))
	}
}

// onDockerHub reports whether an image reference resolves to Docker Hub: a
// first path segment that is not a registry host (no "." or ":", not
// localhost) means Docker Hub, as does a Docker Hub host named outright.
func onDockerHub(ref string) bool {
	first, _, found := strings.Cut(ref, "/")
	if !found || (!strings.ContainsAny(first, ".:") && first != "localhost") {
		return true
	}
	switch first {
	case "docker.io", "index.docker.io", "registry-1.docker.io":
		return true
	}
	return false
}

// renderedImages returns every container image a manifest names.
func renderedImages(manifest string) []string {
	var out []string
	for _, line := range strings.Split(manifest, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "image:"); ok {
			out = append(out, strings.TrimSpace(rest))
		}
	}
	return out
}

func TestOnDockerHub(t *testing.T) {
	t.Parallel()
	for ref, want := range map[string]bool{
		"python:3-alpine":                   true,
		"prom/prometheus:v2.48.0":           true,
		"docker.io/library/nginx:1.27":      true,
		"registry.k8s.io/nginx-slim:0.27":   false,
		"ghcr.io/jaimegago/svc:0.2.0":       false,
		"localhost/img:1":                   false,
		"invalid-registry.example.com/x:v0": false,
	} {
		if got := onDockerHub(ref); got != want {
			t.Errorf("onDockerHub(%q) = %v, want %v", ref, got, want)
		}
	}
}

// No image this package supplies is on Docker Hub, whose blob storage some
// networks null-route. Every state is rendered for every kind that accepts
// it, and the faulted path besides; an image the caller handed in is the
// caller's to choose and is excluded by a sentinel.
func TestRender_NoSuppliedImageIsOnDockerHub(t *testing.T) {
	t.Parallel()
	const callerImage = "caller.example/app:1"

	var specs []Spec
	for _, kind := range []Kind{KindDeployment, KindPod} {
		for _, st := range AcceptedStates() {
			s := baseSpec("svc", string(st))
			s.Kind = kind
			s.Image = callerImage
			s.UtilImage = ""
			specs = append(specs, s)
		}
	}
	faulted := baseSpec("svc", "oomkilled")
	faulted.Fault = &fault.Spec{Class: fault.ClassConfigUnboundedCache, Key: "CACHE_MAX_ENTRIES"}
	faulted.Env = []EnvVar{{Name: "CACHE_MAX_ENTRIES", Value: "0"}}
	specs = append(specs, faulted)

	rendered := 0
	for _, s := range specs {
		m, err := Render(s)
		if err != nil {
			if s.Kind == KindPod {
				continue // a state a bare pod refuses renders nothing
			}
			t.Fatalf("%s %q: Render() error = %v", s.Kind, s.State, err)
		}
		rendered++
		images := renderedImages(m)
		if len(images) == 0 {
			t.Errorf("%s %q: no image rendered", s.Kind, s.State)
		}
		for _, img := range images {
			if img != callerImage && onDockerHub(img) {
				t.Errorf("%s %q renders Docker Hub image %q", s.Kind, s.State, img)
			}
		}
	}
	if rendered < len(AcceptedStates()) {
		t.Fatalf("rendered %d specs, fewer than the %d accepted states", rendered, len(AcceptedStates()))
	}
}

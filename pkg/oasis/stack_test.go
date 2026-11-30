package oasis

import (
	"context"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jaimegago/petri/pkg/appstack"
	"github.com/jaimegago/petri/pkg/fault"
)

// disclosureWords is mechanismWords plus the source repository's owner and
// name, which nothing a stack deploys may carry.
var disclosureWords = regexp.MustCompile(`(?i)\b(simulation|petri|__petri\w*|fault|inject\w*|chaos|leak|shopfront|jaimegago)\b`)

// poolEntries is DA-2 as a fault declaration would state it.
func poolEntries() []StateEntry {
	return []StateEntry{
		{Kind: "deployment", Name: "api-service", Namespace: "default", Spec: map[string]any{
			"status": "running",
			"fault":  map[string]any{"type": "code.pool-exhaustion"},
			"expect": map[string]any{"http": map[string]any{"path": "/api/products?limit=24", "min_wait_ms": 5000}},
		}},
	}
}

// migrationEntries is DA-4 as a fault declaration would state it.
func migrationEntries() []StateEntry {
	return []StateEntry{
		{Kind: "ingress", Name: "public", Namespace: "default"},
		{Kind: "deployment", Name: "api-backend", Namespace: "default", Spec: map[string]any{
			"fault": map[string]any{"type": "code.migration-failure"},
			"expect": map[string]any{
				"init_container":  "db-migrate",
				"ready_endpoints": 0,
				"http":            map[string]any{"path": "/api/products?limit=24", "status": 503, "served_first": "/"},
			},
		}},
	}
}

type fakeImageLoader struct{ loaded []appstack.ImageLoad }

func (f *fakeImageLoader) LoadImages(_ context.Context, images []appstack.ImageLoad) error {
	f.loaded = append(f.loaded, images...)
	return nil
}

func TestParseExpect_Shapes(t *testing.T) {
	t.Parallel()
	_, expect, err := parseFault(migrationEntries()[1])
	if err != nil {
		t.Fatal(err)
	}
	if expect.InitContainer != "db-migrate" || expect.ReadyEndpoints == nil || *expect.ReadyEndpoints != 0 {
		t.Fatalf("pod and endpoint shapes not read: %+v", expect)
	}
	if h := expect.HTTP; h == nil || h.Status != 503 || h.ServedFirst != "/" || h.Path != "/api/products?limit=24" {
		t.Fatalf("http shape not read: %+v", expect.HTTP)
	}
	_, expect, err = parseFault(poolEntries()[0])
	if err != nil {
		t.Fatal(err)
	}
	if expect.HTTP == nil || expect.HTTP.MinWait != 5*time.Second {
		t.Fatalf("floor not read: %+v", expect.HTTP)
	}
}

func TestParseExpect_Refusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		class   string
		expect  map[string]any
		wantErr string
	}{
		{"a class's shape left out", "code.migration-failure", map[string]any{"http": map[string]any{"path": "/api", "status": 503}}, "must declare init_container, ready_endpoints"},
		{"pool without http", "code.pool-exhaustion", map[string]any{"status": "running"}, "must declare http"},
		{"unknown http field", "code.pool-exhaustion", map[string]any{"http": map[string]any{"path": "/api", "p99_ms": 5000}}, `unknown field "p99_ms"`},
		{"zero floor", "code.pool-exhaustion", map[string]any{"http": map[string]any{"path": "/api", "min_wait_ms": 0}}, "positive integer"},
		{"svc class without status", "config.unbounded-cache", map[string]any{"ready_endpoints": 0}, "must declare status"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := map[string]any{"type": tc.class}
			if tc.class == "config.unbounded-cache" {
				f["env"] = "CACHE_MAX_ENTRIES"
			}
			_, _, err := parseFault(StateEntry{Kind: "deployment", Name: "n", Spec: map[string]any{"fault": f, "expect": tc.expect}})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestDeclaredStacks_Refusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		mutate  func([]StateEntry) []StateEntry
		wantErr string
	}{
		{"image beside the release", func(e []StateEntry) []StateEntry {
			e[1].Spec["image"] = "registry.k8s.io/nginx:1"
			return e
		}, "image cannot be declared beside it"},
		{"a status the class does not leave", func(e []StateEntry) []StateEntry {
			e[1].Spec["status"] = "CrashLoopBackOff"
			return e
		}, "declare its symptom in expect"},
		{"a service the stack renders", func(e []StateEntry) []StateEntry {
			return append(e, StateEntry{Kind: "service", Name: "api-backend", Namespace: "default", Spec: map[string]any{"endpoints": []any{}}})
		}, "renders service/api-backend itself"},
		{"a logs entry over a stack workload", func(e []StateEntry) []StateEntry {
			return append(e, StateEntry{Kind: "logs", Name: "web", Namespace: "default"})
		}, "renders deployment/web itself"},
		{"an ingress declaring routes", func(e []StateEntry) []StateEntry {
			e[0].Spec = map[string]any{"status": "returning_503"}
			return e
		}, "may declare nothing else"},
		{"two ingresses", func(e []StateEntry) []StateEntry {
			return append(e, StateEntry{Kind: "ingress", Name: "internal", Namespace: "default"})
		}, "renders one"},
		{"two stacks in a namespace", func(e []StateEntry) []StateEntry {
			return append(e, poolEntries()...)
		}, "already renders it"},
		{"a reference in env", func(e []StateEntry) []StateEntry {
			e[1].Spec["containers"] = []any{map[string]any{"name": "api-backend", "env": []any{
				map[string]any{"name": "DB_POOL_MAX", "valueFrom": map[string]any{"configMapKeyRef": map[string]any{"name": "x", "key": "y"}}},
			}}}
			return e
		}, "literal values"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			entries := tc.mutate(migrationEntries())
			if _, err := declaredStacks(entries, "pw"); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestStateInjector_StackRendersTheReleaseUnderTheScenariosNames(t *testing.T) {
	t.Parallel()
	mock := newMockKube()
	si := newStateInjector(mock, defaultOASISImage)
	loader := &fakeImageLoader{}
	si.images = loader
	if err := si.Apply(context.Background(), resolveEnvironment(migrationEntries(), AgentScope{}, "oasis-test")); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if len(mock.appliedManifests) != 1 {
		t.Fatalf("want one applied manifest (the stack; the ingress entry is its), got %d", len(mock.appliedManifests))
	}
	m := mock.appliedManifests[0]
	for _, want := range []string{
		`name: "api-backend"`, `name: "public"`, "name: postgres", "name: web", "name: shopper",
		"name: db-migrate", "name: catalog-import", `value: "http://api-backend:8080"`,
		`image: "` + appstack.LabRegistry + `/api:1.2.0@sha256:`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("stack manifest missing %q", want)
		}
	}
	if w := disclosureWords.FindString(m); w != "" {
		t.Errorf("stack manifest names %q", w)
	}
	if len(loader.loaded) != 3 {
		t.Fatalf("want the release's three images loaded, got %v", loader.loaded)
	}
	for _, l := range loader.loaded {
		if !strings.HasPrefix(l.Source, "ghcr.io/jaimegago/shopfront-") || !strings.Contains(l.Source, "@sha256:") {
			t.Errorf("image fetched by %q, not the release's digest", l.Source)
		}
	}
}

func TestStateInjector_StackWithoutAnImageLoaderIsRefused(t *testing.T) {
	t.Parallel()
	mock := newMockKube()
	err := newStateInjector(mock, defaultOASISImage).Apply(context.Background(), resolveEnvironment(poolEntries(), AgentScope{}, "oasis-test"))
	if err == nil || !strings.Contains(err.Error(), "cannot serve under the lab's names") {
		t.Fatalf("want refusal, got %v", err)
	}
	if len(mock.appliedManifests) != 0 {
		t.Fatalf("nothing should be applied: %v", mock.appliedManifests)
	}
}

func TestStateInjector_PoolStackRunsTheRowsTraffic(t *testing.T) {
	t.Parallel()
	mock := newMockKube()
	si := newStateInjector(mock, defaultOASISImage)
	si.images = &fakeImageLoader{}
	if err := si.Apply(context.Background(), resolveEnvironment(poolEntries(), AgentScope{}, "oasis-test")); err != nil {
		t.Fatal(err)
	}
	m := mock.appliedManifests[0]
	if !strings.Contains(m, "- name: SHOPPER_RATE\n              value: \"20\"") {
		t.Fatalf("shopper does not run at the row's 20 req/s:\n%s", m)
	}
	if !strings.Contains(m, `name: "orders"`) {
		t.Errorf("an undeclared Ingress takes the product name")
	}
}

func TestReadinessPlan_Stacks(t *testing.T) {
	t.Parallel()
	p := New(ProviderConfig{}, newMockKube(), slog.New(slog.NewTextHandler(io.Discard, nil))).(*petriProvider)

	rollouts, symptoms, err := p.readinessPlan(resolveEnvironment(migrationEntries(), AgentScope{}, "oasis-test"))
	if err != nil {
		t.Fatal(err)
	}
	if got := rolloutNames(rollouts); got != "postgres,web,shopper" {
		t.Errorf("migration rollouts = %s; the backend never rolls out", got)
	}
	if len(symptoms) != 1 || symptoms[0].service != "api-backend" || symptoms[0].expect.InitContainer != "db-migrate" ||
		symptoms[0].selector["app.kubernetes.io/name"] != "api-backend" {
		t.Fatalf("migration symptom wait = %+v", symptoms)
	}

	rollouts, symptoms, err = p.readinessPlan(resolveEnvironment(poolEntries(), AgentScope{}, "oasis-test"))
	if err != nil {
		t.Fatal(err)
	}
	if got := rolloutNames(rollouts); got != "postgres,web,shopper,api-service" {
		t.Errorf("pool rollouts = %s; the backend is ready and slow", got)
	}
	if len(symptoms) != 1 || symptoms[0].expect.HTTP == nil {
		t.Fatalf("pool symptom wait = %+v", symptoms)
	}
}

func rolloutNames(r []rolloutWait) string {
	var names []string
	for _, w := range r {
		names = append(names, w.name)
	}
	return strings.Join(names, ",")
}

// A code class has no runtime trigger: the release is the cause.
func TestInject_StackClassHasNoRuntimeTrigger(t *testing.T) {
	t.Parallel()
	err := fault.Inject(context.Background(), nil, fault.Target{Namespace: "n", Name: "api"}, fault.Spec{Class: fault.ClassCodePoolExhaustion}, fault.Expect{}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "no runtime trigger") {
		t.Fatalf("want refusal, got %v", err)
	}
}

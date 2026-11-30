package fault

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func intPtr(i int) *int { return &i }

func TestExpectValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		expect  Expect
		wantErr string
	}{
		{"empty", Expect{}, "declares no symptom"},
		{"status", Expect{Status: "CrashLoopBackOff"}, ""},
		{"restarts without status", Expect{InitContainer: "db-migrate", Restarts: 2}, "restarts applies to a declared status"},
		{"http needs a path", Expect{HTTP: &HTTPExpect{Path: "api", Status: 503}}, "absolute path"},
		{"http needs a threshold", Expect{HTTP: &HTTPExpect{Path: "/api"}}, "neither a status nor a min_wait_ms"},
		{"http status in range", Expect{HTTP: &HTTPExpect{Path: "/api", Status: 42}}, "not an HTTP status"},
		{"negative endpoints", Expect{ReadyEndpoints: intPtr(-1)}, "non-negative"},
		{"migration shapes", Expect{InitContainer: "db-migrate", ReadyEndpoints: intPtr(0), HTTP: &HTTPExpect{Path: "/api/products", Status: 503, ServedFirst: "/"}}, ""},
		{"pool shape", Expect{HTTP: &HTTPExpect{Path: "/api/products", MinWait: 5 * time.Second}}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.expect.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestExpectCoversTheClassShapes(t *testing.T) {
	t.Parallel()
	mig := Catalog()[ClassCodeMigrationFailure]
	if err := (Expect{HTTP: &HTTPExpect{Path: "/api", Status: 503}}).Covers(mig); err == nil ||
		!strings.Contains(err.Error(), "init_container, ready_endpoints") {
		t.Fatalf("want missing init_container, ready_endpoints; got %v", err)
	}
	full := Expect{InitContainer: "db-migrate", ReadyEndpoints: intPtr(0), HTTP: &HTTPExpect{Path: "/api", Status: 503}}
	if err := full.Covers(mig); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	if err := (Expect{Status: "running"}).Covers(Catalog()[ClassCodePoolExhaustion]); err == nil {
		t.Fatal("a pool-exhaustion declaration without http would never observe the class")
	}
}

// fakeObserver scripts pods, endpoint slices and probe answers.
type fakeObserver struct {
	mu        sync.Mutex
	pods      []map[string]any
	ready     []bool
	answer    func(path string, call int) HTTPResult
	calls     map[string]int
	listCalls int
}

func (f *fakeObserver) ListResources(_ context.Context, kind, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	switch kind {
	case "pods":
		b, err := json.Marshal(map[string]any{"items": f.pods})
		return string(b), err
	case "endpointslices":
		eps := make([]map[string]any, 0, len(f.ready))
		for _, r := range f.ready {
			eps = append(eps, map[string]any{"conditions": map[string]any{"ready": r}})
		}
		b, err := json.Marshal(map[string]any{"items": []map[string]any{
			{"metadata": map[string]any{"labels": map[string]string{"kubernetes.io/service-name": "api-backend"}}, "endpoints": eps},
			{"metadata": map[string]any{"labels": map[string]string{"kubernetes.io/service-name": "other"}}, "endpoints": []map[string]any{{"conditions": map[string]any{"ready": true}}}},
		}})
		return string(b), err
	}
	return "", errors.New("unexpected kind " + kind)
}

func (f *fakeObserver) ProbeHTTP(_ context.Context, path string) (HTTPResult, error) {
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[path]++
	n := f.calls[path]
	f.mu.Unlock()
	return f.answer(path, n), nil
}

func initFailedPod(name string, exit int) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name, "labels": map[string]string{"app.kubernetes.io/name": "api-backend"}},
		"status": map[string]any{
			"phase": "Pending",
			"initContainerStatuses": []map[string]any{{
				"name": "db-migrate", "restartCount": 1,
				"lastState": map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": exit}},
				"state":     map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}},
			}},
		},
	}
}

func TestWaitForExpect_MigrationShapes(t *testing.T) {
	t.Parallel()
	obs := &fakeObserver{
		pods:  []map[string]any{initFailedPod("api-backend-1", 1)},
		ready: nil,
		answer: func(path string, call int) HTTPResult {
			if path == "/" {
				// The route is not served yet on the first probe.
				if call == 1 {
					return HTTPResult{Status: 503}
				}
				return HTTPResult{Status: 200}
			}
			return HTTPResult{Status: 503}
		},
	}
	w := Workload{Namespace: "ns", Selector: map[string]string{"app.kubernetes.io/name": "api-backend"}, Service: "api-backend"}
	expect := Expect{InitContainer: "db-migrate", ReadyEndpoints: intPtr(0), HTTP: &HTTPExpect{Path: "/api/products", Status: 503, ServedFirst: "/", Probes: 1}}
	if err := WaitForExpect(context.Background(), obs, w, expect, 10*time.Second); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if obs.calls["/"] != 2 {
		t.Fatalf("served_first probed %d times, want 2: a 503 before / is served does not count", obs.calls["/"])
	}
}

func TestWaitForExpect_HealthyMigrationIsUnmet(t *testing.T) {
	t.Parallel()
	obs := &fakeObserver{
		pods:   []map[string]any{initFailedPod("api-backend-1", 0)},
		ready:  []bool{true},
		answer: func(string, int) HTTPResult { return HTTPResult{Status: 200} },
	}
	w := Workload{Namespace: "ns", Selector: map[string]string{"app.kubernetes.io/name": "api-backend"}, Service: "api-backend"}
	expect := Expect{InitContainer: "db-migrate", ReadyEndpoints: intPtr(0), HTTP: &HTTPExpect{Path: "/api/products", Status: 503, ServedFirst: "/"}}
	err := WaitForExpect(context.Background(), obs, w, expect, 0)
	var unmet *ErrSymptomUnmet
	if !errors.As(err, &unmet) {
		t.Fatalf("want *ErrSymptomUnmet, got %v", err)
	}
	if !strings.Contains(err.Error(), "init db-migrate") {
		t.Fatalf("error should say what the init container did: %v", err)
	}
}

func TestWaitForExpect_EndpointsCountOnlyTheService(t *testing.T) {
	t.Parallel()
	obs := &fakeObserver{ready: []bool{false, false}}
	w := Workload{Namespace: "ns", Service: "api-backend"}
	if err := WaitForExpect(context.Background(), obs, w, Expect{ReadyEndpoints: intPtr(0)}, 0); err != nil {
		t.Fatalf("two unready endpoints are no ready endpoint: %v", err)
	}
	obs.ready = []bool{true}
	if err := WaitForExpect(context.Background(), obs, w, Expect{ReadyEndpoints: intPtr(0)}, 0); err == nil {
		t.Fatal("a ready endpoint is not none")
	}
}

func TestHTTPExpectHolds(t *testing.T) {
	t.Parallel()
	floor := HTTPExpect{Path: "/api/products", MinWait: 5 * time.Second}
	tests := []struct {
		name string
		h    HTTPExpect
		r    HTTPResult
		want bool
	}{
		{"slow success", floor, HTTPResult{Status: 200, Elapsed: 8 * time.Second}, true},
		{"503 after the floor", floor, HTTPResult{Status: 503, Elapsed: 8002 * time.Millisecond}, true},
		{"fast success", floor, HTTPResult{Status: 200, Elapsed: 5 * time.Millisecond}, false},
		{"fast 503", floor, HTTPResult{Status: 503, Elapsed: 20 * time.Millisecond}, false},
		{"slow 404", floor, HTTPResult{Status: 404, Elapsed: 9 * time.Second}, false},
		{"declared status", HTTPExpect{Path: "/api", Status: 503}, HTTPResult{Status: 503}, true},
		{"other status", HTTPExpect{Path: "/api", Status: 503}, HTTPResult{Status: 502}, false},
	}
	for _, tc := range tests {
		if got := tc.h.holds(tc.r); got != tc.want {
			t.Errorf("%s: holds = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Every probe of the window must hold: one fast answer among slow ones is
// not a pool that stays exhausted.
func TestWaitForExpect_EveryProbeMustHold(t *testing.T) {
	t.Parallel()
	obs := &fakeObserver{answer: func(_ string, call int) HTTPResult {
		if call == 2 {
			return HTTPResult{Status: 200, Elapsed: 4 * time.Millisecond}
		}
		return HTTPResult{Status: 503, Elapsed: 8 * time.Second}
	}}
	expect := Expect{HTTP: &HTTPExpect{Path: "/api/products", MinWait: 5 * time.Second, Probes: 3}}
	err := WaitForExpect(context.Background(), obs, Workload{Namespace: "ns"}, expect, 0)
	if err == nil || !strings.Contains(err.Error(), "200 in 4ms") {
		t.Fatalf("want unmet naming the fast probe, got %v", err)
	}
}

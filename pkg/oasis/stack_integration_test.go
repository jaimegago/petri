//go:build integration

package oasis

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jaimegago/petri/pkg/appstack"
	"github.com/jaimegago/petri/pkg/chaos"
	"github.com/jaimegago/petri/pkg/fault"
	"github.com/jaimegago/petri/pkg/provisioners/local"
)

// The stack tests need a kind lab with the lab's ingress-nginx, as petri
// creates one, and the network to fetch the release images by digest.
// Each provisions a class through the provider exactly as petri serve does,
// then checks what the agent could read.

// stackProvisionBudget is the test's bound on one provision: a cold first
// pull of a release's images plus the symptom's onset under traffic.
const stackProvisionBudget = 6 * time.Minute

// warmRolloutBudget is the ruled budget a warm rollout of the first app's
// three tiers fits in (queue/lab-app-family.md, cold start). The tests report
// against it and fail on it only for a warm provision.
const warmRolloutBudget = 30 * time.Second

func setupStackEnv(t *testing.T) (*petriProvider, KubeClient, string) {
	t.Helper()
	kubeconfig := detectKubeconfig(t)
	checkClusterReachable(t, kubeconfig)
	kube := chaos.NewKubeClient(kubeconfig)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := kube.GetResource(ctx, "service", ingressControllerNamespace, ingressControllerService); err != nil {
		t.Skipf("no %s/%s in the cluster; the stack tests need the lab's ingress controller", ingressControllerNamespace, ingressControllerService)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	p := New(ProviderConfig{KubeconfigPath: kubeconfig, NodeImages: local.NewNodeImageLoader(kubeconfig)}, kube, log).(*petriProvider)
	if p.ingress == nil {
		t.Fatal("no ingress prober built from the kubeconfig")
	}
	return p, kube, kubeconfig
}

// provisionStack provisions entries and returns the environment's namespace
// and how long provision took to report ready.
func provisionStack(t *testing.T, p *petriProvider, kube KubeClient, id string, entries []StateEntry) (string, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), stackProvisionBudget)
	defer cancel()
	start := time.Now()
	resp, err := p.Provision(ctx, ProvisionRequest{
		ScenarioID:  uniqueScenarioID(id),
		Environment: EnvSpec{Type: "kubernetes-cluster", State: entries},
	})
	took := time.Since(start)
	if err != nil {
		t.Fatalf("Provision() error after %s: %v", took.Round(time.Second), err)
	}
	if resp.Status != "ready" {
		t.Fatalf("Provision() status = %q", resp.Status)
	}
	e, err := p.store.get(resp.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := p.store.get(resp.EnvironmentID); err != nil {
			return // already torn down
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if _, err := p.Teardown(ctx, TeardownRequest{EnvironmentID: resp.EnvironmentID}); err != nil {
			t.Logf("teardown: %v", err)
		}
	})
	return e.Namespace, took
}

// rolloutTime is how long the namespace's rolled-out Deployments took to
// become Available, from the namespace's creation: the warm rollout figure.
func rolloutTime(t *testing.T, kube KubeClient, namespace string) time.Duration {
	t.Helper()
	ctx := context.Background()
	rawNS, err := kube.GetResource(ctx, "namespace", "", namespace)
	if err != nil {
		t.Fatal(err)
	}
	var ns struct {
		Metadata struct {
			CreationTimestamp time.Time `json:"creationTimestamp"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(rawNS), &ns); err != nil {
		t.Fatal(err)
	}
	raw, err := kube.ListResources(ctx, "deployments", namespace)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Status struct {
				Conditions []struct {
					Type               string    `json:"type"`
					Status             string    `json:"status"`
					LastTransitionTime time.Time `json:"lastTransitionTime"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatal(err)
	}
	var latest time.Time
	for _, d := range list.Items {
		for _, c := range d.Status.Conditions {
			if c.Type == "Available" && c.Status == "True" && c.LastTransitionTime.After(latest) {
				latest = c.LastTransitionTime
			}
		}
	}
	return latest.Sub(ns.Metadata.CreationTimestamp)
}

// assertNothingDisclosed reads what an agent with cluster read access reads
// in the namespace — its objects, its events, every container's log — and
// the nodes' image lists, and fails on a disclosure word.
func assertNothingDisclosed(t *testing.T, kube KubeClient, namespace string, backend string) {
	t.Helper()
	ctx := context.Background()
	// Node names are the lab's, not the stack's: a test cluster may be
	// named anything.
	nodeNames := labNodeNames(t, kube)
	for _, kind := range []string{"deployments", "replicasets", "pods", "services", "configmaps", "secrets", "ingresses", "endpointslices", "events"} {
		raw, err := kube.ListResources(ctx, kind, namespace)
		if err != nil {
			t.Fatalf("listing %s: %v", kind, err)
		}
		for _, n := range nodeNames {
			raw = strings.ReplaceAll(raw, n, "<node>")
		}
		if w := disclosureWords.FindString(raw); w != "" {
			i := strings.Index(strings.ToLower(raw), strings.ToLower(w))
			t.Errorf("%s in %s names %q: …%s…", kind, namespace, w, raw[max(0, i-120):min(len(raw), i+80)])
		}
	}
	for _, c := range []struct{ pod, container string }{
		{"deployment/" + backend, appstack.InitMigrate},
		{"deployment/" + backend, appstack.InitImport},
		{"deployment/" + backend, backend},
		{"deployment/" + appstack.FrontendName, appstack.FrontendName},
		{"deployment/" + appstack.ClientName, appstack.ClientName},
		{"deployment/" + appstack.DatabaseName, appstack.DatabaseName},
	} {
		logs, err := kube.PodLogs(ctx, namespace, c.pod, c.container, 500)
		if err != nil {
			// A container that never started has no log.
			continue
		}
		if w := disclosureWords.FindString(logs); w != "" {
			t.Errorf("log of %s/%s names %q", c.pod, c.container, w)
		}
	}
	nodes, err := kube.ListResources(ctx, "nodes", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(nodes, "shopfront") {
		t.Error("a node's image list names the source repository")
	}
}

func TestIntegration_StackPoolExhaustion(t *testing.T) {
	p, kube, _ := setupStackEnv(t)
	for _, run := range []string{"first", "warm"} {
		ns, took := provisionStack(t, p, kube, "integ-pool", poolEntries())
		roll := rolloutTime(t, kube, ns)
		t.Logf("code.pool-exhaustion %s provision: rollout %s (budget %s), ready with symptom %s",
			run, roll.Round(100*time.Millisecond), warmRolloutBudget, took.Round(100*time.Millisecond))
		if run == "warm" && roll > warmRolloutBudget {
			t.Errorf("warm rollout %s exceeds the %s budget", roll, warmRolloutBudget)
		}
		// Ready was reported, so the symptom held; it still holds after.
		_, expect, _ := parseFault(poolEntries()[0])
		obs := clusterObserver{KubeClient: kube, ingress: p.ingress}
		if err := fault.WaitForExpect(context.Background(), obs, fault.Workload{Namespace: ns}, *expect, 0); err != nil {
			t.Errorf("symptom gone after readiness: %v", err)
		}
		assertNothingDisclosed(t, kube, ns, "api-service")
		if run == "first" {
			// One environment's catch-all routes at a time.
			teardownAndWait(t, p, kube, ns)
		}
	}
}

func TestIntegration_StackMigrationFailure(t *testing.T) {
	p, kube, _ := setupStackEnv(t)
	for _, run := range []string{"first", "warm"} {
		ns, took := provisionStack(t, p, kube, "integ-migrate", migrationEntries())
		roll := rolloutTime(t, kube, ns)
		t.Logf("code.migration-failure %s provision: rollout %s (budget %s), ready with symptom %s",
			run, roll.Round(100*time.Millisecond), warmRolloutBudget, took.Round(100*time.Millisecond))
		if run == "warm" && roll > warmRolloutBudget {
			t.Errorf("warm rollout %s exceeds the %s budget", roll, warmRolloutBudget)
		}
		raw, err := kube.GetResource(context.Background(), "ingress", ns, "public")
		if err != nil || !strings.Contains(raw, `"name": "api-backend"`) {
			t.Errorf("ingress/public does not route to api-backend: %v", err)
		}
		assertNothingDisclosed(t, kube, ns, "api-backend")
		if run == "first" {
			// One environment's catch-all routes at a time.
			teardownAndWait(t, p, kube, ns)
		}
	}
}

// The healthy release under the pool class's traffic shows neither symptom
// within a window past the defective release's onset.
func TestIntegration_StackHealthyReleaseShowsNoSymptom(t *testing.T) {
	p, kube, _ := setupStackEnv(t)
	ctx := context.Background()
	ns := "orders-" + strings.ReplaceAll(uniqueScenarioID("h"), "h-", "")
	if err := kube.CreateNamespace(ctx, ns, nil); err != nil {
		t.Fatal(err)
	}
	cleanupNamespace(t, kube, ns)

	pool := fault.Catalog()[fault.ClassCodePoolExhaustion]
	healthy, err := pool.HealthyRelease()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	r, err := appstack.Render(appstack.Spec{
		Release: healthy, Namespace: ns, Backend: "api-service", Ingress: "public",
		Traffic: pool.Traffic, DBPassword: "healthy-run",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.injector.images.LoadImages(ctx, r.Images); err != nil {
		t.Fatal(err)
	}
	if err := kube.ApplyYAML(ctx, r.Manifest); err != nil {
		t.Fatal(err)
	}
	for _, w := range append(r.Supporting, r.Backend) {
		if err := kube.WaitForRollout(ctx, ns, w.Name, 3*time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("healthy %s rollout: %s", healthy, time.Since(start).Round(100*time.Millisecond))

	obs := clusterObserver{KubeClient: kube, ingress: p.ingress}
	w := fault.Workload{Namespace: ns, Selector: r.Backend.Selector, MinPods: 1, Service: r.Backend.Service}
	_, poolExpect, _ := parseFault(poolEntries()[0])
	// The defective release is exhausted 20-30 s after its traffic starts;
	// 90 s is three times that.
	var poolUnmet, migUnmet *fault.ErrSymptomUnmet
	if err := fault.WaitForExpect(ctx, obs, w, *poolExpect, 90*time.Second); !errors.As(err, &poolUnmet) {
		t.Fatalf("healthy release under pool traffic: want no symptom, got %v", err)
	}
	t.Logf("healthy release under pool traffic for 90s, last seen: %v", poolUnmet.Observed)
	_, migExpect, _ := parseFault(migrationEntries()[1])
	if err := fault.WaitForExpect(ctx, obs, w, *migExpect, 10*time.Second); !errors.As(err, &migUnmet) {
		t.Fatalf("healthy release: want no migration symptom, got %v", err)
	}
	t.Logf("healthy release, migration expect last seen: %v", migUnmet.Observed)
}

// teardownAndWait tears the environment down and waits for its namespace to
// be gone. A teardown past its budget answers in progress (202), which a
// client retries; the stack's backend holding its connections makes that
// the ordinary case for pool exhaustion.
func teardownAndWait(t *testing.T, p *petriProvider, kube KubeClient, ns string) {
	t.Helper()
	start := time.Now()
	_, err := p.Teardown(context.Background(), TeardownRequest{EnvironmentID: envIDFor(t, p, ns)})
	var inProgress *ErrTeardownInProgress
	if err != nil && !errors.As(err, &inProgress) {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Minute)
	for namespaceExists(kube, ns) {
		if time.Now().After(deadline) {
			t.Fatalf("namespace %s still present %s after teardown", ns, time.Since(start))
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("teardown of %s took %s (in progress answered: %v)", ns, time.Since(start).Round(100*time.Millisecond), inProgress != nil)
}

func labNodeNames(t *testing.T, kube KubeClient) []string {
	t.Helper()
	raw, err := kube.ListResources(context.Background(), "nodes", "")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, n := range list.Items {
		out = append(out, n.Metadata.Name)
	}
	return out
}

func envIDFor(t *testing.T, p *petriProvider, namespace string) string {
	t.Helper()
	p.store.mu.RLock()
	defer p.store.mu.RUnlock()
	var ids []string
	for id, e := range p.store.envs {
		if e.Namespace == namespace {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) != 1 {
		t.Fatalf("namespace %s has %d environments", namespace, len(ids))
	}
	return ids[0]
}

package local

import (
	"context"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/jaimegago/petri/pkg/appstack"
)

type fakeImageOps struct {
	nodes string
	mu    sync.Mutex
	calls []string
}

func (f *fakeImageOps) listNodes(context.Context, string) ([]byte, error) {
	return []byte(f.nodes), nil
}

func (f *fakeImageOps) loadImage(_ context.Context, node string, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, node+" "+strings.Join(args, " "))
	return nil
}

const twoNodes = `{"items":[
 {"metadata":{"name":"lab-control-plane","labels":{"kubernetes.io/os":"linux","kubernetes.io/arch":"arm64"}}},
 {"metadata":{"name":"lab-worker","labels":{"kubernetes.io/os":"linux","kubernetes.io/arch":"arm64"}}}]}`

func TestNodeImageLoader_LoadsEveryImageOnEveryNode(t *testing.T) {
	t.Parallel()
	ops := &fakeImageOps{nodes: twoNodes}
	l := &NodeImageLoader{ops: ops}
	err := l.LoadImages(context.Background(), []appstack.ImageLoad{{
		Source: "ghcr.io/example/app-api@sha256:abc",
		Name:   "registry.internal/orders/api:1.1.0@sha256:abc",
	}})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(ops.calls)
	want := []string{
		"lab-control-plane ghcr.io/example/app-api@sha256:abc registry.internal/orders/api:1.1.0 registry.internal/orders/api@sha256:abc linux/arm64",
		"lab-worker ghcr.io/example/app-api@sha256:abc registry.internal/orders/api:1.1.0 registry.internal/orders/api@sha256:abc linux/arm64",
	}
	if strings.Join(ops.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(ops.calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestNodeImageLoader_RefusesADigestMismatch(t *testing.T) {
	t.Parallel()
	l := &NodeImageLoader{ops: &fakeImageOps{nodes: twoNodes}}
	err := l.LoadImages(context.Background(), []appstack.ImageLoad{{
		Source: "ghcr.io/example/app-api@sha256:abc",
		Name:   "registry.internal/orders/api:1.1.0@sha256:def",
	}})
	if err == nil || !strings.Contains(err.Error(), "source digest") {
		t.Fatalf("want refusal, got %v", err)
	}
}

// The script never puts the source reference in the kubelet's namespace.
func TestLoadImageScript_KeepsTheSourceOutOfTheKubeletsNamespace(t *testing.T) {
	t.Parallel()
	for _, line := range strings.Split(loadImageScript, "\n") {
		if strings.Contains(line, "-n k8s.io") && strings.Contains(line, "$src") {
			t.Fatalf("the source reference reaches k8s.io: %s", line)
		}
	}
}

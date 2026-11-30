package local

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jaimegago/petri/pkg/appstack"
	"golang.org/x/sync/errgroup"
)

// NodeImageLoader loads images onto every node of a kind lab under the
// names a rendered stack's pod specs reference (appstack.ImageLoad.Name),
// so that nothing in the cluster names where an image was fetched from.
//
// Each image is pulled on the node, by digest, into a containerd namespace
// the kubelet does not read, renamed there, and imported into the kubelet's
// namespace under the lab name alone. The node's image list — which the API
// serves as node status — therefore never carries the source reference. An
// image already present under its lab name is not fetched again. kind names
// each node's container after the node, so the node name addresses both.
type NodeImageLoader struct {
	kubeconfig string
	ops        imageOps
}

// imageOps is the node surface the loader drives; tests replace it.
type imageOps interface {
	listNodes(ctx context.Context, kubeconfig string) ([]byte, error)
	loadImage(ctx context.Context, node string, args ...string) error
}

// NewNodeImageLoader returns a loader for the kind lab kubeconfig reaches.
func NewNodeImageLoader(kubeconfig string) *NodeImageLoader {
	return &NodeImageLoader{kubeconfig: kubeconfig, ops: cliImageOps{}}
}

// stagingNamespace is the containerd namespace images are pulled into
// before they are renamed. The kubelet reads only k8s.io.
const stagingNamespace = "staging"

// loadImageScript loads one image onto the node it runs on. Its arguments
// arrive positionally, never interpolated: the source reference, the lab
// name with its tag, the lab name at the digest, and the node's platform.
const loadImageScript = `set -e
src=$1; tagged=$2; digested=$3; platform=$4; ns=` + stagingNamespace + `
if ctr -n k8s.io images ls -q | grep -qxF "$digested"; then exit 0; fi
ctr -n "$ns" images pull --platform "$platform" "$src" >/dev/null
ctr -n "$ns" images tag --force "$src" "$tagged" >/dev/null
ctr -n "$ns" images tag --force "$src" "$digested" >/dev/null
tar=$(mktemp)
ctr -n "$ns" images export --platform "$platform" "$tar" "$tagged" "$digested"
ctr -n k8s.io images import --platform "$platform" "$tar" >/dev/null
rm -f "$tar"
ctr -n "$ns" images rm "$src" "$tagged" "$digested" >/dev/null
`

// LoadImages loads every image onto every node, nodes in parallel.
func (l *NodeImageLoader) LoadImages(ctx context.Context, images []appstack.ImageLoad) error {
	if len(images) == 0 {
		return nil
	}
	raw, err := l.ops.listNodes(ctx, l.kubeconfig)
	if err != nil {
		return fmt.Errorf("listing nodes: %w", err)
	}
	nodes, err := parseNodePlatforms(raw)
	if err != nil {
		return err
	}
	if len(nodes) == 0 {
		return fmt.Errorf("the lab has no nodes to load images onto")
	}
	type load struct{ source, tagged, digested string }
	loads := make([]load, 0, len(images))
	for _, img := range images {
		tagged, digest, ok := strings.Cut(img.Name, "@")
		if !ok || !strings.Contains(tagged, ":") || !strings.HasSuffix(img.Source, "@"+digest) {
			return fmt.Errorf("image %q is not loaded under a tagged name at its source digest %q", img.Name, img.Source)
		}
		repo := tagged[:strings.LastIndex(tagged, ":")]
		loads = append(loads, load{source: img.Source, tagged: tagged, digested: repo + "@" + digest})
	}
	g, gctx := errgroup.WithContext(ctx)
	for _, n := range nodes {
		g.Go(func() error {
			for _, ld := range loads {
				if err := l.ops.loadImage(gctx, n.name, ld.source, ld.tagged, ld.digested, n.platform); err != nil {
					return fmt.Errorf("node %s: loading %s: %w", n.name, ld.tagged, err)
				}
			}
			return nil
		})
	}
	return g.Wait()
}

type nodePlatform struct{ name, platform string }

func parseNodePlatforms(raw []byte) ([]nodePlatform, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parsing nodes: %w", err)
	}
	out := make([]nodePlatform, 0, len(list.Items))
	for _, n := range list.Items {
		os, arch := n.Metadata.Labels["kubernetes.io/os"], n.Metadata.Labels["kubernetes.io/arch"]
		if os == "" || arch == "" {
			return nil, fmt.Errorf("node %s carries no kubernetes.io/os and kubernetes.io/arch labels", n.Metadata.Name)
		}
		out = append(out, nodePlatform{name: n.Metadata.Name, platform: os + "/" + arch})
	}
	return out, nil
}

type cliImageOps struct{}

func (cliImageOps) listNodes(ctx context.Context, kubeconfig string) ([]byte, error) {
	out, err := runOutput(ctx, "kubectl", "--kubeconfig", kubeconfig, "get", "nodes", "-o", "json")
	return []byte(out), err
}

func (cliImageOps) loadImage(ctx context.Context, node string, args ...string) error {
	return runCmd(ctx, "docker", append([]string{"exec", node, "sh", "-c", loadImageScript, "sh"}, args...)...)
}

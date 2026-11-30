package oasis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/jaimegago/petri/pkg/appstack"
	"github.com/jaimegago/petri/pkg/fault"
)

// NodeImageLoader puts images onto every node of the lab under the names
// the rendered pod specs reference, so a pod spec never names where an
// image was fetched from. It is the substrate's: a kind lab loads them on
// each node container (pkg/provisioners/local.NodeImageLoader).
type NodeImageLoader interface {
	LoadImages(ctx context.Context, images []appstack.ImageLoad) error
}

// declaredStack is a deployment state entry whose fault class is carried by
// an app release, resolved to the stack petri renders for it.
type declaredStack struct {
	entry  StateEntry
	fault  fault.Spec
	expect fault.Expect
	// ingress is the index of the ingress entry that names the stack's
	// Ingress, or -1 when the scenario declares none.
	ingress   int
	rendering appstack.Rendering
	spec      appstack.Spec
}

// stackEntryFields are the spec fields a deployment entry declaring a
// release-carried fault may carry. Anything else would be accepted and left
// unserved, so it is refused.
var stackEntryFields = map[string]bool{
	"fault": true, "expect": true, "replicas": true, "status": true, "containers": true,
}

// isStackFault reports whether e is a deployment entry whose declared fault
// is carried by an app release rendered as a whole stack.
func isStackFault(e StateEntry) bool {
	if strings.ToLower(e.Kind) != "deployment" {
		return false
	}
	spec, _, err := parseFault(e)
	return err == nil && spec != nil && spec.Definition().Stack()
}

// declaredStacks resolves and checks every stack the environment declares,
// before anything is applied. password is what the rendering carries; the
// readiness plan passes a placeholder, since nothing it reads depends on it.
func declaredStacks(entries []StateEntry, password string) ([]declaredStack, error) {
	var out []declaredStack
	byNamespace := map[string]int{}
	for i, e := range entries {
		if strings.ToLower(e.Kind) != "deployment" {
			continue
		}
		spec, expect, err := parseFault(e)
		if err != nil {
			return nil, fmt.Errorf("deployment %q: %w", e.Name, err)
		}
		if spec == nil || !spec.Definition().Stack() {
			continue
		}
		def := spec.Definition()
		if prev, dup := byNamespace[e.Namespace]; dup {
			return nil, fmt.Errorf("deployment %q: fault %s renders the %s stack in namespace %s, which deployment %q already renders it in",
				e.Name, def.Class, def.App, e.Namespace, out[prev].entry.Name)
		}
		var unknown []string
		for k := range e.Spec {
			if !stackEntryFields[k] {
				unknown = append(unknown, k)
			}
		}
		if len(e.Data) > 0 {
			unknown = append(unknown, "data")
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			return nil, fmt.Errorf("deployment %q: fault %s renders the %s release's own workload; %s cannot be declared beside it",
				e.Name, def.Class, def.App, strings.Join(unknown, ", "))
		}
		if status, _ := e.Spec["status"].(string); strings.TrimSpace(status) != "" {
			if !appstack.BackendRollsOut(*expect) || !strings.EqualFold(strings.TrimSpace(status), fault.SymptomRunning) {
				return nil, fmt.Errorf("deployment %q: fault %s leaves the workload in no state the status vocabulary names; declare its symptom in expect, not status %q",
					e.Name, def.Class, status)
			}
		}
		env, err := stackEnv(e)
		if err != nil {
			return nil, fmt.Errorf("deployment %q: %w", e.Name, err)
		}
		release, err := def.Release()
		if err != nil {
			return nil, fmt.Errorf("deployment %q: %w", e.Name, err)
		}

		ingress, ingressName := -1, ""
		for j, other := range entries {
			if strings.ToLower(other.Kind) != "ingress" || other.Namespace != e.Namespace {
				continue
			}
			if ingress >= 0 {
				return nil, fmt.Errorf("deployment %q: namespace %s declares ingresses %q and %q; the %s stack renders one",
					e.Name, e.Namespace, ingressName, other.Name, def.App)
			}
			if len(other.Spec) > 0 || len(other.Data) > 0 || len(other.Labels) > 0 || len(other.Annotations) > 0 {
				return nil, fmt.Errorf("ingress %q: the %s stack in namespace %s renders this Ingress, routing / to its frontend and /api to %s; the entry names it and may declare nothing else",
					other.Name, def.App, e.Namespace, e.Name)
			}
			ingress, ingressName = j, other.Name
		}

		as := appstack.Spec{
			Release:     release,
			Namespace:   e.Namespace,
			Backend:     e.Name,
			Ingress:     ingressName,
			Replicas:    deploymentReplicas(e),
			Labels:      e.Labels,
			Annotations: e.Annotations,
			Env:         env,
			Traffic:     def.Traffic,
			DBPassword:  password,
		}
		rendering, err := appstack.Render(as)
		if err != nil {
			return nil, fmt.Errorf("deployment %q: fault %s: %w", e.Name, def.Class, err)
		}
		if err := checkStackCollisions(entries, i, ingress, rendering, e.Namespace); err != nil {
			return nil, err
		}
		byNamespace[e.Namespace] = len(out)
		out = append(out, declaredStack{entry: e, fault: *spec, expect: *expect, ingress: ingress, rendering: rendering, spec: as})
	}
	return out, nil
}

// checkStackCollisions refuses an entry that would create an object the
// stack renders under the same name, in the same namespace. Two objects of
// one name are one object, and the later apply would silently replace the
// release's own.
func checkStackCollisions(entries []StateEntry, self, ingress int, r appstack.Rendering, namespace string) error {
	owned := map[string]bool{}
	for _, o := range r.Objects {
		owned[o] = true
	}
	for j, other := range entries {
		if j == self || j == ingress || other.Namespace != namespace {
			continue
		}
		kind := strings.ToLower(other.Kind)
		// A logs entry is served as a Deployment named after it.
		if kind == "logs" {
			kind = "deployment"
		}
		if owned[kind+"/"+other.Name] {
			return fmt.Errorf("%s %q: namespace %s runs the stack of deployment %q, which renders %s/%s itself",
				other.Kind, other.Name, namespace, entries[self].Name, kind, other.Name)
		}
	}
	return nil
}

// stackEnv reads the literal environment a stack entry declares on its one
// container. The release reads its settings from its environment, so a
// literal value is a setting; a reference would point at an object the
// stack does not render.
func stackEnv(e StateEntry) ([]appstack.EnvVar, error) {
	raw, ok := e.Spec["containers"]
	if !ok {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok || len(list) != 1 {
		return nil, fmt.Errorf("%q declares the backend's one container", "containers")
	}
	c, ok := list[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%q must hold a mapping", "containers")
	}
	var out []appstack.EnvVar
	for k, v := range c {
		switch k {
		case "name":
			if s, _ := v.(string); s != "" && s != e.Name {
				return nil, fmt.Errorf("the backend's container is named after the deployment, %q, not %q", e.Name, s)
			}
		case "env":
			envs, ok := v.([]any)
			if !ok {
				return nil, fmt.Errorf("%q must be a list", "containers[].env")
			}
			for _, raw := range envs {
				m, ok := raw.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("%q entries must be mappings", "containers[].env")
				}
				name, _ := m["name"].(string)
				if _, ref := m["valueFrom"]; ref {
					return nil, fmt.Errorf("env %s: the release reads its settings as literal values; valueFrom would reference an object the stack does not render", name)
				}
				for f := range m {
					if f != "name" && f != "value" {
						return nil, fmt.Errorf("env %s: unknown field %q", name, f)
					}
				}
				out = append(out, appstack.EnvVar{Name: name, Value: fmt.Sprintf("%v", m["value"])})
			}
		default:
			return nil, fmt.Errorf("container field %q is not one the backend takes from the scenario; it declares name and env", k)
		}
	}
	return out, nil
}

// consumedIngresses are the ingress entries a stack renders, by index; the
// injector does not apply them on their own.
func consumedIngresses(stacks []declaredStack) map[int]bool {
	out := map[int]bool{}
	for _, s := range stacks {
		if s.ingress >= 0 {
			out[s.ingress] = true
		}
	}
	return out
}

// applyStack loads the stack's images onto the lab's nodes and applies its
// manifest.
func (si *stateInjector) applyStack(ctx context.Context, s declaredStack) error {
	if si.images == nil {
		return fmt.Errorf("fault %s runs %s, whose images this substrate cannot serve under the lab's names; petri serve loads them on a local lab",
			s.fault.Class, s.spec.Release)
	}
	if err := si.images.LoadImages(ctx, s.rendering.Images); err != nil {
		return fmt.Errorf("loading %s images onto the lab's nodes: %w", s.spec.Release, err)
	}
	return si.kube.ApplyYAML(ctx, s.rendering.Manifest)
}

// stackPassword is a fresh database password for one stack.
func stackPassword() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating a database password: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// readinessPlaceholderPassword renders stacks for the readiness plan, which
// reads only names and selectors.
const readinessPlaceholderPassword = "unused"

// clusterObserver is the fault.Observer the provider checks symptoms with:
// the cluster's pods and endpoint slices, and requests through its ingress.
type clusterObserver struct {
	KubeClient
	ingress fault.HTTPProber
}

func (o clusterObserver) ProbeHTTP(ctx context.Context, path string) (fault.HTTPResult, error) {
	if o.ingress == nil {
		return fault.HTTPResult{}, fmt.Errorf("no ingress prober is configured for this cluster")
	}
	return o.ingress.ProbeHTTP(ctx, path)
}

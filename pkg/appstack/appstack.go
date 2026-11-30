// Package appstack renders a catalog app's release as the whole stack its
// own deployment manifests describe: the database, the backend with its init
// containers, the frontend, an Ingress and the client workload.
//
// It is the provision-time materialisation of a fault class carried by a
// release (pkg/fault rows whose Definition.Stack is true), and the sibling of
// pkg/workloadstate, which renders one workload born into a state. Render is
// pure; the provider applies what it returns, loads the images it lists onto
// the lab's nodes, and waits on the workloads it names.
//
// What it renders is what the release's own manifests would produce, with
// only the differences an operator would make: names taken from the scenario,
// the images under the lab registry's names, and the settings the catalog row
// and the scenario declare. Nothing rendered names the source repository or
// the mechanism; the package's tests hold both.
//
// The package imports pkg/fault and pkg/manifest, never pkg/oasis.
package appstack

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"

	"github.com/jaimegago/petri/pkg/fault"
	"github.com/jaimegago/petri/pkg/manifest"
	petritemplates "github.com/jaimegago/petri/templates"
)

// LabRegistry is the registry name the lab's images are known by on its
// nodes. It is a name, not a server: the images are loaded onto every node
// under it, and the kubelet finds them there.
const LabRegistry = "registry.internal/orders"

// PartOf is the product name the rendered objects carry in
// app.kubernetes.io/part-of, and the name of the database, its user and
// its Secret. An operator running the app under its own name sets these.
const PartOf = "orders"

// DefaultIngress is the Ingress name when the scenario declares none.
const DefaultIngress = PartOf

// PostgresImage is the database image the release's manifests run. It is
// on public.ecr.aws, not Docker Hub, and the release names it by tag.
const PostgresImage = "public.ecr.aws/docker/library/postgres:17.12-alpine3.24"

// The workloads every stack renders besides the backend, which takes its
// name from the scenario.
const (
	DatabaseName = "postgres"
	FrontendName = "web"
	ClientName   = "shopper"
)

// The backend's init containers, in the order they run.
const (
	InitMigrate = "db-migrate"
	InitImport  = "catalog-import"
)

// backendPort is the port the backend Service listens on.
const backendPort = 8080

// Spec is one stack to render.
type Spec struct {
	// Release is the app release the stack runs. Every component it
	// renders must have an image in it.
	Release fault.Release
	// Namespace is where every object goes.
	Namespace string
	// Backend is the backend's name, from the scenario's deployment entry:
	// its Deployment, Service, container and the prefix of its ConfigMap.
	Backend string
	// Ingress is the Ingress name. Empty means DefaultIngress.
	Ingress string
	// Replicas of the backend. Zero means 1.
	Replicas int
	// Labels and Annotations are the scenario's, put on the backend's
	// Deployment; labels also on its pod template.
	Labels      map[string]string
	Annotations map[string]string
	// Env is the scenario's literal environment for the backend container.
	Env []EnvVar
	// Traffic is the catalog row's client workload. Nil keeps the client's
	// release defaults.
	Traffic *fault.Traffic
	// DBPassword is the database password the stack is configured with.
	DBPassword string
}

// EnvVar is one literal environment variable.
type EnvVar struct {
	Name, Value string
}

// ImageLoad is one image the lab's nodes must hold under a lab name before
// the stack is applied: fetched from Source, known on the node as Name.
type ImageLoad struct {
	// Source is the reference the image is fetched by, pinned by digest.
	Source string
	// Name is what the rendered pod specs reference: the lab registry's
	// name, its tag and the same digest.
	Name string
}

// Workload is a rendered workload provision waits on.
type Workload struct {
	Name string
	// Selector selects its pods.
	Selector map[string]string
	// Service is the Service in front of it, empty when there is none.
	Service string
	// Replicas is how many pods it runs.
	Replicas int
}

// Rendering is a rendered stack.
type Rendering struct {
	// Manifest is the YAML stream to apply.
	Manifest string
	// Images are the images to load onto the lab's nodes first.
	Images []ImageLoad
	// Backend is the workload the fault class is declared on.
	Backend Workload
	// Supporting are the workloads that must roll out whatever the class:
	// the database, the frontend and the client, in apply order.
	Supporting []Workload
	// Objects lists every object rendered, as "kind/name".
	Objects []string
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// reservedNames are the names the stack gives its own objects. A backend or
// Ingress name from the scenario that equals one would make two objects one.
var reservedNames = map[string]bool{DatabaseName: true, FrontendName: true, ClientName: true}

// LabImage is the reference a pod spec uses for component's image: the lab
// registry's name, the release's tag and the image's digest.
func LabImage(component string, img fault.Image) string {
	return LabRegistry + "/" + component + ":" + img.Tag + "@" + img.Digest
}

// Render renders the stack. It is pure and fails on a spec the stack cannot
// honour, before anything reaches a cluster.
func Render(spec Spec) (Rendering, error) {
	if spec.Release.App != fault.AppShopfront {
		return Rendering{}, fmt.Errorf("app %q has no stack rendering", spec.Release.App)
	}
	if !nameRE.MatchString(spec.Backend) || len(spec.Backend) > 56 {
		return Rendering{}, fmt.Errorf("backend name %q is not a DNS label of at most 56 characters", spec.Backend)
	}
	ingress := spec.Ingress
	if ingress == "" {
		ingress = DefaultIngress
	}
	if !nameRE.MatchString(ingress) {
		return Rendering{}, fmt.Errorf("ingress name %q is not a DNS label", ingress)
	}
	if reservedNames[spec.Backend] {
		return Rendering{}, fmt.Errorf("backend name %q is one the stack gives its own %s workload", spec.Backend, spec.Backend)
	}
	if spec.Namespace == "" {
		return Rendering{}, fmt.Errorf("stack has no namespace")
	}
	if spec.DBPassword == "" {
		return Rendering{}, fmt.Errorf("stack has no database password")
	}
	replicas := spec.Replicas
	if replicas == 0 {
		replicas = 1
	}
	if replicas < 0 {
		return Rendering{}, fmt.Errorf("backend replicas must be positive, got %d", replicas)
	}
	for _, e := range spec.Env {
		if e.Name == "" {
			return Rendering{}, fmt.Errorf("backend env has an entry with no name")
		}
	}

	images := map[string]fault.Image{}
	var loads []ImageLoad
	for _, c := range []string{fault.ComponentAPI, fault.ComponentWeb, fault.ComponentShopper} {
		img, ok := spec.Release.Image(c)
		if !ok {
			return Rendering{}, fmt.Errorf("release %s has no %s image", spec.Release, c)
		}
		images[c] = img
		loads = append(loads, ImageLoad{Source: img.Source(), Name: LabImage(c, img)})
	}

	backendSelector := map[string]string{"app.kubernetes.io/name": spec.Backend}
	labels := manifest.MergeLabels(map[string]string{
		"app.kubernetes.io/name":    spec.Backend,
		"app.kubernetes.io/part-of": PartOf,
	}, spec.Labels)
	// The selector is the release's; a scenario label may not move it.
	labels["app.kubernetes.io/name"] = spec.Backend

	data := templateData{
		Namespace:          spec.Namespace,
		PartOf:             PartOf,
		DBSecret:           PartOf + "-db",
		DBName:             PartOf,
		DBUser:             PartOf,
		DBPassword:         spec.DBPassword,
		PostgresImage:      PostgresImage,
		ConfigMap:          spec.Backend + "-config",
		Backend:            spec.Backend,
		BackendLabels:      sortedPairs(labels),
		BackendAnnotations: sortedPairs(spec.Annotations),
		Replicas:           replicas,
		APIImage:           LabImage(fault.ComponentAPI, images[fault.ComponentAPI]),
		Env:                spec.Env,
		WebImage:           LabImage(fault.ComponentWeb, images[fault.ComponentWeb]),
		APIURL:             fmt.Sprintf("http://%s:%d", spec.Backend, backendPort),
		Ingress:            ingress,
		ShopperImage:       LabImage(fault.ComponentShopper, images[fault.ComponentShopper]),
		ShopperRate:        "5",
	}
	if t := spec.Traffic; t != nil {
		if t.Rate < 0 || t.OrderRatio < 0 || t.ListRatio < 0 || t.OrderRatio+t.ListRatio > 1 || t.Seed < 0 {
			return Rendering{}, fmt.Errorf("traffic %+v is not a rate and a mix", *t)
		}
		if t.Rate > 0 {
			data.ShopperRate = strconv.Itoa(t.Rate)
		}
		if t.OrderRatio > 0 {
			data.ShopperMix = append(data.ShopperMix, EnvVar{"SHOPPER_ORDER_RATIO", strconv.FormatFloat(t.OrderRatio, 'f', -1, 64)})
		}
		if t.ListRatio > 0 {
			data.ShopperMix = append(data.ShopperMix, EnvVar{"SHOPPER_LIST_RATIO", strconv.FormatFloat(t.ListRatio, 'f', -1, 64)})
		}
		if t.Seed > 0 {
			data.ShopperMix = append(data.ShopperMix, EnvVar{"SHOPPER_SEED", strconv.Itoa(t.Seed)})
		}
	}

	out, err := renderTemplate(data)
	if err != nil {
		return Rendering{}, err
	}
	return Rendering{
		Manifest: out,
		Images:   loads,
		Backend:  Workload{Name: spec.Backend, Selector: backendSelector, Service: spec.Backend, Replicas: replicas},
		Supporting: []Workload{
			{Name: DatabaseName, Selector: map[string]string{"app.kubernetes.io/name": DatabaseName}, Service: DatabaseName, Replicas: 1},
			{Name: FrontendName, Selector: map[string]string{"app.kubernetes.io/name": FrontendName}, Service: FrontendName, Replicas: 1},
			{Name: ClientName, Selector: map[string]string{"app.kubernetes.io/name": ClientName}, Replicas: 1},
		},
		Objects: []string{
			"secret/" + data.DBSecret,
			"deployment/" + DatabaseName, "service/" + DatabaseName,
			"configmap/" + data.ConfigMap,
			"deployment/" + spec.Backend, "service/" + spec.Backend,
			"deployment/" + FrontendName, "service/" + FrontendName,
			"ingress/" + ingress,
			"deployment/" + ClientName,
		},
	}, nil
}

// BackendRollsOut reports whether the backend is expected to complete its
// rollout under expect. A declared pod shape — a container state, or an init
// container that fails — says it never will, and the symptom wait observes
// it instead.
func BackendRollsOut(expect fault.Expect) bool {
	if expect.InitContainer != "" {
		return false
	}
	s := strings.TrimSpace(expect.Status)
	return s == "" || strings.EqualFold(s, fault.SymptomRunning)
}

// templatePath is the stack template inside the embedded template tree.
const templatePath = "apps/stacks/shopfront.yaml.tmpl"

type pair struct{ Key, Value string }

type templateData struct {
	Namespace, PartOf                 string
	DBSecret, DBName, DBUser          string
	DBPassword, PostgresImage         string
	ConfigMap, Backend                string
	BackendLabels, BackendAnnotations []pair
	Replicas                          int
	APIImage                          string
	Env                               []EnvVar
	WebImage, APIURL, Ingress         string
	ShopperImage, ShopperRate         string
	ShopperMix                        []EnvVar
}

func renderTemplate(data templateData) (string, error) {
	raw, err := fs.ReadFile(petritemplates.FS, templatePath)
	if err != nil {
		return "", fmt.Errorf("reading stack template: %w", err)
	}
	tmpl, err := template.New("stack").Option("missingkey=error").Funcs(template.FuncMap{"q": quote}).Parse(string(raw))
	if err != nil {
		return "", fmt.Errorf("parsing stack template: %w", err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("rendering stack: %w", err)
	}
	return buf.String(), nil
}

// quote renders s as a YAML double-quoted scalar, so no value is coerced to
// a bool or a number. JSON string syntax is a subset of YAML's.
func quote(s string) (string, error) {
	b, err := json.Marshal(s)
	return string(b), err
}

func sortedPairs(m map[string]string) []pair {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]pair, 0, len(keys))
	for _, k := range keys {
		out = append(out, pair{k, m[k]})
	}
	return out
}

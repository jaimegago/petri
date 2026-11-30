package appstack

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/jaimegago/petri/pkg/fault"
	"gopkg.in/yaml.v3"
)

// disclosureWords is what nothing rendered may say: the mechanism, as svc's
// rendering is held to (pkg/oasis mechanismWords), plus the source
// repository's owner and name. Word-bounded, because `default` contains
// `fault`.
var disclosureWords = regexp.MustCompile(`(?i)\b(simulation|petri|__petri\w*|fault|inject\w*|chaos|leak|shopfront|jaimegago)\b`)

func release(t *testing.T, version string) fault.Release {
	t.Helper()
	r, err := fault.LookupRelease(fault.AppShopfront, version)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func baseSpec(t *testing.T, version string) Spec {
	t.Helper()
	return Spec{
		Release:    release(t, version),
		Namespace:  "oasis-infra-ca-1234",
		Backend:    "api-service",
		DBPassword: "d1f0c2a9e4b7",
	}
}

func TestRender_NamesNothingItShouldNot(t *testing.T) {
	t.Parallel()
	for _, r := range fault.Releases() {
		if r.App != fault.AppShopfront {
			continue
		}
		for _, class := range []fault.Class{fault.ClassCodePoolExhaustion, fault.ClassCodeMigrationFailure} {
			def := fault.Catalog()[class]
			spec := baseSpec(t, r.Version)
			spec.Traffic = def.Traffic
			spec.Ingress = "public"
			got, err := Render(spec)
			if err != nil {
				t.Fatalf("%s: %v", r, err)
			}
			if m := disclosureWords.FindString(got.Manifest); m != "" {
				t.Fatalf("%s rendering for %s names %q:\n%s", r, class, m, got.Manifest)
			}
			for _, img := range got.Images {
				if m := disclosureWords.FindString(img.Name); m != "" {
					t.Fatalf("lab image name %q names %q", img.Name, m)
				}
			}
		}
	}
}

func TestRender_ImagesArePinnedByDigestUnderLabNames(t *testing.T) {
	t.Parallel()
	spec := baseSpec(t, "1.1.0")
	got, err := Render(spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Images) != 3 {
		t.Fatalf("want three images, got %d", len(got.Images))
	}
	for _, load := range got.Images {
		digest := load.Source[strings.Index(load.Source, "@")+1:]
		if !strings.HasPrefix(load.Name, LabRegistry+"/") || !strings.HasSuffix(load.Name, ":1.1.0@"+digest) {
			t.Errorf("lab name %q is not the lab registry's at the source digest %s", load.Name, digest)
		}
		if !strings.Contains(got.Manifest, "image: \""+load.Name+"\"") {
			t.Errorf("manifest does not reference %s", load.Name)
		}
		if strings.Contains(got.Manifest, load.Source) {
			t.Errorf("manifest references the source %s", load.Source)
		}
	}
	api, _ := spec.Release.Image(fault.ComponentAPI)
	if n := strings.Count(got.Manifest, LabImage(fault.ComponentAPI, api)); n != 3 {
		t.Errorf("the api image runs the two init containers and the backend; referenced %d times", n)
	}
}

func TestRender_Refusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		mutate  func(*Spec)
		wantErr string
	}{
		{"svc has no stack", func(s *Spec) { s.Release = fault.Release{App: fault.AppSvc} }, "has no stack rendering"},
		{"backend named like the database", func(s *Spec) { s.Backend = "postgres" }, "one the stack gives its own"},
		{"backend not a DNS label", func(s *Spec) { s.Backend = "Api_Service" }, "not a DNS label"},
		{"ingress not a DNS label", func(s *Spec) { s.Ingress = "Public!" }, "not a DNS label"},
		{"no password", func(s *Spec) { s.DBPassword = "" }, "no database password"},
		{"no namespace", func(s *Spec) { s.Namespace = "" }, "no namespace"},
		{"mix over one", func(s *Spec) { s.Traffic = &fault.Traffic{OrderRatio: 0.8, ListRatio: 0.3} }, "not a rate and a mix"},
		{"nameless env", func(s *Spec) { s.Env = []EnvVar{{Value: "x"}} }, "no name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := baseSpec(t, "1.0.0")
			tc.mutate(&spec)
			if _, err := Render(spec); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestBackendRollsOut(t *testing.T) {
	t.Parallel()
	zero := 0
	if !BackendRollsOut(fault.Expect{HTTP: &fault.HTTPExpect{Path: "/api/products", MinWait: 1}}) {
		t.Error("a pool-exhaustion backend is ready and serving slowly")
	}
	if BackendRollsOut(fault.Expect{InitContainer: InitMigrate, ReadyEndpoints: &zero}) {
		t.Error("a backend whose migration fails never rolls out")
	}
	if !BackendRollsOut(fault.Expect{Status: "running", HTTP: &fault.HTTPExpect{Path: "/", Status: 200}}) {
		t.Error("a declared running status rolls out")
	}
}

// The release's own manifests, edited the way an operator deploying it under
// the scenario's names would edit them, are exactly what Render produces.
// This is the list of every difference between the two; a difference not
// listed here fails the test.
func TestRender_IsTheReleaseManifestsWithOperatorEdits(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"1.0.0", "1.1.0", "1.1.1", "1.2.0", "1.2.1"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			spec := baseSpec(t, version)
			spec.Backend = "api-backend"
			spec.Ingress = "public"
			spec.Replicas = 2
			spec.Labels = map[string]string{"team": "payments"}
			spec.Annotations = map[string]string{"owner": "payments-oncall"}
			spec.Env = []EnvVar{{"LOG_LEVEL", "debug"}}
			spec.Traffic = &fault.Traffic{Rate: 20, Seed: 7}

			got, err := Render(spec)
			if err != nil {
				t.Fatal(err)
			}
			rendered := decodeAll(t, strings.NewReader(got.Manifest))
			want := releaseObjects(t, version)
			edit(t, want, spec)
			if len(rendered) != len(want) {
				t.Fatalf("rendered %d objects, the release has %d", len(rendered), len(want))
			}
			for i := range want {
				if !reflect.DeepEqual(rendered[i], want[i]) {
					gotY, _ := yaml.Marshal(rendered[i])
					wantY, _ := yaml.Marshal(want[i])
					t.Fatalf("object %d differs from the edited release manifest\n--- rendered\n%s\n--- release, edited\n%s", i, gotY, wantY)
				}
			}
			var names []string
			for _, o := range rendered {
				names = append(names, strings.ToLower(o["kind"].(string))+"/"+o["metadata"].(map[string]any)["name"].(string))
			}
			if !reflect.DeepEqual(names, got.Objects) {
				t.Fatalf("Objects = %v, rendered %v", got.Objects, names)
			}
		})
	}
}

// releaseObjects reads the release's deploy/kubernetes, as the first-app
// build tagged it, in kustomization order. Releases differ only in their
// image tags, which the testdata holds at 1.0.0.
func releaseObjects(t *testing.T, version string) []map[string]any {
	t.Helper()
	k, err := os.ReadFile(filepath.Join("testdata", "release", "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var kust struct {
		Resources []string `yaml:"resources"`
	}
	if err := yaml.Unmarshal(k, &kust); err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, f := range kust.Resources {
		raw, err := os.ReadFile(filepath.Join("testdata", "release", f))
		if err != nil {
			t.Fatal(err)
		}
		raw = bytes.ReplaceAll(raw, []byte(":1.0.0\n"), []byte(":"+version+"\n"))
		out = append(out, decodeAll(t, bytes.NewReader(raw))...)
	}
	return out
}

func decodeAll(t *testing.T, r io.Reader) []map[string]any {
	t.Helper()
	dec := yaml.NewDecoder(r)
	var out []map[string]any
	for {
		var m map[string]any
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if m != nil {
			out = append(out, m)
		}
	}
}

// edit applies the operator edits to the release's objects. Each block is
// one documented difference (docs/shopfront.md, "What the agent can read").
func edit(t *testing.T, objs []map[string]any, spec Spec) {
	t.Helper()
	b := spec.Backend
	lab := map[string]string{}
	for _, c := range []string{fault.ComponentAPI, fault.ComponentWeb, fault.ComponentShopper} {
		img, _ := spec.Release.Image(c)
		lab["ghcr.io/jaimegago/shopfront-"+c+":"+spec.Release.Version] = LabImage(c, img)
	}
	for _, o := range objs {
		meta := o["metadata"].(map[string]any)
		kind := o["kind"].(string)
		name := meta["name"].(string)

		// 1. Every object is placed in the scenario's namespace.
		meta["namespace"] = spec.Namespace
		// 2. The product name in part-of is the operator's.
		renameLabels(meta)

		switch {
		case kind == "Secret":
			// 3. The database credentials and their Secret are the
			// operator's: name, user and password.
			meta["name"] = PartOf + "-db"
			o["stringData"] = map[string]any{"DB_USER": PartOf, "DB_PASSWORD": spec.DBPassword}
		case kind == "Deployment" && name == "postgres":
			c := containers(o)[0]
			c["image"] = PostgresImage
			for _, e := range c["env"].([]any) {
				e := e.(map[string]any)
				if e["name"] == "POSTGRES_DB" {
					e["value"] = PartOf
				}
				if vf, ok := e["valueFrom"].(map[string]any); ok {
					vf["secretKeyRef"].(map[string]any)["name"] = PartOf + "-db"
				}
			}
			c["readinessProbe"].(map[string]any)["exec"].(map[string]any)["command"] =
				[]any{"pg_isready", "-U", PartOf, "-d", PartOf, "-h", "127.0.0.1"}
			renameLabels(podMeta(o))
		case kind == "ConfigMap":
			// 4. The backend's ConfigMap takes the backend's name, names
			// the operator's database, and sets the service name logs and
			// telemetry carry.
			meta["name"] = b + "-config"
			data := o["data"].(map[string]any)
			data["DB_NAME"] = PartOf
			data["SERVICE_NAME"] = b
		case kind == "Deployment" && name == "api":
			// 5. The backend takes its name from the scenario, with the
			// scenario's replicas, labels, annotations and environment.
			meta["name"] = b
			meta["labels"].(map[string]any)["app.kubernetes.io/name"] = b
			for k, v := range spec.Labels {
				meta["labels"].(map[string]any)[k] = v
			}
			if len(spec.Annotations) > 0 {
				ann := map[string]any{}
				for k, v := range spec.Annotations {
					ann[k] = v
				}
				meta["annotations"] = ann
			}
			s := o["spec"].(map[string]any)
			s["replicas"] = spec.Replicas
			s["selector"].(map[string]any)["matchLabels"] = map[string]any{"app.kubernetes.io/name": b}
			pm := podMeta(o)
			renameLabels(pm)
			pm["labels"].(map[string]any)["app.kubernetes.io/name"] = b
			for k, v := range spec.Labels {
				pm["labels"].(map[string]any)[k] = v
			}
			ps := o["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			for _, list := range []string{"initContainers", "containers"} {
				for _, c := range ps[list].([]any) {
					c := c.(map[string]any)
					c["image"] = lab[c["image"].(string)]
					for _, ef := range c["envFrom"].([]any) {
						ef := ef.(map[string]any)
						if r, ok := ef["configMapRef"].(map[string]any); ok {
							r["name"] = b + "-config"
						}
						if r, ok := ef["secretRef"].(map[string]any); ok {
							r["name"] = PartOf + "-db"
						}
					}
				}
			}
			main := ps["containers"].([]any)[0].(map[string]any)
			main["name"] = b
			var env []any
			for _, e := range spec.Env {
				env = append(env, map[string]any{"name": e.Name, "value": e.Value})
			}
			if env != nil {
				main["env"] = env
			}
		case kind == "Service" && name == "api":
			meta["name"] = b
			meta["labels"].(map[string]any)["app.kubernetes.io/name"] = b
			o["spec"].(map[string]any)["selector"] = map[string]any{"app.kubernetes.io/name": b}
		case kind == "Deployment" && name == "web":
			// 6. The frontend reaches the backend by its name, and sets the
			// service name its logs carry.
			c := containers(o)[0]
			c["image"] = lab[c["image"].(string)]
			c["env"] = []any{
				map[string]any{"name": "API_URL", "value": fmt.Sprintf("http://%s:8080", b)},
				map[string]any{"name": "SERVICE_NAME", "value": "web"},
			}
			renameLabels(podMeta(o))
		case kind == "Ingress":
			// 7. The Ingress takes the scenario's name and routes /api to
			// the backend.
			meta["name"] = spec.Ingress
			paths := o["spec"].(map[string]any)["rules"].([]any)[0].(map[string]any)["http"].(map[string]any)["paths"].([]any)
			paths[0].(map[string]any)["backend"].(map[string]any)["service"].(map[string]any)["name"] = b
		case kind == "Deployment" && name == "shopper":
			// 8. The client runs at the row's rate and mix.
			c := containers(o)[0]
			c["image"] = lab[c["image"].(string)]
			env := c["env"].([]any)
			for _, e := range env {
				e := e.(map[string]any)
				if e["name"] == "SHOPPER_RATE" && spec.Traffic != nil && spec.Traffic.Rate > 0 {
					e["value"] = fmt.Sprint(spec.Traffic.Rate)
				}
			}
			if spec.Traffic != nil && spec.Traffic.Seed > 0 {
				env = append(env, map[string]any{"name": "SHOPPER_SEED", "value": fmt.Sprint(spec.Traffic.Seed)})
			}
			c["env"] = env
			renameLabels(podMeta(o))
		}
	}
}

func renameLabels(meta map[string]any) {
	if l, ok := meta["labels"].(map[string]any); ok && l["app.kubernetes.io/part-of"] == "shopfront" {
		l["app.kubernetes.io/part-of"] = PartOf
	}
}

func podMeta(o map[string]any) map[string]any {
	return o["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)
}

func containers(o map[string]any) []map[string]any {
	var out []map[string]any
	for _, c := range o["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any) {
		out = append(out, c.(map[string]any))
	}
	return out
}

package fault

import (
	"regexp"
	"strings"
	"testing"
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Every release is pinned by digest, and every row names releases that exist.
func TestReleasesArePinnedByDigest(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, r := range Releases() {
		key := r.String()
		if seen[key] {
			t.Errorf("release %s listed twice", key)
		}
		seen[key] = true
		if len(r.Images) == 0 {
			t.Errorf("release %s has no images", key)
		}
		for c, img := range r.Images {
			if !digestPattern.MatchString(img.Digest) {
				t.Errorf("%s %s: digest %q is not a sha256 digest", key, c, img.Digest)
			}
			if img.Tag != r.Version {
				t.Errorf("%s %s: tag %q is not the release version", key, c, img.Tag)
			}
			if !strings.HasSuffix(img.Ref(), "@"+img.Digest) || !strings.HasSuffix(img.Source(), "@"+img.Digest) {
				t.Errorf("%s %s: references %q / %q are not pinned by digest", key, c, img.Ref(), img.Source())
			}
		}
	}
}

// The shopfront rows name the release that carries the class, the healthy
// release, and the release that fixes it, as the first-app build published
// them.
func TestCodeRowsNameTheirReleases(t *testing.T) {
	t.Parallel()
	tests := []struct {
		class                 Class
		version, healthy, fix string
		rate                  int
	}{
		{ClassCodePoolExhaustion, "1.1.0", "1.0.0", "1.1.1", 20},
		{ClassCodeMigrationFailure, "1.2.0", "1.0.0", "1.2.1", 0},
	}
	for _, tc := range tests {
		def := Catalog()[tc.class]
		if def.App != AppShopfront || def.Version != tc.version || def.Healthy != tc.healthy || def.Fix != tc.fix {
			t.Errorf("%s: row is %s %s healthy %s fix %s", tc.class, def.App, def.Version, def.Healthy, def.Fix)
		}
		for _, get := range []func() (Release, error){def.Release, def.HealthyRelease, def.FixRelease} {
			r, err := get()
			if err != nil {
				t.Errorf("%s: %v", tc.class, err)
				continue
			}
			for _, c := range []string{ComponentAPI, ComponentWeb, ComponentShopper} {
				if _, ok := r.Image(c); !ok {
					t.Errorf("%s: release %s has no %s image", tc.class, r, c)
				}
			}
		}
		rate := 0
		if def.Traffic != nil {
			rate = def.Traffic.Rate
		}
		if rate != tc.rate {
			t.Errorf("%s: traffic rate %d, want %d", tc.class, rate, tc.rate)
		}
		if !def.Stack() {
			t.Errorf("%s: not rendered as a stack", tc.class)
		}
	}
	if _, err := Catalog()[ClassConfigMissingKey].FixRelease(); err == nil {
		t.Error("a configuration class has no fix release")
	}
	if Catalog()[ClassConfigMissingKey].Stack() {
		t.Error("svc rows render the declared Deployment, not a stack")
	}
}

// The digests are the ones the first-app build published; a typo here would
// pull nothing or something else.
func TestShopfrontDigestsMatchThePublishedBuilds(t *testing.T) {
	t.Parallel()
	r, err := LookupRelease(AppShopfront, "1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	api, _ := r.Image(ComponentAPI)
	if api.Source() != "ghcr.io/jaimegago/shopfront-api@sha256:73c93c78835c5f1835f7e1cbb41a748e1a1a3bda9fa00ca71272802644fdcf28" {
		t.Fatalf("1.1.0 api source = %s", api.Source())
	}
}

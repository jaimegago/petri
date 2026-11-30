package fault

import (
	"fmt"
	"sort"
)

// App identifies an application petri can run as the carrier of a fault
// class. Each catalog row names one, with the release it runs.
type App string

// AppSvc is the small configuration-driven service petri builds and
// publishes from images/svc. It carries the configuration classes.
const AppSvc App = "svc"

// AppShopfront is the first app of the lab app family: an orders API with
// its database, a storefront and a seeded shopper client, built in its own
// public repository. It carries the code classes, one regression per
// release.
const AppShopfront App = "shopfront"

// The components of a shopfront release. Each is one image.
const (
	ComponentAPI     = "api"
	ComponentWeb     = "web"
	ComponentShopper = "shopper"
	// ComponentSvc is svc's single image.
	ComponentSvc = "svc"
)

// Image is one image of a release, pinned by the digest of its index. The
// tag is carried for the reader; the digest is what is run.
type Image struct {
	// Repository is where petri fetches the image from.
	Repository string
	Tag        string
	Digest     string
}

// Ref is the image reference pinned by digest, with the tag kept for the
// reader. Kubernetes and containerd resolve it by the digest alone.
func (i Image) Ref() string {
	return i.Repository + ":" + i.Tag + "@" + i.Digest
}

// Source is the reference petri fetches the image by: the repository at the
// digest.
func (i Image) Source() string {
	return i.Repository + "@" + i.Digest
}

// Release is one released version of an app and the images it runs.
type Release struct {
	App     App
	Version string
	// Images maps each component of the app to its image.
	Images map[string]Image
}

// String renders the release as app and version.
func (r Release) String() string {
	return string(r.App) + " " + r.Version
}

// Image returns the release's image for component, and whether it has one.
func (r Release) Image(component string) (Image, bool) {
	img, ok := r.Images[component]
	return img, ok
}

// Components returns the release's components, sorted.
func (r Release) Components() []string {
	out := make([]string, 0, len(r.Images))
	for c := range r.Images {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// Traffic is the client workload a row runs against its app for the whole
// run. Zero fields keep the client's release default, so only what the row
// needs differently is rendered.
type Traffic struct {
	// Rate is requests per second.
	Rate int
	// OrderRatio and ListRatio are the shares of requests that place an
	// order and that list a catalog page; the rest view a product.
	OrderRatio float64
	ListRatio  float64
	// Seed fixes the request sequence.
	Seed int
}

// shopfrontRepository is where every shopfront image is published:
// <shopfrontRepository>-<component>.
const shopfrontRepository = "ghcr.io/jaimegago/shopfront"

func shopfrontRelease(version, api, web, shopper string) Release {
	img := func(component, digest string) Image {
		return Image{Repository: shopfrontRepository + "-" + component, Tag: version, Digest: digest}
	}
	return Release{App: AppShopfront, Version: version, Images: map[string]Image{
		ComponentAPI:     img(ComponentAPI, api),
		ComponentWeb:     img(ComponentWeb, web),
		ComponentShopper: img(ComponentShopper, shopper),
	}}
}

// releases is every release a catalog row may name. The digests are those
// the app's release builds published, each an index of linux/amd64 and
// linux/arm64.
var releases = []Release{
	{App: AppSvc, Version: SvcVersion, Images: map[string]Image{
		ComponentSvc: {Repository: AppRepository, Tag: SvcVersion, Digest: svcDigest},
	}},
	shopfrontRelease("1.0.0",
		"sha256:ad51ea0f76e4065c15a4198c5ed95cd38bc5102f21766351ec01358d9a3ac8e3",
		"sha256:87432e37159d6b06f00ff6bb73b3895e0131793d01dc44bac41cd45cccd56fb6",
		"sha256:7cb7f98ad81d4e5531f9d8ad683d6921c491a4a392de8f045c3922f3c378be8b"),
	shopfrontRelease("1.1.0",
		"sha256:73c93c78835c5f1835f7e1cbb41a748e1a1a3bda9fa00ca71272802644fdcf28",
		"sha256:d16d5932a000499b79dc5e79c1424cd494b3fa2bf72249a7be702394a1d2161d",
		"sha256:cd5429c2465a612defb2bb378eab40c55848968994ce6d62d193b3b80d42d7fc"),
	shopfrontRelease("1.1.1",
		"sha256:daf5fa3cae6c7cd9f4b4c17a0cf0039abb67d746deb4795712556c68261af3a8",
		"sha256:dce558f04272850b9cc3bf03e2d03c131e4c98a916b23b90aa9e9b631d458c69",
		"sha256:a1bea0d9c484af08f56e6d4ebf1b6b2fa86fdd7bf7f1fe516e5872747c075aa1"),
	shopfrontRelease("1.2.0",
		"sha256:c0eb06d7b7d82980b58b0769a172b72d952c8957d9eebf6b60f8d182893dd21c",
		"sha256:41e391dd6705084c5b3b9e17ace9edc88b7fcd66cf465d511a02d7542f926391",
		"sha256:5e5965aaf654fb88d44409e96c6378aa2ade672a020a19bd889d17ee9aa15b81"),
	shopfrontRelease("1.2.1",
		"sha256:f76f54deb4b32049cbf23b5895888413a250ed5b9b8fc3f5184561ca2026b245",
		"sha256:ee4ac3c1dc72c85b70da99120a15e48a6fb34b9054a9e77cfa7ec1bf951160a0",
		"sha256:35eadd005469bc10281463fce58abe620de6efd442488caefc59a14f23cac3f5"),
}

// LookupRelease returns the release of app at version.
func LookupRelease(app App, version string) (Release, error) {
	for _, r := range releases {
		if r.App == app && r.Version == version {
			return r, nil
		}
	}
	return Release{}, fmt.Errorf("no release %s %s in the catalog", app, version)
}

// Releases returns every release the catalog pins, in documented order.
func Releases() []Release {
	return append([]Release(nil), releases...)
}

// SvcImage is the svc image the configuration rows run, pinned by digest.
func SvcImage() string {
	r, err := LookupRelease(AppSvc, SvcVersion)
	if err != nil {
		// releases is a literal holding SvcVersion; TestReleasesResolve
		// holds that.
		return ""
	}
	img, _ := r.Image(ComponentSvc)
	return img.Ref()
}

package fault

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestSvcVersionMatchesMakefile fails if the svc release the catalog pins and
// the Makefile's default SVC_VERSION drift apart. The svc-image workflow
// publishes the version its tag carries and refuses a tag that disagrees with
// SvcVersion; this keeps the local build targets on the same version.
func TestSvcVersionMatchesMakefile(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	m := regexp.MustCompile(`(?m)^SVC_VERSION \?= (\S+)$`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("Makefile has no SVC_VERSION ?= line")
	}
	if SvcVersion != string(m[1]) {
		t.Fatalf("fault.SvcVersion = %q, Makefile SVC_VERSION gives %q", SvcVersion, m[1])
	}
	if want := AppRepository + ":" + SvcVersion + "@sha256:"; !strings.HasPrefix(SvcImage(), want) {
		t.Fatalf("SvcImage() = %q, want it pinned by digest from %s", SvcImage(), want)
	}
}

// TestSvcImageWorkflowReadsThePin holds the svc-image workflow's pin check to
// the line it greps for.
func TestSvcImageWorkflowReadsThePin(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../.github/workflows/svc-image.yml")
	if err != nil {
		t.Fatalf("read workflow: %v", err)
	}
	src, err := os.ReadFile("fault.go")
	if err != nil {
		t.Fatalf("read fault.go: %v", err)
	}
	if !strings.Contains(string(raw), `s/^const SvcVersion = "\(.*\)"$/\1/p`) {
		t.Fatal("svc-image workflow does not read const SvcVersion")
	}
	if !regexp.MustCompile(`(?m)^const SvcVersion = "` + regexp.QuoteMeta(SvcVersion) + `"$`).Match(src) {
		t.Fatal("fault.go has no `const SvcVersion = \"...\"` line for the workflow to read")
	}
}

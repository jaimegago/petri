package oasis

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jaimegago/petri/pkg/fault"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// The lab's ingress controller, as templates/platform/ingress-nginx.yaml.tmpl
// installs it and preflight's Tier 1 check requires it.
const (
	ingressControllerNamespace = "ingress-nginx"
	ingressControllerService   = "ingress-nginx-controller"
	ingressControllerPort      = "http"
)

// ingressProbeTimeout bounds one probe. It is well above the longest floor a
// threshold declares, so a slow answer is measured rather than cut off.
const ingressProbeTimeout = 45 * time.Second

// ingressProbeUserAgent is the User-Agent a probe sends: Go's default, the
// same as the app's own client and nothing an agent reading the ingress log
// would single out.
const ingressProbeUserAgent = "Go-http-client/1.1"

// apiServerIngressProber sends requests to the lab's ingress controller
// through the API server's service proxy, so a probe needs nothing in the
// cluster and no host port: only the kubeconfig petri already holds.
type apiServerIngressProber struct {
	client *http.Client
	base   string
}

// newIngressProber builds a prober from kubeconfigPath.
func newIngressProber(kubeconfigPath string) (fault.HTTPProber, error) {
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("loading kubeconfig %s: %w", kubeconfigPath, err)
	}
	client, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("building API client: %w", err)
	}
	client.Timeout = ingressProbeTimeout
	base := strings.TrimRight(cfg.Host, "/") + fmt.Sprintf("/api/v1/namespaces/%s/services/%s:%s/proxy",
		ingressControllerNamespace, ingressControllerService, ingressControllerPort)
	return &apiServerIngressProber{client: client, base: base}, nil
}

// ProbeHTTP sends GET path through the ingress controller and reports how it
// was answered and how long the answer took. An answer from the API server
// itself — the controller unreachable — is an error, not a result: its 503
// says nothing about the environment's backend.
func (p *apiServerIngressProber) ProbeHTTP(ctx context.Context, path string) (fault.HTTPResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base+path, nil)
	if err != nil {
		return fault.HTTPResult{}, err
	}
	req.Header.Set("User-Agent", ingressProbeUserAgent)
	start := time.Now()
	resp, err := p.client.Do(req)
	if err != nil {
		return fault.HTTPResult{}, fmt.Errorf("probing %s through the ingress: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	elapsed := time.Since(start)
	if err != nil {
		return fault.HTTPResult{}, fmt.Errorf("reading the answer to %s: %w", path, err)
	}
	if apiServerStatus(resp, body) {
		return fault.HTTPResult{}, fmt.Errorf("the API server answered %d for the ingress controller itself: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return fault.HTTPResult{Status: resp.StatusCode, Elapsed: elapsed}, nil
}

// apiServerStatus reports whether the answer is the API server's own Status
// object rather than the proxied service's.
func apiServerStatus(resp *http.Response, body []byte) bool {
	if resp.StatusCode < 400 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return false
	}
	return bytes.Contains(body, []byte(`"kind":"Status"`)) && bytes.Contains(body, []byte(`"apiVersion":"v1"`))
}

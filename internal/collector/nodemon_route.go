package collector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// nodemonRoute is how zxporter reaches one node's nodemon pod.
//
// The direct route is an HTTP call to the pod IP. Some clusters block it from
// every node but zxporter's own (VPC CNI network policies in strict mode, pod
// security groups), so the client falls back to the API server's pods/proxy
// subresource, which the API server forwards from the control plane. A node
// counts as failed, and goes to the kubelet fallback, only when both routes
// fail.
type nodemonRoute string

const (
	nodemonRouteDirect nodemonRoute = "direct"
	nodemonRouteProxy  nodemonRoute = "proxy"

	// nodemonDirectReprobeInterval is how long a node stays on the proxy before
	// the direct route is probed again, so a fixed network moves back to the
	// cheaper direct calls.
	nodemonDirectReprobeInterval = 5 * time.Minute

	// nodemonUnreachableBackoff is how long a node whose every route timed out
	// is skipped. Each timed-out route costs a full request timeout, so
	// without it a node that neither route reaches would cost two timeouts
	// on every sweep: twice what it cost before the proxy route existed.
	nodemonUnreachableBackoff = 5 * time.Minute

	// nodemonHealthPath is the cheap endpoint the direct re-probe calls.
	// Every nodemon registers it (internal/nodemon/server.go).
	nodemonHealthPath = "/healthz"
)

// nodemonEndpoint is one route to one nodemon pod: requests go to
// baseURL+path through client.
type nodemonEndpoint struct {
	route   nodemonRoute
	baseURL string
	client  *http.Client
}

// nodemonTarget is one node's nodemon pod, as discovery last saw it.
type nodemonTarget struct {
	nodeName string
	podIP    string
	podName  string
}

// nodemonRouteError reports that a route did not reach nodemon at all: no HTTP
// answer (refused, reset, timed out) or, over the proxy, an error the API
// server produced itself. Any other error came from nodemon, so another route
// would get the same answer and is not tried.
type nodemonRouteError struct {
	route nodemonRoute
	err   error
}

func (e *nodemonRouteError) Error() string {
	return fmt.Sprintf("nodemon unreachable over the %s route: %v", e.route, e.err)
}

func (e *nodemonRouteError) Unwrap() error { return e.err }

// nodemonProxy builds API-server pods/proxy URLs for nodemon pods.
type nodemonProxy struct {
	client  *http.Client
	baseURL func(podName string, port int) string
}

// newNodemonProxy returns nil when k8sClient carries no REST client to proxy
// through (nil client, fake clientset), which leaves only the direct route.
// The proxy client keeps the API-server credentials of the REST client's
// transport, bounded by the same per-request timeout as direct calls.
func newNodemonProxy(k8sClient kubernetes.Interface, namespace string, timeout time.Duration) *nodemonProxy {
	if k8sClient == nil {
		return nil
	}
	rc, ok := k8sClient.CoreV1().RESTClient().(*rest.RESTClient)
	if !ok || rc == nil || rc.Client == nil {
		return nil
	}
	return &nodemonProxy{
		client: &http.Client{Transport: rc.Client.Transport, Timeout: timeout},
		baseURL: func(podName string, port int) string {
			return rc.Get().
				Namespace(namespace).
				Resource("pods").
				Name(fmt.Sprintf("%s:%d", podName, port)).
				SubResource("proxy").
				URL().String()
		},
	}
}

// nodemonRouteState is the remembered route for one node.
type nodemonRouteState struct {
	useProxy bool
	// lastDirectProbe is when the direct route was last tried for a node on
	// the proxy, inline or by the background re-probe.
	lastDirectProbe time.Time
	// unreachableUntil, when in the future, skips the node: every route timed
	// out for the pod named unreachablePod. A different pod (a restarted
	// nodemon) is tried at once.
	unreachableUntil time.Time
	unreachablePod   string
}

// errNodemonUnreachableBackoff marks a node skipped because every route to
// its nodemon pod timed out within nodemonUnreachableBackoff.
var errNodemonUnreachableBackoff = errors.New("every route to nodemon timed out recently; skipping until the backoff ends")

func (t nodemonTarget) podKey() string { return t.podName + "/" + t.podIP }

// nodemonRoutes remembers, per node, which route last worked.
type nodemonRoutes struct {
	mu     sync.Mutex
	byNode map[string]*nodemonRouteState
	// now is the clock; tests replace it.
	now func() time.Time
}

func (r *nodemonRoutes) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// plan reports whether node should try the proxy first, and whether a direct
// re-probe is due. A due re-probe is claimed here (its time stamped), so
// concurrent callers never start two.
func (r *nodemonRoutes) plan(node string) (proxyFirst, probeDirect bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.byNode[node]
	if state == nil || !state.useProxy {
		return false, false
	}
	now := r.clock()
	if now.Sub(state.lastDirectProbe) >= nodemonDirectReprobeInterval {
		state.lastDirectProbe = now
		return true, true
	}
	return true, false
}

// skipped reports whether target is inside its unreachable backoff.
func (r *nodemonRoutes) skipped(target nodemonTarget) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.byNode[target.nodeName]
	return state != nil && state.unreachablePod == target.podKey() &&
		r.clock().Before(state.unreachableUntil)
}

// recordUnreachable starts the unreachable backoff for target.
func (r *nodemonRoutes) recordUnreachable(target nodemonTarget) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byNode == nil {
		r.byNode = make(map[string]*nodemonRouteState)
	}
	state := r.byNode[target.nodeName]
	if state == nil {
		state = &nodemonRouteState{}
		r.byNode[target.nodeName] = state
	}
	state.unreachableUntil = r.clock().Add(nodemonUnreachableBackoff)
	state.unreachablePod = target.podKey()
}

// record stores the route that just served node. directTried says whether the
// direct route failed on the way: only that moves a node onto the proxy, and it
// restarts the re-probe wait. A proxy success without it changes nothing, so a
// sweep that finishes on the proxy cannot undo a background probe that has just
// moved the node back to direct. It reports whether the node changed route.
func (r *nodemonRoutes) record(node string, route nodemonRoute, directTried bool) bool {
	if route == nodemonRouteProxy && !directTried {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byNode == nil {
		r.byNode = make(map[string]*nodemonRouteState)
	}
	state := r.byNode[node]
	if state == nil {
		state = &nodemonRouteState{}
		r.byNode[node] = state
	}
	state.unreachableUntil = time.Time{}
	useProxy := route == nodemonRouteProxy
	changed := state.useProxy != useProxy
	state.useProxy = useProxy
	if useProxy {
		state.lastDirectProbe = r.clock()
	}
	return changed
}

// directEndpoint is the pod-IP route to a nodemon pod.
func (c *NodemonClient) directEndpoint(podIP string) nodemonEndpoint {
	return nodemonEndpoint{
		route:   nodemonRouteDirect,
		baseURL: fmt.Sprintf("http://%s:%d", podIP, c.port),
		client:  c.httpClient,
	}
}

// endpoints lists the routes to try for target, in order. The proxy needs the
// pod's name, so a target without one (or a client without a REST client) has
// only the direct route.
func (c *NodemonClient) endpoints(target nodemonTarget) []nodemonEndpoint {
	direct := c.directEndpoint(target.podIP)
	if c.proxy == nil || target.podName == "" {
		return []nodemonEndpoint{direct}
	}
	proxy := nodemonEndpoint{
		route:   nodemonRouteProxy,
		baseURL: c.proxy.baseURL(target.podName, c.port),
		client:  c.proxy.client,
	}
	proxyFirst, probeDirect := c.routes.plan(target.nodeName)
	if !proxyFirst {
		return []nodemonEndpoint{direct, proxy}
	}
	if probeDirect {
		c.probeDirectInBackground(target.nodeName, direct)
	}
	return []nodemonEndpoint{proxy, direct}
}

// probeDirectInBackground checks whether the direct route to a proxied node
// works again, off the collection path: on a blocked network the probe waits
// out the full request timeout, which a sweep should not pay. Any HTTP answer
// proves the route, so the node moves back to direct.
func (c *NodemonClient) probeDirectInBackground(node string, direct nodemonEndpoint) {
	go func() {
		// The client's own timeout may be unset; never let a probe hang.
		ctx, cancel := context.WithTimeout(context.Background(), defaultNodemonRequestTimeout)
		defer cancel()
		resp, err := c.get(ctx, direct, nodemonHealthPath)
		if err != nil {
			c.log.V(1).Info("Direct route to nodemon still unreachable; staying on the API-server proxy",
				"node", node, "error", err)
			return
		}
		drainAndClose(resp)
		if c.routes.record(node, nodemonRouteDirect, true) {
			c.log.Info("Direct route to nodemon works again; leaving the API-server proxy", "node", node)
		}
	}()
}

// get issues one GET to path over ep. A failure to reach nodemon at all comes
// back as a *nodemonRouteError; any HTTP answer from nodemon is returned for
// the caller to interpret, whatever its status.
func (c *NodemonClient) get(ctx context.Context, ep nodemonEndpoint, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	resp, err := ep.client.Do(req)
	if err != nil {
		return nil, &nodemonRouteError{route: ep.route, err: err}
	}
	if ep.route == nodemonRouteProxy && proxyRefused(resp.StatusCode) {
		drainAndClose(resp)
		return nil, &nodemonRouteError{
			route: ep.route,
			err:   fmt.Errorf("API server returned status %d", resp.StatusCode),
		}
	}
	return resp, nil
}

// proxyRefused reports whether a status over the pods/proxy route came from
// the API server rather than nodemon: missing RBAC (401/403) or a failure to
// forward to the pod (500/502/504). nodemon answers 200, 404 and 503 itself,
// which the callers interpret.
func proxyRefused(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden,
		http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func drainAndClose(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// fetchFromNode runs fetch against target over each route in turn and returns
// the first result that is not a route failure. Only when every route fails to
// reach nodemon does it return the joined route errors; when every one of two
// or more routes timed out, the node is skipped for nodemonUnreachableBackoff. A result that came
// back with an error from nodemon itself is returned as is, value included
// (some fetches return usable sections alongside an error).
func fetchFromNode[T any](
	ctx context.Context,
	c *NodemonClient,
	target nodemonTarget,
	fetch func(ctx context.Context, ep nodemonEndpoint) (T, error),
) (T, nodemonRoute, error) {
	var zero T
	if c.routes.skipped(target) {
		return zero, "", errNodemonUnreachableBackoff
	}
	var routeErrs []error
	directTried := false
	endpoints := c.endpoints(target)
	for i, ep := range endpoints {
		if i > 0 && ctx.Err() != nil {
			break
		}
		if ep.route == nodemonRouteDirect {
			directTried = true
		}
		value, err := fetch(ctx, ep)
		var routeErr *nodemonRouteError
		if err != nil && errors.As(err, &routeErr) {
			routeErrs = append(routeErrs, err)
			continue
		}
		if c.routes.record(target.nodeName, ep.route, directTried) {
			c.log.V(1).Info("nodemon route changed", "node", target.nodeName, "route", ep.route)
		}
		return value, ep.route, err
	}
	if len(endpoints) > 1 && len(routeErrs) == len(endpoints) && ctx.Err() == nil && allTimeouts(routeErrs) {
		c.routes.recordUnreachable(target)
		c.log.Info("Every route to nodemon timed out; skipping the node until the backoff ends",
			"node", target.nodeName, "backoff", nodemonUnreachableBackoff)
	}
	return zero, "", errors.Join(routeErrs...)
}

// allTimeouts reports whether every error is a timeout: the failure that costs
// a full request timeout, unlike a refused connection or a 403.
func allTimeouts(errs []error) bool {
	for _, err := range errs {
		var netErr net.Error
		if !errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &netErr) && netErr.Timeout()) {
			return false
		}
	}
	return true
}

package cluster

// AppRequest is how the engine talks to an app before it has a public
// address: one HTTP request to a ready pod of the app, on a connection held
// in memory. Which connection depends on the pod:
//
//   - A pod on the plain runtime (runc) is reached over a port-forward
//     stream of the Kubernetes API (the same path kubectl port-forward
//     takes): the kubelet on the pod's node connects to the port inside the
//     pod's network namespace.
//   - A pod in a RuntimeClass (gVisor on a shared server) is reached at its
//     own address on the pod network, from this machine: the agent runs on
//     the server, as root, beside the kubelet. Port-forward cannot reach
//     such a pod: the kubelet dials the port inside the pod's network
//     namespace, but gVisor keeps the pod's network inside its sandbox, so
//     nothing listens there. The pod's own address goes through the sandbox,
//     the same way the kubelet's health checks do.
//
// Why these paths, and not another:
//   - Nothing listens on the box, unlike kubectl port-forward's local port,
//     so no other process can reach the app's open setup page meanwhile.
//   - No pod is started: no image to pin, no ServiceAccount token, and the
//     values the requests carry (an admin password) are in no object's spec,
//     no environment and no log.
//   - Headers reach the app as sent. The API server's service and pod
//     proxies drop the Authorization header after authenticating the caller
//     (every request, k8s.io/apiserver's authentication filter), so an app
//     that wants a bearer token in a setup step (AnythingLLM, Paperless-ngx,
//     Twenty, Umami) could not be set up through them.
//   - The app's NetworkPolicy stays as it is: the port-forward stream enters
//     the pod's own network, and the cluster's network policy lets a pod's
//     own node reach it (k3s's policy controller allows a source address
//     local to the node, which is how the kubelet's health checks get in).
//     A pod on another node of a cluster with several would not let this
//     machine in; shared servers have one node.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	//lint:ignore SA1019 client-go's spdy dialer still returns this package's Connection
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

// HTTPCall is one request to an app. Path holds the path and query.
type HTTPCall struct {
	Method  string
	Path    string
	Headers map[string]string
	Body    []byte // sent as application/json when set
}

// AppAnswer is the app's answer: its status and at most the asked-for
// number of bytes of its body.
type AppAnswer struct {
	Status int
	Body   []byte
}

// appRequestTimeout bounds one request to an app.
const appRequestTimeout = 60 * time.Second

var forwardID atomic.Int64

// AppRequest sends call to port of a ready pod of app in the app namespace
// ns, which must be appID's. At most maxBody bytes of the answer are read.
func (k *Kube) AppRequest(ctx context.Context, ns, appID, app string, port int, call HTTPCall, maxBody int64) (AppAnswer, error) {
	owned, err := k.ownedNamespace(ctx, ns, appID)
	if err != nil {
		return AppAnswer{}, err
	}
	if !owned {
		return AppAnswer{}, fmt.Errorf("namespace %s does not exist", ns)
	}
	if !slices.Contains(appMethods, call.Method) {
		return AppAnswer{}, fmt.Errorf("the method %q is not one an app request may use", call.Method)
	}
	if port < 1 || port > 65535 {
		return AppAnswer{}, fmt.Errorf("port %d is not a port", port)
	}
	if !strings.HasPrefix(call.Path, "/") || strings.HasPrefix(call.Path, "//") || strings.ContainsAny(call.Path, " \r\n") {
		return AppAnswer{}, fmt.Errorf("%q is not a request path", call.Path)
	}
	p, err := k.readyPod(ctx, ns, app)
	if err != nil {
		return AppAnswer{}, err
	}
	pod := p.Name
	ctx, cancel := context.WithTimeout(ctx, appRequestTimeout)
	defer cancel()
	var stream io.ReadWriteCloser
	if sandboxed(p) {
		stream, err = k.dialPod(ctx, p, port)
		if err != nil {
			return AppAnswer{}, fmt.Errorf("could not reach %s's pod %s: %s", app, pod, err)
		}
	} else {
		open := k.podStream
		if open == nil {
			open = k.spdyStream
		}
		stream, err = open(ctx, ns, pod, port)
		if err != nil {
			return AppAnswer{}, fmt.Errorf("could not reach %s's pod %s: %w", app, pod, err)
		}
	}
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	defer stop()

	req, err := http.NewRequest(call.Method, "http://"+app+":"+strconv.Itoa(port)+call.Path, bytes.NewReader(call.Body))
	if err != nil {
		return AppAnswer{}, fmt.Errorf("the request to %s could not be made: %w", app, err)
	}
	if call.Body == nil {
		req.Body, req.ContentLength = http.NoBody, 0
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "hatchyard-agent")
	for h, v := range call.Headers {
		req.Header.Set(h, v)
	}
	req.Close = true
	if err := req.Write(stream); err != nil {
		return AppAnswer{}, fmt.Errorf("the request to %s could not be sent: %w", app, err)
	}
	// Nothing past the caps is read: first the status line and headers,
	// then the body.
	capped := &capReader{r: stream, n: maxAnswerHead}
	resp, err := http.ReadResponse(bufio.NewReader(capped), req)
	if err != nil {
		if ctx.Err() != nil {
			return AppAnswer{}, fmt.Errorf("%s did not answer within %s", app, appRequestTimeout)
		}
		if capped.hit {
			return AppAnswer{}, fmt.Errorf("%s's answer has more than %d bytes of headers", app, maxAnswerHead)
		}
		return AppAnswer{}, fmt.Errorf("%s's answer could not be read: %w", app, err)
	}
	defer resp.Body.Close()
	lines := 0
	for _, vs := range resp.Header {
		lines += len(vs)
	}
	if lines > maxAnswerHeaders {
		return AppAnswer{}, fmt.Errorf("%s's answer has %d headers, more than %d", app, lines, maxAnswerHeaders)
	}
	capped.n += maxBody
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return AppAnswer{}, fmt.Errorf("%s's answer could not be read: %w", app, err)
	}
	return AppAnswer{Status: resp.StatusCode, Body: body}, nil
}

// Caps on an app's answer: the bytes of the status line and headers, and
// the number of header lines.
const (
	maxAnswerHead    = 32 << 10
	maxAnswerHeaders = 64
)

// appMethods are the methods an app request may use.
var appMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

// capReader reads at most n bytes; n can be raised between reads. hit says
// the cap stopped a read.
type capReader struct {
	r   io.Reader
	n   int64
	hit bool
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.n <= 0 {
		c.hit = true
		return 0, io.EOF
	}
	if int64(len(p)) > c.n {
		p = p[:c.n]
	}
	k, err := c.r.Read(p)
	c.n -= int64(k)
	return k, err
}

// readyPod is a running, ready pod of app in ns.
func (k *Kube) readyPod(ctx context.Context, ns, app string) (*corev1.Pod, error) {
	pods, err := k.typed.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: AppLabel + "=" + app})
	if err != nil {
		return nil, fmt.Errorf("could not list %s's pods: %w", app, err)
	}
	for i, p := range pods.Items {
		if p.Status.Phase != corev1.PodRunning || p.DeletionTimestamp != nil {
			continue
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				return &pods.Items[i], nil
			}
		}
	}
	return nil, fmt.Errorf("%s has no ready pod", app)
}

// sandboxed says the pod runs in a RuntimeClass (gVisor), whose network a
// port-forward stream cannot enter.
func sandboxed(p *corev1.Pod) bool {
	return p.Spec.RuntimeClassName != nil && *p.Spec.RuntimeClassName != ""
}

// podDialTimeout bounds opening the connection to a pod's address.
const podDialTimeout = 10 * time.Second

// PodDialer opens a connection to port at ip, a pod's address.
type PodDialer func(ctx context.Context, ip string, port int) (io.ReadWriteCloser, error)

// DialPodsWith replaces how this connection reaches a pod in a
// RuntimeClass at its address. The agent dials from the server itself; a
// test whose cluster runs elsewhere (k3d in Docker) dials from inside the
// cluster's node instead.
func (k *Kube) DialPodsWith(dial PodDialer) { k.podDial = dial }

// dialPod opens a connection to port at the pod's own address. The error
// is in plain words and never holds the address.
func (k *Kube) dialPod(ctx context.Context, p *corev1.Pod, port int) (io.ReadWriteCloser, error) {
	ip, err := netip.ParseAddr(p.Status.PodIP)
	if err != nil || ip.IsUnspecified() {
		return nil, errors.New("the pod has no address on the cluster's network yet")
	}
	dial := k.podDial
	if dial == nil {
		dial = dialTCP
	}
	conn, err := dial(ctx, ip.String(), port)
	if err != nil {
		return nil, errors.New(dialTrouble(err, port))
	}
	return conn, nil
}

// dialTCP connects from this machine.
func dialTCP(ctx context.Context, ip string, port int) (io.ReadWriteCloser, error) {
	d := net.Dialer{Timeout: podDialTimeout}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
}

// dialTrouble says in plain words why a connection to a pod failed. It
// never quotes err, whose text holds the pod's address.
func dialTrouble(err error, port int) string {
	var ne net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Sprintf("nothing in it takes connections on port %d", port)
	case errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH):
		return "this machine has no way into the cluster's pod network. The agent has to run on the server the app runs on"
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || (errors.As(err, &ne) && ne.Timeout()):
		return fmt.Sprintf("it did not take the connection within %s", podDialTimeout)
	}
	return fmt.Sprintf("the connection to port %d in it failed", port)
}

// spdyStream opens a port-forward data stream to port of pod.
func (k *Kube) spdyStream(ctx context.Context, ns, pod string, port int) (io.ReadWriteCloser, error) {
	if k.cfg == nil {
		return nil, errors.New("this connection to the cluster cannot forward ports")
	}
	transport, upgrader, err := spdy.RoundTripperFor(k.cfg)
	if err != nil {
		return nil, err
	}
	u := k.typed.CoreV1().RESTClient().Post().Namespace(ns).Resource("pods").Name(pod).SubResource("portforward").URL()
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, u)
	conn, proto, err := dialer.Dial(portforward.PortForwardProtocolV1Name)
	if err != nil {
		return nil, err
	}
	if proto != portforward.PortForwardProtocolV1Name {
		conn.Close()
		return nil, fmt.Errorf("the cluster offered port-forward protocol %q", proto)
	}
	id := strconv.FormatInt(forwardID.Add(1), 10)
	headers := http.Header{}
	headers.Set(corev1.StreamType, corev1.StreamTypeError)
	headers.Set(corev1.PortHeader, strconv.Itoa(port))
	headers.Set(corev1.PortForwardRequestIDHeader, id)
	errStream, err := conn.CreateStream(headers)
	if err != nil {
		conn.Close()
		return nil, err
	}
	errStream.Close() // nothing is sent on it
	headers.Set(corev1.StreamType, corev1.StreamTypeData)
	data, err := conn.CreateStream(headers)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &forwarded{Stream: data, conn: conn, errs: errStream}, nil
}

// forwarded is a port-forward data stream that closes its connection.
type forwarded struct {
	httpstream.Stream
	conn httpstream.Connection
	errs httpstream.Stream
}

func (f *forwarded) Read(p []byte) (int, error) {
	n, err := f.Stream.Read(p)
	if errors.Is(err, io.EOF) && n == 0 {
		// The kubelet says why it closed on the error stream.
		if msg, _ := io.ReadAll(io.LimitReader(f.errs, 4096)); len(msg) > 0 {
			return 0, fmt.Errorf("port forward: %s", strings.TrimSpace(string(msg)))
		}
	}
	return n, err
}

func (f *forwarded) Close() error {
	f.conn.RemoveStreams(f.Stream, f.errs)
	return f.conn.Close()
}

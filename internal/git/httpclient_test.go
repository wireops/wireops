package git

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

// blackholeProxy forwards TCP between a client and an upstream server and can
// be told to go silent on its existing connections: bytes are read and
// dropped in both directions and no socket is closed, which is how a
// connection looks when a NAT or load balancer on the path forgets it.
type blackholeProxy struct {
	ln     net.Listener
	target string

	mu    sync.Mutex
	conns []*proxyConn
}

type proxyConn struct {
	client, upstream net.Conn
	blackholed       atomic.Bool
	// clientClosed is closed once the client side of the connection is
	// closed (its read returns an error).
	clientClosed chan struct{}
}

func newBlackholeProxy(t *testing.T, target string) *blackholeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &blackholeProxy{ln: ln, target: target}
	go p.serve()
	t.Cleanup(p.close)
	return p
}

func (p *blackholeProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		up, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = c.Close()
			continue
		}
		pc := &proxyConn{client: c, upstream: up, clientClosed: make(chan struct{})}
		p.mu.Lock()
		p.conns = append(p.conns, pc)
		p.mu.Unlock()

		go func() {
			pc.pipe(up, c)
			close(pc.clientClosed)
			_ = up.Close()
		}()
		go func() {
			pc.pipe(c, up)
			// A blackholed connection must not tell the client the upstream
			// went away; only the client's own close may end it.
			if !pc.blackholed.Load() {
				_ = c.Close()
			}
		}()
	}
}

func (pc *proxyConn) pipe(dst, src net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 && !pc.blackholed.Load() {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *blackholeProxy) addr() string { return p.ln.Addr().String() }

func (p *blackholeProxy) connCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.conns)
}

func (p *blackholeProxy) conn(i int) *proxyConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conns[i]
}

func (p *blackholeProxy) close() {
	_ = p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pc := range p.conns {
		_ = pc.client.Close()
		_ = pc.upstream.Close()
	}
}

// newHTTP2TestServer starts a TLS server that speaks HTTP/2 behind a
// blackholeProxy and returns the proxy plus the CA pool that trusts it.
func newHTTP2TestServer(t *testing.T) (*blackholeProxy, *x509.CertPool) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return newBlackholeProxy(t, srv.Listener.Addr().String()), pool
}

// newTestHTTPTransport builds the production transport with the given
// HTTP/2 health-check timings, trusting the test server's certificate.
func newTestHTTPTransport(t *testing.T, pool *x509.CertPool, sendPing, ping time.Duration) *http.Transport {
	t.Helper()
	prevSend, prevPing := http2SendPingTimeout, http2PingTimeout
	http2SendPingTimeout, http2PingTimeout = sendPing, ping
	tr := newHTTPTransport()
	http2SendPingTimeout, http2PingTimeout = prevSend, prevPing

	tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	t.Cleanup(tr.CloseIdleConnections)
	return tr
}

func getWithTimeout(c *http.Client, url string, d time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	_, err = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, err
}

func mustGetHTTP2(t *testing.T, c *http.Client, url string) {
	t.Helper()
	resp, err := getWithTimeout(c, url, 5*time.Second)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d, want 200", url, resp.StatusCode)
	}
	if resp.ProtoMajor != 2 {
		t.Fatalf("GET %s: protocol %s, want HTTP/2", url, resp.Proto)
	}
}

func TestHTTPTransportClosesSilentHTTP2Connection(t *testing.T) {
	proxy, pool := newHTTP2TestServer(t)
	c := &http.Client{Transport: newTestHTTPTransport(t, pool, 100*time.Millisecond, 100*time.Millisecond)}
	url := "https://" + proxy.addr() + "/repo.git/info/refs"

	mustGetHTTP2(t, c, url)
	if n := proxy.connCount(); n != 1 {
		t.Fatalf("proxy connections after first request = %d, want 1", n)
	}

	// The connection goes silent, and a request on it is cancelled by its
	// deadline — the state that left production fetches stuck: the stream
	// reset keeps the connection busy, so it is not even idle.
	dead := proxy.conn(0)
	dead.blackholed.Store(true)
	if _, err := getWithTimeout(c, url, 50*time.Millisecond); err == nil {
		t.Fatal("request on a blackholed connection succeeded, want an error")
	}

	select {
	case <-dead.clientClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("client did not close the silent HTTP/2 connection")
	}

	mustGetHTTP2(t, c, url)
	if n := proxy.connCount(); n != 2 {
		t.Fatalf("proxy connections after recovery = %d, want 2 (a fresh connection)", n)
	}
}

// TestHTTPTransportWithoutHealthCheckKeepsSilentConnection is the control for
// the test above: with no ping configured, as with http.DefaultTransport,
// every request is multiplexed onto the dead connection and times out.
func TestHTTPTransportWithoutHealthCheckKeepsSilentConnection(t *testing.T) {
	proxy, pool := newHTTP2TestServer(t)
	c := &http.Client{Transport: newTestHTTPTransport(t, pool, 0, 0)}
	url := "https://" + proxy.addr() + "/repo.git/info/refs"

	mustGetHTTP2(t, c, url)
	dead := proxy.conn(0)
	dead.blackholed.Store(true)

	for i := 0; i < 2; i++ {
		_, err := getWithTimeout(c, url, 200*time.Millisecond)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("request %d on a dead connection: err = %v, want context deadline exceeded", i+1, err)
		}
	}
	select {
	case <-dead.clientClosed:
		t.Fatal("connection was closed without a health check; the control no longer reproduces the failure")
	default:
	}
	if n := proxy.connCount(); n != 1 {
		t.Fatalf("proxy connections = %d, want 1 (requests reuse the dead connection)", n)
	}
}

func TestCloseIdleHTTPConnectionsClosesPooledConnection(t *testing.T) {
	proxy, pool := newHTTP2TestServer(t)
	tr := newTestHTTPTransport(t, pool, http2SendPingTimeout, http2PingTimeout)
	prev := httpTransport
	httpTransport = tr
	t.Cleanup(func() { httpTransport = prev })

	mustGetHTTP2(t, &http.Client{Transport: tr}, "https://"+proxy.addr()+"/")
	CloseIdleHTTPConnections()

	select {
	case <-proxy.conn(0).clientClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("idle connection was not closed")
	}
}

func TestHTTPGitClientInstalledForHTTPSchemes(t *testing.T) {
	if httpGitClient == githttp.DefaultClient {
		t.Fatal("httpGitClient is go-git's default client")
	}
	for _, scheme := range []string{"https", "http"} {
		if client.Protocols[scheme] != httpGitClient {
			t.Errorf("go-git client for %q is not the wireops git HTTP client", scheme)
		}
	}
	if httpTransport.HTTP2 == nil || httpTransport.HTTP2.SendPingTimeout <= 0 || httpTransport.HTTP2.PingTimeout <= 0 {
		t.Errorf("git HTTP transport has no HTTP/2 health check: %+v", httpTransport.HTTP2)
	}
	if httpTransport.Proxy == nil {
		t.Error("git HTTP transport dropped the proxy-from-environment setting")
	}
	if !httpTransport.ForceAttemptHTTP2 {
		t.Error("git HTTP transport no longer attempts HTTP/2")
	}
}

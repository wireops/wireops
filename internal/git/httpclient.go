package git

import (
	"net/http"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

// HTTP/2 health-check timings for connections to git remotes.
//
// go-git's default HTTP client uses http.DefaultTransport, which performs no
// HTTP/2 health check: when a request is cancelled by its deadline, net/http
// resets the stream and sends a PING but keeps the connection in the pool. A
// connection that dies silently (no RST, no GOAWAY — a NAT or load balancer
// dropping state) therefore stays pooled, and every later fetch is
// multiplexed onto it until its own context expires. In production every
// fetch of a gitlab.com repository failed with "context deadline exceeded"
// for as long as the process ran, while a fresh connection from the same
// host answered in 0.3s; only a restart cleared it.
//
// With SendPingTimeout set, a connection that receives no frame for that long
// is pinged, and one that does not answer the ping within PingTimeout is
// closed, so the next request dials a new connection. They are variables
// only so tests can shrink them before building a transport.
var (
	http2SendPingTimeout = 30 * time.Second
	http2PingTimeout     = 15 * time.Second
)

// httpTransport carries every go-git request over http and https in this
// process. httpGitClient is the go-git transport installed for both schemes.
var (
	httpTransport                     = newHTTPTransport()
	httpGitClient transport.Transport = newHTTPGitClient(httpTransport)
)

// init installs the client before any goroutine can reach go-git:
// client.Protocols is a plain map, so writing it later would race with
// concurrent fetches. Every clone, fetch and ls-remote (CloneOrFetchContext,
// TestConnection, RemoteHeadSHA) resolves its transport from that map.
func init() {
	client.InstallProtocol("https", httpGitClient)
	client.InstallProtocol("http", httpGitClient)
}

// newHTTPTransport clones http.DefaultTransport — keeping its proxy from the
// environment, dialer, TLS and HTTP/2 defaults — and adds the HTTP/2 health
// check. It sets no overall timeout: a clone can legitimately run long, and
// the caller's per-attempt context already bounds each request.
func newHTTPTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: http2SendPingTimeout,
		PingTimeout:     http2PingTimeout,
	}
	return t
}

func newHTTPGitClient(t http.RoundTripper) transport.Transport {
	return githttp.NewClient(&http.Client{Transport: t})
}

// CloseIdleHTTPConnections drops the idle connections of the transport go-git
// uses, so a retry after a transient failure dials afresh instead of reusing
// a connection that may have gone bad.
//
// It only closes connections with nothing in flight: an HTTP/2 connection
// whose cancelled request still has a pending stream reset is not idle and
// survives this call. The ping health check in newHTTPTransport is what
// closes a connection that went silent.
func CloseIdleHTTPConnections() {
	httpTransport.CloseIdleConnections()
}

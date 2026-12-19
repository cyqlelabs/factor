package provider

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The model endpoints share one transport, and it is built differently from
// the default in two ways that are about the same failure: a connection the
// network dropped without telling anybody.
//
// An HTTP/2 connection to a provider is reused for every call, and a pooled
// connection is exactly the one that died quietly while the machine slept or
// the Wi-Fi changed. Without a health check a request written to it waits for
// an answer that cannot come, and the only thing that ends the wait was the
// ten-minute ceiling on the whole call. The HTTP/2 health check asks the
// other end for a PING once the connection has been silent for a while and
// closes it when nothing comes back: a dead connection is known in seconds,
// failed as a network error, and the chain moves on. It does not misfire on a
// model that is merely thinking, because a live server answers the ping
// while it thinks.
//
// The idle timeout is the other half: connections are kept long enough to
// span the minutes between two spoken questions, so the second does not pay a
// fresh TLS handshake on its critical path.
const (
	// pingAfterSilence is how long an HTTP/2 connection may carry nothing
	// before it is asked whether it is still there.
	pingAfterSilence = 20 * time.Second
	// pingTimeout is how long that question may go unanswered before the
	// connection is closed.
	pingTimeout = 15 * time.Second
	// idleConnTimeout keeps a pooled connection across the gap between two
	// turns of a conversation. Servers close idle connections on their own
	// schedule, so this is a ceiling on Factor's side, not a promise.
	idleConnTimeout = 5 * time.Minute
	// callCeiling bounds one whole call, streamed or not. Everything
	// sharper — a dead connection, a reply that stopped mid-sentence — is
	// caught long before it; this is only the backstop.
	callCeiling = 10 * time.Minute
)

var (
	transportMu   sync.Mutex
	transportFrom http.RoundTripper
	transportOwn  http.RoundTripper
)

// providerTransport is the transport every model client uses. It is cloned
// from http.DefaultTransport rather than built fresh, because that is where a
// configured proxy's certificate authority lives (see internal/proxy), and it
// is rebuilt if the default has been replaced since — a proxy installed after
// the first provider was made must still be honoured.
func providerTransport() http.RoundTripper {
	transportMu.Lock()
	defer transportMu.Unlock()
	if transportOwn != nil && transportFrom == http.DefaultTransport {
		return transportOwn
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		// Something replaced the default with a transport of its own (a
		// test's, usually). It is used as is: wrapping it would discard
		// whatever it was put there to do.
		transportFrom, transportOwn = http.DefaultTransport, http.DefaultTransport
		return transportOwn
	}
	clone := base.Clone()
	clone.IdleConnTimeout = idleConnTimeout
	clone.HTTP2 = &http.HTTP2Config{SendPingTimeout: pingAfterSilence, PingTimeout: pingTimeout}
	transportFrom, transportOwn = http.DefaultTransport, clone
	return clone
}

// newHTTPClient is the client a provider is built with.
func newHTTPClient() *http.Client {
	return &http.Client{Timeout: callCeiling, Transport: providerTransport()}
}

// loopbackBase reports whether an API base is a server on this machine.
// Local servers are slow in ways a cloud endpoint is not — a model loading
// into memory, a prompt processed on the CPU — and are never on the other
// side of a network that can drop, so the bounds that judge a stall are
// longer for them and a connection warm-up buys nothing.
func loopbackBase(apiBase string) bool {
	u, err := url.Parse(apiBase)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// warmTimeout bounds a warm-up request. It is a courtesy, and one that takes
// longer than this has nothing left to save.
const warmTimeout = 5 * time.Second

// warm opens (or confirms) a pooled connection to a remote API base without
// asking it for anything: a HEAD on the base carries no key and no prompt, and
// whatever status comes back, the TLS session it rode in on stays in the pool
// for the request that follows. Loopback servers are skipped — there is no
// handshake worth hiding.
func warm(ctx context.Context, client *http.Client, apiBase string) {
	if client == nil || apiBase == "" || loopbackBase(apiBase) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, warmTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, strings.TrimRight(apiBase, "/")+"/models", nil)
	if err != nil {
		return
	}
	Identify(req.Header)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

// Warmer is a provider that can open its connection ahead of the request
// that will need it.
type Warmer interface {
	Warm(ctx context.Context)
}

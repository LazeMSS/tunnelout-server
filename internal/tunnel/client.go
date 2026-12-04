package tunnel

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// gracePeriod is how long a client may stay without tunnel sockets before it is removed.
const gracePeriod = 5 * time.Second

// RequestLog stores metadata for one proxied request (used by the dashboard).
type RequestLog struct {
	URL        string            `json:"url"`
	IP         string            `json:"ip"`
	ReqTime    int64             `json:"reqTime"`
	Method     string            `json:"method"`
	Headers    map[string]string `json:"headers"`
	StatusCode int               `json:"statusCode,omitempty"`
}

// ClientOptions configures a Client.
type ClientOptions struct {
	ID        string
	Agent     *TunnelAgent
	MaxConns  int
	AuthUser  string
	AuthPass  string
	IPAddr    string
	AgentName string
	Debug     bool
	OnClose   func()
}

// Client encapsulates HTTP and Upgrade request handling over a TunnelAgent.
type Client struct {
	ID          string
	AuthUser    string
	AuthPass    string
	IPAddr      string
	AgentName   string
	ConnectedAt time.Time
	Agent       *TunnelAgent

	debug     bool
	onClose   func()
	transport *http.Transport
	proxy     *httputil.ReverseProxy

	requests atomic.Int64 // requests proxied since the tunnel opened

	mu             sync.Mutex
	lastActivity   time.Time
	last10Requests []RequestLog
	graceTimer     *time.Timer
	closed         bool
}

type ctxKey int

const reqLogKey ctxKey = 0

// NewClient creates a Client and starts its initial grace timer.
func NewClient(opts ClientOptions) *Client {
	now := time.Now()
	c := &Client{
		ID:           opts.ID,
		AuthUser:     opts.AuthUser,
		AuthPass:     opts.AuthPass,
		IPAddr:       opts.IPAddr,
		AgentName:    opts.AgentName,
		ConnectedAt:  now,
		lastActivity: now,
		Agent:        opts.Agent,
		debug:        opts.Debug,
		onClose:      opts.OnClose,
	}

	maxConns := opts.MaxConns
	if maxConns <= 0 {
		maxConns = DefaultMaxSockets
	}
	c.transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return c.Agent.Acquire(ctx)
		},
		// Keep every tunnel socket in the pool: closing an idle one would drop a tunnel socket
		// and force the remote client to reconnect it.
		MaxIdleConns:        maxConns,
		MaxIdleConnsPerHost: maxConns,
		IdleConnTimeout:     0,
		DisableCompression:  true,
	}

	c.proxy = &httputil.ReverseProxy{
		Rewrite:       c.rewrite,
		Transport:     sharedPoolTransport{c.transport},
		FlushInterval: -1, // stream responses (SSE, long polling) without buffering
		ModifyResponse: func(resp *http.Response) error {
			c.finishRequest(resp.Request.Context(), resp.StatusCode)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			c.finishRequest(r.Context(), http.StatusBadGateway)
			if c.debug && !errors.Is(err, context.Canceled) {
				log.Printf("[Client:%s] proxy error for %s: %v", c.ID, r.URL.RequestURI(), err)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}

	c.mu.Lock()
	c.graceTimer = time.AfterFunc(gracePeriod, c.graceExpired)
	c.mu.Unlock()

	return c
}

func (c *Client) graceExpired() {
	// Online/offline callbacks can race; never drop a client that has live tunnel sockets.
	if c.Agent.ConnectedSockets() > 0 {
		return
	}
	c.Close()
}

// MarkOnline cancels the grace timeout when a tunnel socket connects.
func (c *Client) MarkOnline() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.graceTimer != nil {
		c.graceTimer.Stop()
		c.graceTimer = nil
	}
	if c.debug {
		log.Printf("[Client:%s] online", c.ID)
	}
}

// MarkOffline starts the grace timeout when all tunnel sockets disconnect.
func (c *Client) MarkOffline() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if c.graceTimer != nil {
		c.graceTimer.Stop()
	}
	c.graceTimer = time.AfterFunc(gracePeriod, c.graceExpired)
	if c.debug {
		log.Printf("[Client:%s] offline (grace timer started)", c.ID)
	}
}

// Close tears down the client and its underlying TunnelAgent.
func (c *Client) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if c.graceTimer != nil {
		c.graceTimer.Stop()
		c.graceTimer = nil
	}
	c.mu.Unlock()

	c.transport.CloseIdleConnections()
	c.Agent.Close()
	if c.onClose != nil {
		c.onClose()
	}
	if c.debug {
		log.Printf("[Client:%s] closed", c.ID)
	}
}

// HasAuth returns true if basic auth is configured for this tunnel.
func (c *Client) HasAuth() bool {
	return c.AuthUser != "" && c.AuthPass != ""
}

// LastActivityMillis returns the last activity timestamp in Unix milliseconds.
func (c *Client) LastActivityMillis() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastActivity.UnixMilli()
}

// Stats returns agent stats plus last10request and lastActivity for the API.
func (c *Client) Stats() map[string]any {
	stats := c.Agent.Stats()
	c.mu.Lock()
	reqs := make([]RequestLog, len(c.last10Requests))
	copy(reqs, c.last10Requests)
	lastAct := c.lastActivity.UnixMilli()
	c.mu.Unlock()

	stats["last10request"] = reqs
	stats["lastActivity"] = lastAct
	stats["requests"] = c.Requests()
	return stats
}

// Requests returns the number of requests proxied since the tunnel opened.
func (c *Client) Requests() int64 {
	return c.requests.Load()
}

// sharedPoolTransport lets WebSocket upgrades use the same tunnel sockets as other requests.
// http.Transport sends a request with "Upgrade: websocket" through a separate HTTP/1-only pool, so
// it cannot reuse the sockets that ordinary requests left idle in the transport. Those hold every
// tunnel socket once a page has loaded, and the upgrade would wait for a socket forever. The
// upgrade header is sent under a lowercase name, which the transport does not look up but the app
// reads the same, since header names are case-insensitive. The transport handles the 101 response
// the same way whichever pool the socket came from.
type sharedPoolTransport struct{ t *http.Transport }

func (s sharedPoolTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	up, ok := r.Header["Upgrade"]
	if !ok || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return s.t.RoundTrip(r)
	}
	out := r.Clone(r.Context())
	delete(out.Header, "Upgrade")
	out.Header["upgrade"] = up
	return s.t.RoundTrip(out)
}

// HandleRequest proxies an HTTP request, including protocol upgrades such as WebSockets, over the tunnel.
func (c *Client) HandleRequest(w http.ResponseWriter, r *http.Request) {
	c.requests.Add(1)
	c.mu.Lock()
	c.lastActivity = time.Now()
	c.mu.Unlock()

	rl := &RequestLog{
		URL:     r.URL.RequestURI(),
		IP:      RemoteIP(r),
		ReqTime: time.Now().UnixMilli(),
		Method:  r.Method,
		Headers: flattenHeaders(r),
	}
	c.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), reqLogKey, rl)))
}

// rewrite builds the outgoing request. httputil.ReverseProxy has already removed hop-by-hop
// and X-Forwarded-* headers from pr.Out at this point.
func (c *Client) rewrite(pr *httputil.ProxyRequest) {
	pr.Out.URL.Scheme = "http"
	pr.Out.URL.Host = "tunnel" // ignored: DialContext always hands out a tunnel socket
	// pr.Out.Host keeps the original Host header, like the node server did.

	// Tell the app behind the tunnel how the visitor reached it. ReverseProxy removed any
	// X-Forwarded-Host/Proto the visitor sent, so these cannot be spoofed.
	proto := "http"
	if pr.In.TLS != nil {
		proto = "https"
	}
	pr.Out.Header.Set("X-Forwarded-Proto", proto)
	pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)

	// Always pass on the real client ip: append it as the LAST X-Forwarded-For entry and
	// overwrite X-Real-IP, so a client cannot spoof its address towards the tunnel client.
	ip := RemoteIP(pr.In)
	if ip == "" {
		return
	}
	if prior := pr.In.Header.Values("X-Forwarded-For"); len(prior) > 0 {
		pr.Out.Header.Set("X-Forwarded-For", strings.Join(prior, ", ")+", "+ip)
	} else {
		pr.Out.Header.Set("X-Forwarded-For", ip)
	}
	pr.Out.Header.Set("X-Real-IP", ip)
}

func (c *Client) finishRequest(ctx context.Context, status int) {
	rl, ok := ctx.Value(reqLogKey).(*RequestLog)
	if !ok {
		return
	}
	entry := *rl
	entry.StatusCode = status
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastActivity = time.Now()
	c.last10Requests = append([]RequestLog{entry}, c.last10Requests...)
	if len(c.last10Requests) > 10 {
		c.last10Requests = c.last10Requests[:10]
	}
}

// redactedHeaders are kept out of the request log. The log is shown in the tunnel's dashboard
// and API, which anyone with the tunnel's basic auth login can open, and that login is shared
// with the tunnel's visitors: their session cookies and credentials must not be visible there.
var redactedHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"x-api-key":           true,
	"x-client-key":        true,
}

// flattenHeaders returns the request headers as lowercase name -> value, the way node exposes
// them, with the values of sensitive headers replaced.
func flattenHeaders(r *http.Request) map[string]string {
	out := make(map[string]string, len(r.Header)+1)
	if r.Host != "" {
		out["host"] = r.Host
	}
	for k, v := range r.Header {
		lk := strings.ToLower(k)
		if redactedHeaders[lk] {
			out[lk] = "[redacted]"
			continue
		}
		out[lk] = strings.Join(v, ", ")
	}
	return out
}

// RemoteIP returns the address of the peer connected to this server. It never looks at headers.
func RemoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return host
}

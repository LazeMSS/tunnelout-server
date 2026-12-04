package tunnel

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const gracePeriod = 1000 * time.Millisecond

// RequestLog stores metadata for one proxied request (used by the dashboard).
type RequestLog struct {
	URL        string      `json:"url"`
	IP         string      `json:"ip"`
	ReqTime    int64       `json:"reqTime"`
	Method     string      `json:"method"`
	Headers    http.Header `json:"headers"`
	StatusCode int         `json:"statusCode,omitempty"`
}

// ClientOptions configures a Client.
type ClientOptions struct {
	ID        string
	Agent     *TunnelAgent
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

	mu             sync.Mutex
	lastActivity   time.Time
	last10Requests []RequestLog
	graceTimer     *time.Timer
	closed         bool
}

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

	c.transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return c.Agent.Acquire(ctx)
		},
		MaxIdleConns:        1,
		MaxIdleConnsPerHost: 1,
		DisableCompression:  true,
	}

	c.mu.Lock()
	c.graceTimer = time.AfterFunc(gracePeriod, func() {
		c.Close()
	})
	c.mu.Unlock()

	return c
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
	c.graceTimer = time.AfterFunc(gracePeriod, func() {
		c.Close()
	})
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
	return stats
}

func (c *Client) recordRequest(rl RequestLog) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastActivity = time.Now()
	c.last10Requests = append([]RequestLog{rl}, c.last10Requests...)
	if len(c.last10Requests) > 10 {
		c.last10Requests = c.last10Requests[:10]
	}
}

// HandleRequest proxies an HTTP request (or delegates Upgrade requests) over the tunnel.
func (c *Client) HandleRequest(w http.ResponseWriter, r *http.Request) {
	if isUpgradeRequest(r) {
		c.HandleUpgrade(w, r)
		return
	}

	c.mu.Lock()
	c.lastActivity = time.Now()
	c.mu.Unlock()

	clientIP := extractClientIP(r)
	reqLog := RequestLog{
		URL:     r.URL.RequestURI(),
		IP:      clientIP,
		ReqTime: time.Now().UnixMilli(),
		Method:  r.Method,
		Headers: r.Header.Clone(),
	}

	outReq := r.Clone(r.Context())
	outReq.URL.Scheme = "http"
	outReq.URL.Host = "localhost"
	outReq.RequestURI = ""
	if outReq.Header.Get("X-Forwarded-For") == "" && clientIP != "" {
		outReq.Header.Set("X-Forwarded-For", clientIP)
	}

	resp, err := c.transport.RoundTrip(outReq)
	if err != nil {
		if c.debug {
			log.Printf("[Client:%s] proxy error for %s: %v", c.ID, r.URL.RequestURI(), err)
		}
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	reqLog.StatusCode = resp.StatusCode
	c.recordRequest(reqLog)

	_, _ = io.Copy(w, resp.Body)
}

// HandleUpgrade hijacks the client connection and pipes raw bytes for WebSockets / upgrades.
func (c *Client) HandleUpgrade(w http.ResponseWriter, r *http.Request) {
	clientIP := extractClientIP(r)
	c.recordRequest(RequestLog{
		URL:     r.URL.RequestURI(),
		IP:      clientIP,
		ReqTime: time.Now().UnixMilli(),
		Method:  r.Method,
		Headers: r.Header.Clone(),
	})

	tunnelConn, err := c.Agent.Acquire(r.Context())
	if err != nil {
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}

	rc := http.NewResponseController(w)
	clientConn, brw, err := rc.Hijack()
	if err != nil {
		_ = tunnelConn.Close()
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if r.Header.Get("X-Forwarded-For") == "" && clientIP != "" {
		r.Header.Set("X-Forwarded-For", clientIP)
	}

	if err := r.Write(tunnelConn); err != nil {
		_ = tunnelConn.Close()
		_ = clientConn.Close()
		return
	}

	// Flush any buffered bytes from the client reader before raw copy
	if brw != nil && brw.Reader.Buffered() > 0 {
		buf := make([]byte, brw.Reader.Buffered())
		n, _ := brw.Reader.Read(buf)
		if n > 0 {
			if _, err := tunnelConn.Write(buf[:n]); err != nil {
				_ = tunnelConn.Close()
				_ = clientConn.Close()
				return
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, tunnelConn)
		_ = clientConn.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(tunnelConn, clientConn)
		_ = tunnelConn.Close()
	}()
	wg.Wait()
}

func isUpgradeRequest(r *http.Request) bool {
	if r.Header.Get("Upgrade") == "" {
		return false
	}
	for _, v := range r.Header.Values("Connection") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "upgrade") {
				return true
			}
		}
	}
	return false
}

func extractClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return xff
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

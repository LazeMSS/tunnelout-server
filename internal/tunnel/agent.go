package tunnel

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"sync"
	"time"
)

const DefaultMaxSockets = 10

var ErrClosed = errors.New("closed")

// AgentOptions configures a TunnelAgent.
type AgentOptions struct {
	ClientID      string
	MaxTCPSockets int
	Secure        bool
	TLSConfig     *tls.Config
	Debug         bool
	OnOnline      func()
	OnOffline     func()
	OnError       func(error)
}

// TunnelAgent manages a TCP/TLS listener and a pool of tunnel sockets from a single client.
type TunnelAgent struct {
	clientID      string
	maxTCPSockets int
	secure        bool
	tlsConfig     *tls.Config
	debug         bool

	onOnline  func()
	onOffline func()
	onError   func(error)

	mu               sync.Mutex
	listener         net.Listener
	port             int
	started          bool
	closed           bool
	connectedSockets int
	available        []*trackedConn
	waiting          []chan connResult
}

type connResult struct {
	conn net.Conn
	err  error
}

// NewTunnelAgent creates a new TunnelAgent.
func NewTunnelAgent(opts AgentOptions) *TunnelAgent {
	maxSock := opts.MaxTCPSockets
	if maxSock <= 0 {
		maxSock = DefaultMaxSockets
	}
	return &TunnelAgent{
		clientID:      opts.ClientID,
		maxTCPSockets: maxSock,
		secure:        opts.Secure,
		tlsConfig:     opts.TLSConfig,
		debug:         opts.Debug,
		onOnline:      opts.OnOnline,
		onOffline:     opts.OnOffline,
		onError:       opts.OnError,
	}
}

func (a *TunnelAgent) logf(format string, args ...any) {
	if a.debug {
		log.Printf("[TunnelAgent:%s] "+format, append([]any{a.clientID}, args...)...)
	}
}

// Listen starts the TCP/TLS listener on an OS-assigned port and begins accepting connections.
func (a *TunnelAgent) Listen() (int, error) {
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return 0, errors.New("already started")
	}
	a.started = true
	a.mu.Unlock()

	var ln net.Listener
	var err error
	if a.secure {
		if a.tlsConfig == nil {
			a.mu.Lock()
			a.started = false
			a.mu.Unlock()
			return 0, errors.New("secure agent requires a TLS config")
		}
		ln, err = tls.Listen("tcp", ":0", a.tlsConfig)
	} else {
		ln, err = net.Listen("tcp", ":0")
	}
	if err != nil {
		return 0, err
	}

	port := ln.Addr().(*net.TCPAddr).Port
	a.mu.Lock()
	a.listener = ln
	a.port = port
	a.mu.Unlock()

	a.logf("listening on port %d (secure=%v)", port, a.secure)
	go a.acceptLoop(ln)
	return port, nil
}

func (a *TunnelAgent) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			a.mu.Lock()
			closed := a.closed
			a.mu.Unlock()
			if !closed && a.onError != nil {
				a.onError(err)
			}
			a.Close()
			return
		}
		if tc, ok := conn.(*tls.Conn); ok {
			// Finish the TLS handshake before the socket counts as connected (like node's
			// 'secureConnection'); Go would otherwise only do it on first use.
			go a.handshake(tc)
			continue
		}
		a.handleIncomingConn(conn)
	}
}

const handshakeTimeout = 10 * time.Second

func (a *TunnelAgent) handshake(conn *tls.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	defer cancel()
	if err := conn.HandshakeContext(ctx); err != nil {
		a.logf("TLS handshake failed from %s: %v", conn.RemoteAddr(), err)
		_ = conn.Close()
		return
	}
	a.handleIncomingConn(conn)
}

func (a *TunnelAgent) handleIncomingConn(raw net.Conn) {
	a.mu.Lock()
	if a.closed || a.connectedSockets >= a.maxTCPSockets {
		a.mu.Unlock()
		a.logf("rejecting connection (closed=%v, connected=%d)", a.closed, a.connectedSockets)
		_ = raw.Close()
		return
	}

	wasOffline := a.connectedSockets == 0
	a.connectedSockets++
	tc := &trackedConn{
		Conn:  raw,
		agent: a,
	}

	if len(a.waiting) > 0 {
		ch := a.waiting[0]
		a.waiting = a.waiting[1:]
		a.mu.Unlock()
		if wasOffline && a.onOnline != nil {
			a.onOnline()
		}
		a.logf("handing socket directly to queued request")
		ch <- connResult{conn: tc}
		return
	}

	a.available = append(a.available, tc)
	a.mu.Unlock()

	if wasOffline && a.onOnline != nil {
		a.onOnline()
	}
	a.logf("new tunnel socket from %s", raw.RemoteAddr())
}

// Acquire returns an available tunnel connection, waiting until one is connected or ctx is cancelled.
func (a *TunnelAgent) Acquire(ctx context.Context) (net.Conn, error) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, ErrClosed
	}

	if len(a.available) > 0 {
		tc := a.available[0]
		a.available = a.available[1:]
		a.mu.Unlock()
		return tc, nil
	}

	ch := make(chan connResult, 1)
	a.waiting = append(a.waiting, ch)
	a.mu.Unlock()

	select {
	case res := <-ch:
		return res.conn, res.err
	case <-ctx.Done():
		a.mu.Lock()
		for i, w := range a.waiting {
			if w == ch {
				a.waiting = append(a.waiting[:i], a.waiting[i+1:]...)
				break
			}
		}
		a.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (a *TunnelAgent) releaseTracked(tc *trackedConn) {
	a.mu.Lock()
	a.connectedSockets--
	for i, c := range a.available {
		if c == tc {
			a.available = append(a.available[:i], a.available[i+1:]...)
			break
		}
	}
	nowOffline := a.connectedSockets <= 0
	if a.connectedSockets < 0 {
		a.connectedSockets = 0
	}
	closed := a.closed
	a.mu.Unlock()

	if nowOffline && !closed && a.onOffline != nil {
		a.onOffline()
	}
}

// Close shuts down the listener, closes idle sockets, and unblocks waiting callers.
func (a *TunnelAgent) Close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	ln := a.listener
	avail := a.available
	a.available = nil
	waiters := a.waiting
	a.waiting = nil
	a.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	for _, c := range avail {
		_ = c.Close()
	}
	for _, ch := range waiters {
		ch <- connResult{err: ErrClosed}
	}
	a.logf("agent closed")
}

// Stats returns current socket statistics.
func (a *TunnelAgent) Stats() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return map[string]any{
		"connectedSockets": a.connectedSockets,
	}
}

// ConnectedSockets returns the number of tunnel sockets currently connected.
func (a *TunnelAgent) ConnectedSockets() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connectedSockets
}

// Secure returns whether the agent uses TLS.
func (a *TunnelAgent) Secure() bool { return a.secure }

// Closed returns whether the agent has been closed.
func (a *TunnelAgent) Closed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

// Port returns the listening port.
func (a *TunnelAgent) Port() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.port
}

type trackedConn struct {
	net.Conn
	agent     *TunnelAgent
	closeOnce sync.Once
}

func (c *trackedConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.Conn.Close()
		c.agent.releaseTracked(c)
	})
	return err
}

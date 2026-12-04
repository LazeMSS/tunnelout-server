package tunnel

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"
)

const DefaultMaxSockets = 10

var ErrClosed = errors.New("closed")

// IPCheck says what to do with a tunnel socket that connects from another IP address than
// the one that opened the tunnel. The tunnel ports are open to everyone, and the localtunnel
// protocol has no socket authentication, so without the check anyone who finds the port can
// join the pool and receive (and answer) the tunnel's requests.
type IPCheck int

const (
	IPCheckLog     IPCheck = iota // accept the socket, but log it
	IPCheckEnforce                // reject the socket
	IPCheckOff                    // accept it silently
)

// AgentOptions configures a TunnelAgent.
type AgentOptions struct {
	ClientID      string
	MaxTCPSockets int
	Secure        bool
	TLSConfig     *tls.Config
	Debug         bool
	// ListenHost is the address the tunnel port listens on; "" means all addresses.
	ListenHost string
	// AllowedIP is the address that opened the tunnel; IPCheck decides how sockets from
	// other addresses are handled. An invalid (zero) AllowedIP disables the check.
	AllowedIP netip.Addr
	IPCheck   IPCheck
	// AllowedBits4 and AllowedBits6 widen the check to the /N network around AllowedIP, for
	// clients behind a NAT that sends connections out from several addresses. 0 means the
	// address itself.
	AllowedBits4 int
	AllowedBits6 int
	// ports keeps recently freed tunnel ports out of use; nil means no quarantine.
	ports     portFilter
	OnOnline  func()
	OnOffline func()
	OnError   func(error)
}

// TunnelAgent manages a TCP/TLS listener and a pool of tunnel sockets from a single client.
type TunnelAgent struct {
	clientID      string
	maxTCPSockets int
	secure        bool
	tlsConfig     *tls.Config
	debug         bool
	listenHost    string
	allowedIP     netip.Addr
	allowedNet    netip.Prefix
	ipCheck       IPCheck
	ports         portFilter

	onOnline  func()
	onOffline func()
	onError   func(error)

	mu               sync.Mutex
	listener         net.Listener
	port             int
	started          bool
	closed           bool
	connectedSockets int
	pending          int // accepted sockets still in their TLS handshake
	rejected         int // sockets refused because the limit was reached
	available        []*trackedConn
	all              map[*trackedConn]struct{} // every connected socket, idle or in use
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
		listenHost:    opts.ListenHost,
		allowedIP:     opts.AllowedIP.Unmap(),
		allowedNet:    allowedNet(opts.AllowedIP.Unmap(), opts.AllowedBits4, opts.AllowedBits6),
		ipCheck:       opts.IPCheck,
		ports:         opts.ports,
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

	if a.secure && a.tlsConfig == nil {
		a.mu.Lock()
		a.started = false
		a.mu.Unlock()
		return 0, errors.New("secure agent requires a TLS config")
	}
	listen := func() (net.Listener, error) {
		if a.secure {
			return tls.Listen("tcp", net.JoinHostPort(a.listenHost, "0"), a.tlsConfig)
		}
		return net.Listen("tcp", net.JoinHostPort(a.listenHost, "0"))
	}

	// Skip ports that another tunnel freed recently. The skipped listeners stay open until a
	// port is found, so the OS does not hand out the same port again.
	var skipped []net.Listener
	defer func() {
		for _, l := range skipped {
			_ = l.Close()
		}
	}()
	var ln net.Listener
	var port int
	for try := 1; ; try++ {
		var err error
		ln, err = listen()
		if err != nil {
			return 0, err
		}
		port = ln.Addr().(*net.TCPAddr).Port
		if a.ports == nil || !a.ports.held(port) {
			break
		}
		if try >= maxPortTries {
			log.Printf("[TunnelAgent:%s] port %d was freed recently, but no other port was found after %d tries - using it", a.clientID, port, try)
			break
		}
		a.logf("port %d was freed recently - trying another", port)
		skipped = append(skipped, ln)
	}

	a.mu.Lock()
	a.listener = ln
	a.port = port
	a.mu.Unlock()

	a.logf("listening on port %d (secure=%v)", port, a.secure)
	go a.acceptLoop(ln)
	return port, nil
}

// isTemporaryAcceptError reports errors that a later Accept can recover from, such as running
// out of file descriptors. net/http's Server retries on these as well.
func isTemporaryAcceptError(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.ENOBUFS) || errors.Is(err, syscall.ENOMEM) || isTimeout(err)
}

const maxAcceptDelay = time.Second

func (a *TunnelAgent) acceptLoop(ln net.Listener) {
	var delay time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			a.mu.Lock()
			closed := a.closed
			a.mu.Unlock()
			if !closed && isTemporaryAcceptError(err) {
				if delay == 0 {
					delay = 5 * time.Millisecond
				} else {
					delay = min(2*delay, maxAcceptDelay)
				}
				log.Printf("[TunnelAgent:%s] accept error: %v; retrying in %v", a.clientID, err, delay)
				time.Sleep(delay)
				continue
			}
			if !closed && a.onError != nil {
				a.onError(err)
			}
			a.Close()
			return
		}
		delay = 0

		if !a.ipAllowed(conn) {
			_ = conn.Close()
			continue
		}

		// Reject sockets over the limit right away, before spending a TLS handshake on them.
		// Sockets still in their handshake count against the limit too.
		a.mu.Lock()
		full := a.closed || a.connectedSockets+a.pending >= a.maxTCPSockets
		if full {
			a.rejected++
		} else {
			a.pending++
		}
		a.mu.Unlock()
		if full {
			_ = conn.Close()
			continue
		}

		if tc, ok := conn.(*tls.Conn); ok {
			// Finish the TLS handshake before the socket counts as connected (like node's
			// 'secureConnection'); Go would otherwise only do it on first use.
			go a.handshake(tc)
			continue
		}
		a.addSocket(conn)
	}
}

// allowedNet is the /bits network around ip (bits4 for IPv4, bits6 for IPv6); with 0 bits or an
// invalid ip it holds only ip itself.
func allowedNet(ip netip.Addr, bits4, bits6 int) netip.Prefix {
	if !ip.IsValid() {
		return netip.Prefix{}
	}
	bits := bits6
	if ip.Is4() {
		bits = bits4
	}
	if bits <= 0 || bits > ip.BitLen() {
		bits = ip.BitLen()
	}
	p, err := ip.Prefix(bits)
	if err != nil {
		return netip.PrefixFrom(ip, ip.BitLen())
	}
	return p
}

// ipAllowed applies the IP check to a newly accepted socket. It runs before the TLS
// handshake, so a rejected socket costs nothing.
func (a *TunnelAgent) ipAllowed(conn net.Conn) bool {
	if a.ipCheck == IPCheckOff || !a.allowedIP.IsValid() {
		return true
	}
	var from netip.Addr
	if ta, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		from = ta.AddrPort().Addr().Unmap()
	}
	if from == a.allowedIP {
		return true
	}
	if a.allowedNet.Contains(from) {
		a.logf("socket from %s, in the tunnel's network %s - accepted", from, a.allowedNet)
		return true
	}
	if a.ipCheck == IPCheckLog {
		log.Printf("[TunnelAgent:%s] socket from unexpected IP %s, outside %s (tunnel opened from %s) - accepted; set TO_TUNNEL_IP_CHECK=true to reject",
			a.clientID, from, a.allowedNet, a.allowedIP)
		return true
	}
	a.mu.Lock()
	a.rejected++
	a.mu.Unlock()
	// debug only: port scanners would otherwise fill the log
	a.logf("rejected socket from unexpected IP %s, outside %s (tunnel opened from %s)", from, a.allowedNet, a.allowedIP)
	return false
}

const handshakeTimeout = 10 * time.Second

func (a *TunnelAgent) handshake(conn *tls.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	defer cancel()
	if err := conn.HandshakeContext(ctx); err != nil {
		a.logf("TLS handshake failed from %s: %v", conn.RemoteAddr(), err)
		a.mu.Lock()
		a.pending--
		a.mu.Unlock()
		_ = conn.Close()
		return
	}
	a.addSocket(conn)
}

// addSocket registers a connected (and handshaken) tunnel socket that has a reserved slot.
func (a *TunnelAgent) addSocket(raw net.Conn) {
	a.mu.Lock()
	a.pending--
	if a.closed {
		a.mu.Unlock()
		_ = raw.Close()
		return
	}

	wasOffline := a.connectedSockets == 0
	a.connectedSockets++
	tc := &trackedConn{Conn: raw, agent: a}
	if a.all == nil {
		a.all = make(map[*trackedConn]struct{})
	}
	a.all[tc] = struct{}{}

	if len(a.waiting) > 0 {
		ch := a.waiting[0]
		a.waiting = a.waiting[1:]
		// Send while holding mu: ch is buffered (cap 1) and was just dequeued, so this never
		// blocks. A waiter whose context ends removes itself under mu and then checks ch, so it
		// either finds this socket there or was never dequeued. Sending after Unlock could put
		// the socket in a channel nobody reads any more, losing its slot for good.
		ch <- connResult{conn: tc}
		a.mu.Unlock()
		if wasOffline && a.onOnline != nil {
			a.onOnline()
		}
		a.logf("handing socket directly to queued request")
		return
	}

	a.available = append(a.available, tc)
	tc.startWatch()
	a.mu.Unlock()

	if wasOffline && a.onOnline != nil {
		a.onOnline()
	}
	a.logf("new tunnel socket from %s", raw.RemoteAddr())
}

// Acquire returns a healthy tunnel connection, waiting until one is connected or ctx is cancelled.
func (a *TunnelAgent) Acquire(ctx context.Context) (net.Conn, error) {
	for {
		a.mu.Lock()
		if a.closed {
			a.mu.Unlock()
			return nil, ErrClosed
		}

		if len(a.available) > 0 {
			tc := a.available[0]
			a.available = a.available[1:]
			a.mu.Unlock()
			if err := tc.stopWatch(); err != nil {
				// the client closed this socket while it was idle; try the next one
				a.logf("dropping dead idle socket: %v", err)
				_ = tc.Close()
				continue
			}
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
			// a socket may have been handed over just before we removed ourselves
			select {
			case res := <-ch:
				if res.conn != nil {
					a.returnIdle(res.conn.(*trackedConn))
				}
			default:
			}
			return nil, ctx.Err()
		}
	}
}

// returnIdle puts an unused socket back in the pool.
func (a *TunnelAgent) returnIdle(tc *trackedConn) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		_ = tc.Close()
		return
	}
	a.available = append(a.available, tc)
	tc.startWatch()
	a.mu.Unlock()
}

// idleSocketDied is called by the watcher when an idle socket was closed by the client
// (or sent unexpected data). It drops the socket so the client can open a new one.
func (a *TunnelAgent) idleSocketDied(tc *trackedConn, err error) {
	a.mu.Lock()
	found := false
	for i, c := range a.available {
		if c == tc {
			a.available = append(a.available[:i], a.available[i+1:]...)
			found = true
			break
		}
	}
	a.mu.Unlock()
	if found {
		a.logf("idle socket closed by client: %v", err)
		_ = tc.Close()
	}
}

func (a *TunnelAgent) releaseTracked(tc *trackedConn) {
	a.mu.Lock()
	a.connectedSockets--
	delete(a.all, tc)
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

// Close shuts down the listener, closes every socket (idle or in use, so a disconnected tunnel
// also ends its running requests and WebSockets), and unblocks waiting callers.
func (a *TunnelAgent) Close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	ln := a.listener
	port := a.port
	conns := make([]*trackedConn, 0, len(a.all))
	for c := range a.all {
		conns = append(conns, c)
	}
	a.available = nil
	waiters := a.waiting
	a.waiting = nil
	a.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
		if a.ports != nil {
			a.ports.release(port)
		}
	}
	// outside mu: Close calls releaseTracked, which takes it
	for _, c := range conns {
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
		"idleSockets":      len(a.available),
		"rejectedSockets":  a.rejected,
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
	watch     chan error // result of the idle watcher; nil when not watched
}

var errUnexpectedData = errors.New("unexpected data from client on idle socket")

// startWatch reads from an idle socket in the background, so a socket the client closes
// while idle is noticed (node did this implicitly). Must be called with agent.mu held.
func (c *trackedConn) startWatch() {
	ch := make(chan error, 1)
	c.watch = ch
	go func() {
		var b [1]byte
		n, err := c.Conn.Read(b[:])
		if n > 0 {
			err = errUnexpectedData
		}
		ch <- err
		if !isTimeout(err) {
			c.agent.idleSocketDied(c, err)
		}
	}()
}

// stopWatch interrupts the idle watcher. It returns nil if the socket is still healthy.
func (c *trackedConn) stopWatch() error {
	if c.watch == nil {
		return nil
	}
	_ = c.Conn.SetReadDeadline(time.Unix(1, 0))
	err := <-c.watch
	c.watch = nil
	_ = c.Conn.SetReadDeadline(time.Time{})
	if isTimeout(err) {
		return nil
	}
	if err == nil {
		err = errUnexpectedData
	}
	return err
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

func (c *trackedConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.Conn.Close()
		c.agent.releaseTracked(c)
	})
	return err
}

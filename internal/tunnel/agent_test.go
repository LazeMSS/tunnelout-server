package tunnel

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"
)

func testTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func dialTLS(t *testing.T, port int) (*tls.Conn, error) {
	return tls.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port), &tls.Config{InsecureSkipVerify: true})
}

func TestAgentIdleSocketsOverTLS(t *testing.T) {
	a := NewTunnelAgent(AgentOptions{ClientID: "t", ListenHost: "127.0.0.1", MaxTCPSockets: 3, Secure: true, TLSConfig: testTLSConfig(t)})
	port, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	var clients []*tls.Conn
	for i := 0; i < 3; i++ {
		c, err := dialTLS(t, port)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		clients = append(clients, c)
	}
	waitFor(t, "3 sockets", func() bool { return a.ConnectedSockets() == 3 })

	// Over the limit: refused before the TLS handshake.
	if c, err := dialTLS(t, port); err == nil {
		c.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Fatal("socket over the limit was not closed")
		}
		c.Close()
	}
	waitFor(t, "rejected count", func() bool { return a.Stats()["rejectedSockets"] == 1 })

	// The client closes two idle sockets: the agent must notice without being asked.
	clients[0].Close()
	clients[1].Close()
	waitFor(t, "dead idle sockets to be dropped", func() bool { return a.ConnectedSockets() == 1 })

	// The remaining socket must still work after its idle watcher was interrupted.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := a.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	clients[2].SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(clients[2], buf); err != nil || string(buf) != "ping" {
		t.Fatalf("client read %q %v", buf, err)
	}
	if _, err := clients[2].Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "pong" {
		t.Fatalf("server read %q %v", buf, err)
	}
}

func TestAgentIPCheck(t *testing.T) {
	cases := []struct {
		name     string
		allowed  string
		bits4    int
		check    IPCheck
		accepted bool
	}{
		{"enforce rejects another ip", "10.9.9.9", 0, IPCheckEnforce, false},
		{"enforce accepts the tunnel's ip", "127.0.0.1", 0, IPCheckEnforce, true},
		{"enforce accepts the tunnel's ip mapped to ipv6", "::ffff:127.0.0.1", 0, IPCheckEnforce, true},
		{"log accepts another ip", "10.9.9.9", 0, IPCheckLog, true},
		{"off accepts another ip", "10.9.9.9", 0, IPCheckOff, true},
		// the test sockets come from 127.0.0.1
		{"enforce accepts the same /24", "127.0.0.9", 24, IPCheckEnforce, true},
		{"enforce accepts the same /16", "127.0.200.9", 16, IPCheckEnforce, true},
		{"enforce rejects outside the /16", "127.1.0.1", 16, IPCheckEnforce, false},
		{"enforce with /32 means the address only", "127.0.0.9", 32, IPCheckEnforce, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := NewTunnelAgent(AgentOptions{ClientID: "t", ListenHost: "127.0.0.1", MaxTCPSockets: 2,
				AllowedIP: netip.MustParseAddr(tc.allowed), AllowedBits4: tc.bits4, IPCheck: tc.check})
			port, err := a.Listen()
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if tc.accepted {
				waitFor(t, "socket to be accepted", func() bool { return a.ConnectedSockets() == 1 })
				return
			}
			waitFor(t, "socket to be rejected", func() bool { return a.Stats()["rejectedSockets"] == 1 })
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := c.Read(make([]byte, 1)); err == nil || isTimeout(err) {
				t.Fatalf("rejected socket was not closed: %v", err)
			}
			if a.ConnectedSockets() != 0 {
				t.Fatal("rejected socket was counted")
			}
		})
	}
}

// A socket handed to a waiting Acquire whose context ends at the same moment must end up
// either with that caller or back in the idle pool, never in limbo (counted but unusable).
func TestAgentHandoffRaceLosesNoSocket(t *testing.T) {
	const n = 400
	a := NewTunnelAgent(AgentOptions{ClientID: "t", ListenHost: "127.0.0.1", MaxTCPSockets: n})
	port, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	var (
		mu   sync.Mutex
		held []net.Conn
		wg   sync.WaitGroup
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(50+i%7*40)*time.Microsecond)
			defer cancel()
			if c, err := a.Acquire(ctx); err == nil {
				mu.Lock()
				held = append(held, c)
				mu.Unlock()
			}
		}(i)
		c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	wg.Wait()
	waitFor(t, "every socket to be held or idle", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(held)+a.Stats()["idleSockets"].(int) == n
	})
}

// flakyListener fails its first Accept calls with err, then accepts normally.
type flakyListener struct {
	net.Listener
	mu    sync.Mutex
	fails int
	err   error
}

func (l *flakyListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.fails > 0 {
		l.fails--
		l.mu.Unlock()
		return nil, l.err
	}
	l.mu.Unlock()
	return l.Listener.Accept()
}

func TestAgentSurvivesTemporaryAcceptErrors(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &flakyListener{Listener: inner, fails: 3, err: &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE)}}
	a := NewTunnelAgent(AgentOptions{ClientID: "t", ListenHost: "127.0.0.1", MaxTCPSockets: 2})
	a.listener = ln
	go a.acceptLoop(ln)
	defer a.Close()

	c, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitFor(t, "socket after temporary accept errors", func() bool { return a.ConnectedSockets() == 1 })
	if a.Closed() {
		t.Fatal("agent closed on a temporary accept error")
	}
}

func TestAgentCloseClosesSocketsInUse(t *testing.T) {
	a := NewTunnelAgent(AgentOptions{ClientID: "t", ListenHost: "127.0.0.1", MaxTCPSockets: 2})
	port, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	waitFor(t, "socket", func() bool { return a.ConnectedSockets() == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	inUse, err := a.Acquire(ctx) // like a running request or WebSocket
	if err != nil {
		t.Fatal(err)
	}
	_ = inUse

	a.Close()
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil || isTimeout(err) {
		t.Fatalf("socket in use was not closed: %v", err)
	}
	if a.ConnectedSockets() != 0 {
		t.Fatalf("%d sockets still counted", a.ConnectedSockets())
	}
}

func TestAgentAcquireSkipsDeadSocket(t *testing.T) {
	a := NewTunnelAgent(AgentOptions{ClientID: "t", ListenHost: "127.0.0.1", MaxTCPSockets: 2})
	port, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	dead, _ := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))
	waitFor(t, "first socket", func() bool { return a.ConnectedSockets() == 1 })
	alive, _ := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))
	defer alive.Close()
	waitFor(t, "second socket", func() bool { return a.ConnectedSockets() == 2 })

	dead.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := a.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("x"))
	buf := make([]byte, 1)
	alive.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := alive.Read(buf); err != nil {
		t.Fatalf("Acquire returned the dead socket: %v", err)
	}
}

func TestAllowedNet(t *testing.T) {
	cases := []struct {
		ip           string
		bits4, bits6 int
		want         string
	}{
		{"37.97.11.18", 16, 48, "37.97.0.0/16"},
		{"37.97.11.18", 24, 48, "37.97.11.0/24"},
		{"37.97.11.18", 0, 48, "37.97.11.18/32"},
		{"37.97.11.18", 40, 48, "37.97.11.18/32"},
		{"2001:db8:1:2::5", 16, 48, "2001:db8:1::/48"},
		{"2001:db8:1:2::5", 16, 0, "2001:db8:1:2::5/128"},
	}
	for _, tc := range cases {
		got := allowedNet(netip.MustParseAddr(tc.ip), tc.bits4, tc.bits6)
		if got.String() != tc.want {
			t.Errorf("allowedNet(%s, %d, %d) = %s, want %s", tc.ip, tc.bits4, tc.bits6, got, tc.want)
		}
	}
	if p := allowedNet(netip.Addr{}, 16, 48); p.IsValid() {
		t.Errorf("an invalid ip gave %s", p)
	}
	// 37.97.53.127 was seen in production next to 37.97.11.18: one NAT pool
	if !allowedNet(netip.MustParseAddr("37.97.11.18"), 16, 48).Contains(netip.MustParseAddr("37.97.53.127")) {
		t.Error("/16 does not cover the NAT pool seen in production")
	}
}

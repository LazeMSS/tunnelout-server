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
	"strconv"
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
	a := NewTunnelAgent(AgentOptions{ClientID: "t", MaxTCPSockets: 3, Secure: true, TLSConfig: testTLSConfig(t)})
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

func TestAgentAcquireSkipsDeadSocket(t *testing.T) {
	a := NewTunnelAgent(AgentOptions{ClientID: "t", MaxTCPSockets: 2})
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

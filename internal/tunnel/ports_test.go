package tunnel

import (
	"net"
	"strconv"
	"testing"
	"time"
)

func TestPortQuarantine(t *testing.T) {
	now := time.Unix(1000, 0)
	q := newPortQuarantine(time.Minute)
	q.now = func() time.Time { return now }

	q.release(4000)
	if !q.held(4000) || q.held(4001) {
		t.Fatal("a freed port must be held, and only that one")
	}
	now = now.Add(59 * time.Second)
	if !q.held(4000) {
		t.Fatal("port released before the hold time ended")
	}
	now = now.Add(time.Second)
	if q.held(4000) {
		t.Fatal("port still held after the hold time")
	}
	q.release(4001) // also drops the expired entry
	if len(q.freed) != 1 {
		t.Fatalf("expired ports are not pruned: %v", q.freed)
	}

	var nilQ *portQuarantine
	nilQ.release(1)
	if nilQ.held(1) {
		t.Fatal("a nil quarantine holds nothing")
	}
}

// holdFirst reports the first n ports it is asked about as held.
type holdFirst struct {
	n     int
	asked []int
	freed []int
}

func (h *holdFirst) held(port int) bool {
	h.asked = append(h.asked, port)
	return len(h.asked) <= h.n
}
func (h *holdFirst) release(port int) { h.freed = append(h.freed, port) }

func TestAgentSkipsHeldPorts(t *testing.T) {
	h := &holdFirst{n: 3}
	a := NewTunnelAgent(AgentOptions{ClientID: "t", ListenHost: "127.0.0.1", ports: h})
	port, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	if len(h.asked) != 4 || port != h.asked[3] {
		t.Fatalf("Listen should skip 3 held ports and use the 4th: asked %v, got %d", h.asked, port)
	}
	seen := map[int]bool{}
	for _, p := range h.asked {
		if seen[p] {
			t.Fatalf("the OS handed out port %d twice: skipped listeners were closed too early", p)
		}
		seen[p] = true
	}
	for _, p := range h.asked[:3] {
		if c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(p)); err == nil {
			c.Close()
			t.Fatalf("skipped port %d is still listening", p)
		}
	}
	a.Close()
	if len(h.freed) != 1 || h.freed[0] != port {
		t.Fatalf("Close must release the tunnel's port %d: %v", port, h.freed)
	}
}

func TestAgentUsesHeldPortAfterMaxTries(t *testing.T) {
	h := &holdFirst{n: 1000}
	a := NewTunnelAgent(AgentOptions{ClientID: "t", ListenHost: "127.0.0.1", ports: h})
	port, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if len(h.asked) != maxPortTries || port != h.asked[maxPortTries-1] {
		t.Fatalf("after %d tries Listen must use the last port: asked %v, got %d", maxPortTries, h.asked, port)
	}
}

// The manager quarantines the port of a removed tunnel.
func TestManagerQuarantinesFreedPort(t *testing.T) {
	m, err := NewClientManager(ManagerOptions{ListenHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := m.NewClient("", "", "", "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	m.RemoveClient(info.ID)
	if !m.ports.held(info.Port) {
		t.Fatalf("port %d of a removed tunnel is not quarantined", info.Port)
	}
}

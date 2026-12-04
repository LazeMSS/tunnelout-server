package tunnel

import (
	"crypto/tls"
	"log"
	"sync"

	"github.com/LazeMSS/tunnelout-go/internal/hri"
)

// ManagerOptions configures a ClientManager.
type ManagerOptions struct {
	MaxSockets int
	Secure     bool
	KeyFile    string
	CertFile   string
	Debug      bool
}

// ClientInfo is returned when a new tunnel is created.
type ClientInfo struct {
	ID           string `json:"id"`
	Port         int    `json:"port"`
	MaxConnCount int    `json:"max_conn_count"`
	URL          string `json:"url"`
	Dashboard    any    `json:"dashboard"`
}

// ClientManager manages active tunnel clients.
type ClientManager struct {
	opts    ManagerOptions
	tlsCert *tls.Certificate

	mu      sync.RWMutex
	clients map[string]*Client
}

// NewClientManager creates a ClientManager and preloads TLS certificates if secure.
func NewClientManager(opts ManagerOptions) (*ClientManager, error) {
	m := &ClientManager{
		opts:    opts,
		clients: make(map[string]*Client),
	}
	if opts.Secure {
		cert, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, err
		}
		m.tlsCert = &cert
	}
	return m, nil
}

// NewClient allocates a new tunnel with the requested ID (or a random one on collision).
func (m *ClientManager) NewClient(id, authUser, authPass, ipAddr, agentName string) (*ClientInfo, error) {
	m.mu.Lock()
	if id == "" || m.clients[id] != nil {
		for {
			candidate := hri.Random()
			if m.clients[candidate] == nil {
				id = candidate
				break
			}
		}
	}

	var client *Client
	agent := NewTunnelAgent(AgentOptions{
		ClientID:      id,
		MaxTCPSockets: m.opts.MaxSockets,
		Secure:        m.opts.Secure,
		TLSCert:       m.tlsCert,
		Debug:         m.opts.Debug,
		OnOnline: func() {
			if client != nil {
				client.MarkOnline()
			}
		},
		OnOffline: func() {
			if client != nil {
				client.MarkOffline()
			}
		},
		OnError: func(err error) {
			log.Printf("[TunnelAgent:%s] error: %v", id, err)
			if client != nil {
				client.Close()
			}
		},
	})

	client = NewClient(ClientOptions{
		ID:        id,
		Agent:     agent,
		AuthUser:  authUser,
		AuthPass:  authPass,
		IPAddr:    ipAddr,
		AgentName: agentName,
		Debug:     m.opts.Debug,
		OnClose: func() {
			m.RemoveClient(id)
		},
	})

	m.clients[id] = client
	m.mu.Unlock()

	port, err := agent.Listen()
	if err != nil {
		m.RemoveClient(id)
		return nil, err
	}

	return &ClientInfo{
		ID:           id,
		Port:         port,
		MaxConnCount: m.opts.MaxSockets,
	}, nil
}

// RemoveClient removes a client from the registry and closes it.
func (m *ClientManager) RemoveClient(id string) {
	m.mu.Lock()
	c, ok := m.clients[id]
	if ok {
		delete(m.clients, id)
	}
	m.mu.Unlock()

	if ok && c != nil {
		c.Close()
	}
}

// Disconnect closes a client if present.
func (m *ClientManager) Disconnect(id string) {
	c := m.GetClient(id)
	if c != nil {
		c.Close()
	}
}

// HasClient returns true if a client with id is active.
func (m *ClientManager) HasClient(id string) bool {
	return m.GetClient(id) != nil
}

// GetClient returns the client for id or nil.
func (m *ClientManager) GetClient(id string) *Client {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.clients[id]
}

// Snapshot returns a shallow copy of all active clients.
func (m *ClientManager) Snapshot() map[string]*Client {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]*Client, len(m.clients))
	for k, v := range m.clients {
		out[k] = v
	}
	return out
}

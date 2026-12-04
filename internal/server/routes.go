package server

import (
	"context"
	"net/http"
	"net/netip"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/LazeMSS/tunnelout-server/internal/tunnel"
)

type tunnelClient = *tunnel.Client

type route struct {
	method  string
	re      *regexp.Regexp
	handler func(w http.ResponseWriter, r *http.Request, params []string)
}

// buildRoutes mirrors the koa-router setup of server.js. The first route whose path and
// method match wins; a path match with another method gives 405; no match at all goes to
// the tunnel creation handler.
func (s *Server) buildRoutes() []route {
	re := regexp.MustCompile
	return []route{
		{"GET", re(`^/favicon\.ico$`), func(w http.ResponseWriter, r *http.Request, _ []string) {
			s.serveDashFile(w, r, "favicon.ico", http.StatusOK, true)
		}},
		{"GET", re(`^` + dashPath + `/gfx/(.*)\.png/?$`), s.handleDashGfx},
		{"GET", re(`^` + dashPath + `/c/([^/]+)/(.*)$`), s.handleClientDash},
		{"GET", re(`^` + dashPath + `/c/(.*)$`), s.handleClientDashRedirect},
		{"GET", re(`^` + dashPath + `(.*)$`), s.handleAdminDash},

		{"GET", re(`^/api/clients/reload/?$`), s.handleClientsReload},
		{"GET", re(`^/api/clients/?$`), s.handleClientsList},
		{"POST", re(`^/api/clients/([^/]+)/?$`), s.handleClientsUpsert},
		{"DELETE", re(`^/api/clients/([^/]+)/?$`), s.handleClientsDelete},

		{"GET", re(`^/api/status/?$`), s.handleStatus},
		{"GET", re(`^/api/whoisip/([^/]+)/?$`), s.handleWhois},
		{"GET", re(`^/api/tunnels/([^/]+)/?$`), s.handleTunnelStatus},
		{"DELETE", re(`^/api/tunnels/([^/]+)/?$`), s.handleTunnelDisconnect},
		{"GET", re(`^/api(.*)$`), func(w http.ResponseWriter, r *http.Request, _ []string) {
			s.errorPage(w, r, http.StatusNotFound)
		}},
	}
}

// app handles everything that is not a request for a tunnel.
func (s *Server) app(w http.ResponseWriter, r *http.Request) {
	method := r.Method
	if method == http.MethodHead {
		method = http.MethodGet
	}
	var allowed []string
	for _, rt := range s.routes {
		m := rt.re.FindStringSubmatch(r.URL.Path)
		if m == nil {
			continue
		}
		if rt.method == method {
			rt.handler(w, r, m[1:])
			return
		}
		allowed = append(allowed, rt.method)
	}
	if len(allowed) > 0 {
		w.Header().Set("Allow", strings.Join(allowed, ", "))
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.handleNewTunnel(w, r)
}

/* [DASHBOARD WEB UI] --------------------------------------------------------------------------- */

func (s *Server) handleDashGfx(w http.ResponseWriter, r *http.Request, p []string) {
	if p[0] == "" {
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	s.serveDashFile(w, r, p[0]+".png", http.StatusOK, true)
}

func (s *Server) handleClientDash(w http.ResponseWriter, r *http.Request, p []string) {
	client := s.manager.GetClient(p[0])
	if client == nil {
		s.debugf("client Dash: %s not found!", p[0])
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	if !s.clientAuth(w, r, client) {
		return
	}
	s.serveDashFile(w, r, p[1], http.StatusOK, true)
}

func (s *Server) handleClientDashRedirect(w http.ResponseWriter, r *http.Request, p []string) {
	if p[0] == "" {
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	http.Redirect(w, r, dashPath+"/c/"+p[0]+"/", http.StatusMovedPermanently)
}

func (s *Server) handleAdminDash(w http.ResponseWriter, r *http.Request, p []string) {
	if !s.adminAuthCheck(w, r) {
		return
	}
	if p[0] == "" {
		http.Redirect(w, r, dashPath+"/", http.StatusMovedPermanently)
		return
	}
	s.serveDashFile(w, r, p[0], http.StatusOK, true)
}

/* [CLIENTS API] ------------------------------------------------------------------------------- */

// apiAuth accepts the API key or the admin login; on failure a response has been written.
func (s *Server) apiAuth(w http.ResponseWriter, r *http.Request) bool {
	return s.apiKeyCheck(r) || s.adminAuthCheck(w, r)
}

func (s *Server) handleClientsReload(w http.ResponseWriter, r *http.Request, _ []string) {
	if !s.clients.enabled() {
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	if !s.apiAuth(w, r) {
		return
	}
	prev := s.clients.count()
	if err := s.clients.load(); err != nil {
		errorJSON(w, http.StatusInternalServerError, "Unable to read/parse the clients file")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"noClient": s.clients.count(), "PrevNoClient": prev})
}

func (s *Server) handleClientsList(w http.ResponseWriter, r *http.Request, _ []string) {
	if !s.clients.enabled() {
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	if !s.apiAuth(w, r) {
		return
	}
	if err := s.clients.load(); err != nil {
		errorJSON(w, http.StatusInternalServerError, "Unable to read/parse the clients file")
		return
	}
	writeJSON(w, http.StatusOK, s.clients.listWithStatus(s.manager.HasClient, s.lastSeen.get))
}

func (s *Server) handleClientsUpsert(w http.ResponseWriter, r *http.Request, p []string) {
	if !s.clients.enabled() {
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	if !s.apiAuth(w, r) {
		return
	}
	hostname := strings.ToLower(path.Base(p[0]))
	if !subdomainRe.MatchString(hostname) || hostname == "api" {
		errorJSON(w, http.StatusBadRequest, "Invalid hostname: use 4-63 lowercase letters, digits and dashes")
		return
	}

	// Require JSON, also for the array form of the clients file that needs no body: a form on
	// another site cannot send this content type, and a cross-site fetch with it needs a CORS
	// preflight this server never allows. Without the check, a page could add a client through
	// the browser's cached admin login (CSRF).
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		errorJSON(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var body map[string]any
	if err := readJSONBody(r, &body); err != nil {
		body = nil
	}

	var status int
	var msg string
	if err := s.clients.modify(func() { status, msg = s.clients.upsert(hostname, body) }); err != nil {
		errorJSON(w, http.StatusInternalServerError, "Unable to read/parse the clients file")
		return
	}
	if status != http.StatusOK {
		s.debugf("API clients add/update %s failed: %s", hostname, msg)
		errorJSON(w, status, msg)
		return
	}
	s.debugf("API clients added: %s", hostname)
	writeJSON(w, http.StatusOK, map[string]string{"status": `Client "` + hostname + `" added`})
}

func (s *Server) handleClientsDelete(w http.ResponseWriter, r *http.Request, p []string) {
	if !s.clients.enabled() {
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	hostname := strings.ToLower(path.Base(p[0]))
	if !s.apiAuth(w, r) {
		return
	}
	var found bool
	var err error
	if loadErr := s.clients.modify(func() { found, err = s.clients.remove(hostname) }); loadErr != nil {
		errorJSON(w, http.StatusInternalServerError, "Unable to read/parse the clients file")
		return
	}
	if !found {
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	if err != nil {
		errorJSON(w, http.StatusInternalServerError, "Failed to write clients file")
		return
	}
	s.manager.Disconnect(hostname)
	writeJSON(w, http.StatusOK, map[string]string{"status": `Client "` + hostname + `" deleted`})
}

/* [STATUS / TUNNEL API] ----------------------------------------------------------------------- */

func (s *Server) handleWhois(w http.ResponseWriter, r *http.Request, p []string) {
	if !s.adminAuthCheck(w, r) {
		return
	}
	addr, err := netip.ParseAddr(p[0])
	if err != nil {
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "whois", addr.String()).Output()
	if err != nil {
		s.debugf("Failed to execute whois lookup: %s: %v", addr, err)
		writeJSON(w, http.StatusOK, map[string]any{"result": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": string(out)})
}

type tunnelBasic struct {
	ID          string `json:"id"`
	Agent       string `json:"agent"`
	IPAdr       string `json:"ip_adr"`
	Auth        bool   `json:"auth"`
	Secure      bool   `json:"secure"`
	Closed      bool   `json:"closed"`
	KeepAlive   bool   `json:"keep_alive"`
	KeepAliveMs int    `json:"keep_alive_ms"`
	LastAct     int64  `json:"lastActivity"`
	ConnectedAt int64  `json:"connected_at"`
	Uptime      int64  `json:"uptime"`
}

func (s *Server) handleTunnelStatus(w http.ResponseWriter, r *http.Request, p []string) {
	client := s.manager.GetClient(p[0])
	if client == nil {
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	if !s.apiKeyCheck(r) && !s.clientAuth(w, r, client) {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Basic tunnelBasic    `json:"basic"`
		Stats map[string]any `json:"stats"`
	}{
		Basic: tunnelBasic{
			ID:          client.ID,
			Agent:       client.AgentName,
			IPAdr:       client.IPAddr,
			Auth:        client.HasAuth(),
			Secure:      client.Agent.Secure(),
			Closed:      client.Agent.Closed(),
			KeepAlive:   true,
			KeepAliveMs: 1000,
			LastAct:     client.LastActivityMillis(),
			ConnectedAt: client.ConnectedAt.UnixMilli(),
			Uptime:      int64(time.Since(client.ConnectedAt).Seconds()),
		},
		Stats: client.Stats(),
	})
}

func (s *Server) handleTunnelDisconnect(w http.ResponseWriter, r *http.Request, p []string) {
	client := s.manager.GetClient(p[0])
	if client == nil {
		s.errorPage(w, r, http.StatusNotFound)
		return
	}
	if !s.apiKeyCheck(r) && !s.clientAuth(w, r, client) {
		return
	}
	s.manager.Disconnect(p[0])
	writeJSON(w, http.StatusOK, map[string]string{"status": `Client "` + p[0] + `" disconnected`})
}

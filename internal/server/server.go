// Package server is the Go port of tunnelout-server's server.js: tunnel creation, the
// admin/client dashboards, the JSON API and routing of requests to the tunnels.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/LazeMSS/tunnelout-server/internal/config"
	"github.com/LazeMSS/tunnelout-server/internal/tunnel"
	"golang.org/x/net/publicsuffix"
)

const dashPath = "/dashboard"

// Server holds all state of a running tunnelout server.
type Server struct {
	cfg       *config.Config
	dash      fs.FS
	manager   *tunnel.ClientManager
	tlsConfig *tls.Config
	clients   *clientStore
	attempts  *loginAttempts // failed client keys on tunnel creation
	// authAttempts counts failed logins (admin, tunnel and tunnel dashboard basic auth, API key).
	// It is separate from attempts so a valid client key cannot reset a password guesser's count.
	authAttempts *loginAttempts
	conns        *connTracker
	lastSeen     *lastSeenStore // nil when off
	startedAt    time.Time
	routes       []route
}

// New creates a server. dash is the dashboard file system (index.html, main.js, ...).
func New(cfg *config.Config, dash fs.FS) (*Server, error) {
	s := &Server{
		cfg:          cfg,
		dash:         dash,
		clients:      newClientStore(cfg.ClientsFile),
		attempts:     newLoginAttempts(),
		authAttempts: newLoginAttempts(),
		conns:        newConnTracker(),
		lastSeen:     newLastSeenStore(cfg.LastSeen, cfg.LastSeenFile, cfg.ClientsFile),
		startedAt:    time.Now(),
	}

	if !cfg.Insecure {
		reloader, err := newCertReloader(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("bad or missing cert files: %w", err)
		}
		s.tlsConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: reloader.GetCertificate,
		}
	}

	ipCheck := tunnel.IPCheckLog
	switch cfg.TunnelIPCheck {
	case "true":
		ipCheck = tunnel.IPCheckEnforce
	case "false":
		ipCheck = tunnel.IPCheckOff
	}
	manager, err := tunnel.NewClientManager(tunnel.ManagerOptions{
		MaxSockets: cfg.MaxSockets,
		Secure:     !cfg.Insecure,
		TLSConfig:  s.tlsConfig,
		Debug:      cfg.Debug,
		IPCheck:    ipCheck,
		IPBits4:    cfg.TunnelIPPrefix4,
		IPBits6:    cfg.TunnelIPPrefix6,
		ListenHost: tunnelListenHost(cfg.IPAddress),
	})
	if err != nil {
		return nil, err
	}
	s.manager = manager
	s.routes = s.buildRoutes()
	return s, nil
}

// tunnelListenHost is where the tunnel ports listen: all addresses (IPv4 and IPv6) unless the
// server is bound to one specific address with --ipaddress.
func tunnelListenHost(ip string) string {
	if ip == "" || ip == "0.0.0.0" {
		return ""
	}
	return ip
}

func (s *Server) debugf(format string, args ...any) {
	if s.cfg.Debug {
		log.Printf(format, args...)
	}
}

func (s *Server) schema() string {
	if s.cfg.Insecure {
		return "http"
	}
	return "https"
}

// Run starts listening and blocks until ctx is cancelled or the listener fails.
func (s *Server) Run(ctx context.Context) error {
	if s.clients.enabled() {
		if err := s.clients.load(); err != nil {
			log.Printf("Initial clients load failed: %v", err)
		}
	}
	go s.attempts.cleanupLoop(ctx)
	go s.authAttempts.cleanupLoop(ctx)
	go s.lastSeenLoop(ctx)

	errLog := log.New(io.Discard, "", 0)
	if s.cfg.Debug {
		errLog = log.Default()
	}
	srv := &http.Server{
		Addr:              net.JoinHostPort(s.cfg.IPAddress, strconv.Itoa(s.cfg.Port)),
		Handler:           s,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          errLog,
	}

	var redir *http.Server
	if !s.cfg.Insecure && !s.cfg.NoHTTPRedir {
		s.debugf("http will be redirected to https")
		redir = &http.Server{
			Addr:              ":80",
			ReadHeaderTimeout: 10 * time.Second,
			ErrorLog:          errLog,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusMovedPermanently)
			}),
		}
		go func() {
			if err := redir.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("http->https redirect server failed: %v", err)
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		var err error
		if s.cfg.Insecure {
			s.debugf("Running insecure server, http, on %s", srv.Addr)
			err = srv.ListenAndServe()
		} else {
			s.debugf("Running secure server, https, on %s using %s, %s", srv.Addr, s.cfg.KeyFile, s.cfg.CertFile)
			srv.TLSConfig = s.tlsConfig
			err = srv.ListenAndServeTLS("", "")
		}
		errCh <- err
	}()
	log.Printf("tunnelout-server %s listening on %s (%s)", config.FullVersion(), srv.Addr, s.schema())

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if redir != nil {
		_ = redir.Shutdown(shutdownCtx)
	}
	s.noteOnline() // the tunnels below are about to close
	for id := range s.manager.Snapshot() {
		s.manager.RemoveClient(id)
	}
	_ = srv.Shutdown(shutdownCtx)
	return nil
}

// ServeHTTP routes a request to a tunnel (by subdomain) or to the main application.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	clientIP := tunnel.RemoteIP(r)
	if host == "" {
		s.debugf("Client(%s) request: missing host name", clientIP)
		http.Error(w, "Host header is required", http.StatusBadRequest)
		return
	}

	// main host request
	if s.cfg.Domain != "" && strings.EqualFold(host, s.cfg.Domain) {
		s.app(w, r)
		return
	}

	clientID := s.clientIDFromHost(host)
	if clientID == "" {
		s.app(w, r)
		return
	}

	client := s.manager.GetClient(clientID)
	if client == nil {
		// The 404 page needs its logo and favicon from this host too
		if m := gfxPathRe.FindStringSubmatch(r.URL.Path); m != nil {
			if s.serveDashFile(w, r, m[1]+".png", http.StatusOK, false) {
				return
			}
		} else if r.URL.Path == "/favicon.ico" {
			if s.serveDashFile(w, r, "favicon.ico", http.StatusOK, false) {
				return
			}
		}
		s.debugf("Client(%s) request: %q client not found!", clientIP, clientID)
		s.errorPage(w, r, http.StatusNotFound)
		return
	}

	// Basic auth needed for this tunnel (also for websocket upgrades)
	if client.HasAuth() {
		header := r.Header.Get("Authorization")
		if header != "" && s.authAttempts.blocked(clientIP) {
			s.tooManyLogins(w, r)
			return
		}
		if !basicAuthMatches(header, client.AuthUser, client.AuthPass) {
			// The 401 page needs its graphics without auth
			if m := gfxPathRe.FindStringSubmatch(r.URL.Path); m != nil {
				if s.serveDashFile(w, r, m[1]+".png", http.StatusOK, false) {
					return
				}
			}
			if header != "" {
				s.authAttempts.fail(clientIP)
			}
			s.debugf("Client(%s) request: auth missing! for %s", clientIP, r.URL.RequestURI())
			s.requestAuth(w, r)
			return
		}
	}

	s.debugf("Client(%s) request: %s:%s", clientIP, clientID, r.URL.RequestURI())
	client.HandleRequest(w, r)
}

// clientIDFromHost returns the subdomain part of host, or "" if there is none.
// With --domain set, the subdomain is what precedes that domain; otherwise the public
// suffix list decides what the registrable domain is (like tldjs did).
func (s *Server) clientIDFromHost(host string) string {
	hostname := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostname = h
	}
	hostname = strings.TrimSuffix(strings.ToLower(hostname), ".")
	if hostname == "" {
		return ""
	}
	if _, err := netip.ParseAddr(strings.Trim(hostname, "[]")); err == nil {
		return ""
	}

	if s.cfg.Domain != "" {
		domain := strings.ToLower(s.cfg.Domain)
		if h, _, err := net.SplitHostPort(domain); err == nil {
			domain = h
		}
		if hostname == domain {
			return ""
		}
		if strings.HasSuffix(hostname, "."+domain) {
			return strings.TrimSuffix(hostname, "."+domain)
		}
	}

	etld1, err := publicsuffix.EffectiveTLDPlusOne(hostname)
	if err != nil || etld1 == hostname {
		return ""
	}
	return strings.TrimSuffix(hostname, "."+etld1)
}

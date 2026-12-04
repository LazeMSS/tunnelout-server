package server

import (
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/LazeMSS/tunnelout-server/internal/config"
	"github.com/LazeMSS/tunnelout-server/internal/hri"
	"github.com/LazeMSS/tunnelout-server/internal/tunnel"
)

var subdomainRe = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9-]{4,63}[a-z0-9]|[a-z0-9]{4,63})$`)

// handleNewTunnel is the tunnel creation endpoint: GET /?new or GET /<subdomain>.
func (s *Server) handleNewTunnel(w http.ResponseWriter, r *http.Request) {
	reqPath := r.URL.Path
	parts := strings.Split(reqPath, "/")

	if (!r.URL.Query().Has("new") && reqPath == "/") || len(parts) != 2 || parts[1] == "favicon.ico" || parts[1] == "robots.txt" {
		s.debugf("New endpoint: Non handled request")
		if s.cfg.Landing != "" {
			http.Redirect(w, r, s.cfg.Landing, http.StatusFound)
			return
		}
		s.errorPage(w, r, http.StatusNotFound)
		return
	}

	// Validate client agent
	clientAgent := r.Header.Get("User-Agent")
	if clientAgent == "" {
		clientAgent = "unknown"
	}
	if s.cfg.ClientValid != "" && !strings.HasPrefix(clientAgent, s.cfg.ClientValid) {
		s.debugf("New endpoint: Invalid agent %s != %s", clientAgent, s.cfg.ClientValid)
		w.Header().Set("Location", s.cfg.Landing)
		errorJSON(w, http.StatusTemporaryRedirect, "Invalid client agent: "+clientAgent)
		return
	}

	ip := tunnel.RemoteIP(r)

	// Check backoff
	if s.attempts.blocked(ip) {
		s.debugf("New endpoint: Client blocked due to too many failed attempts: %s", ip)
		errorJSON(w, http.StatusTooManyRequests, "Too many failed attempts. Please wait.")
		return
	}

	// Check against the clients list and headers + public server or not
	cKey := r.Header.Get("X-Client-Key")
	clientReqHostName, keyValid := s.clients.lookup(cKey)
	if !keyValid {
		if cKey != "" && s.clients.enabled() {
			// Only log the first chars of the key - it could be a mistyped real key
			log.Printf("checkClientHeaderLogin: client %q not found/failed. Client IP: %s, public server: %v", maskKey(cKey), ip, s.cfg.PublicServer)
		}
		if !s.cfg.PublicServer {
			s.attempts.fail(ip)
			errorJSON(w, http.StatusForbidden, "Invalid or missing x-client-key header")
			return
		}
		cKey = ""
		clientReqHostName = ""
	}
	s.attempts.success(ip)

	reqHostname := ""
	// classic method first: /<subdomain>
	if reqPath != "/" {
		reqHostname = parts[1]
		if !subdomainRe.MatchString(reqHostname) {
			s.debugf("New endpoint: Invalid subdomain requested, %q", reqHostname)
			errorJSON(w, http.StatusForbidden, "Invalid subdomain. Subdomains must be lowercase and between 4 and 63 alphanumeric characters.")
			return
		}
		// Do we allow the client to override the hostname from the file
		if !s.cfg.ClientOverride && clientReqHostName != "" && reqHostname != clientReqHostName {
			s.debugf("New endpoint: Client requested %q - but override is not allowed, so serving %q", reqHostname, clientReqHostName)
			reqHostname = clientReqHostName
		}
	}
	if reqHostname == "" {
		if clientReqHostName != "" {
			reqHostname = clientReqHostName
		} else {
			reqHostname = hri.Random()
		}
	}

	if strings.EqualFold(reqHostname, "api") {
		errorJSON(w, http.StatusForbidden, `"api" is not allowed as hostname`)
		return
	}

	// A reserved name that is already connected: fail instead of handing out a random name
	if clientReqHostName != "" && s.manager.HasClient(reqHostname) && !s.cfg.ClientOverride {
		s.debugf("Subdomain %q is already in use", clientReqHostName)
		errorJSON(w, http.StatusConflict, fmt.Sprintf("Subdomain %q is already in use.", clientReqHostName))
		return
	}

	// Limit the number of tunnels per client key
	if cKey != "" {
		active := s.conns.active(cKey, s.manager.HasClient)
		if max := s.cfg.MaxClientConnections; max > 0 && len(active) >= max {
			kick := ""
			if s.cfg.KickSameIP {
				for _, id := range active {
					if c := s.manager.GetClient(id); c != nil && c.IPAddr == ip {
						kick = id
						break
					}
				}
			}
			if kick == "" {
				s.debugf("%s has %d active connections - max allowed is %d. Exiting", maskKey(cKey), len(active), max)
				errorJSON(w, http.StatusNotAcceptable, fmt.Sprintf("Your client account has exhausted the maximum number of connections/tunnels: %d", max))
				return
			}
			s.debugf("%s has %d active connections - max allowed is %d. Kicking %q", maskKey(cKey), len(active), max, kick)
			s.manager.Disconnect(kick)
		}
	}

	// Basic auth for the tunnel if requested
	authUser, authPass := r.Header.Get("X-Authuser"), r.Header.Get("X-Authpass")
	if authUser == "" || authPass == "" {
		authUser, authPass = "", ""
	}

	info, err := s.manager.NewClient(reqHostname, authUser, authPass, ip, clientAgent)
	if err != nil {
		log.Printf("Failed to create tunnel %q: %v", reqHostname, err)
		errorJSON(w, http.StatusInternalServerError, "Unable to create tunnel")
		return
	}
	if info.ID == reqHostname {
		s.debugf("New endpoint: Made new client with the requested id: %q", info.ID)
	} else {
		s.debugf("New endpoint: Made new client with random id: %q", info.ID)
	}
	if cKey != "" {
		s.conns.add(cKey, info.ID)
	}
	if s.lastSeen != nil && clientReqHostName != "" {
		// noted now too, so a tunnel that is online for less than a minute is not missed
		s.lastSeen.note([]string{info.ID}, s.clients.reservedHostnames(), time.Now())
	}

	// The client validates against this header
	w.Header().Set("Server", config.ServerHeader)

	info.URL = s.schema() + "://" + info.ID + "." + r.Host
	if authUser != "" {
		info.Dashboard = s.schema() + "://" + r.Host + dashPath + "/c/" + info.ID + "/"
	} else {
		info.Dashboard = false
	}
	writeJSON(w, http.StatusOK, info)
}

func maskKey(k string) string {
	if len(k) > 4 {
		k = k[:4]
	}
	return k + "..."
}

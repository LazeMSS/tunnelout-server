package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/LazeMSS/tunnelout-server/internal/tunnel"
)

var gfxPathRe = regexp.MustCompile(`^` + dashPath + `/gfx/([\w-]+)\.png$`)

var mimeTypes = map[string]string{
	".gif":  "image/gif",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".jpe":  "image/jpeg",
	".png":  "image/png",
	".ico":  "image/x-icon",
	".css":  "text/css; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".json": "application/json",
	".html": "text/html; charset=utf-8",
	".htm":  "text/html; charset=utf-8",
	".svg":  "image/svg+xml",
}

// serveDashFile serves one file from the dashboard folder (only its base name is used).
// HTML files get the site placeholders replaced. If the file is missing and notFoundPage is
// set the 404 page is served; the return value tells whether the file was found.
func (s *Server) serveDashFile(w http.ResponseWriter, r *http.Request, name string, status int, notFoundPage bool) bool {
	if name == "" || name == "/" {
		name = "index.html"
	}
	name = path.Base(name)
	if name == "." || name == "/" || name == ".." {
		name = "index.html"
	}

	data, err := fs.ReadFile(s.dash, name)
	if err != nil {
		s.debugf("webserveFile: %s not found on server!", name)
		if notFoundPage {
			if name == "404.html" {
				http.Error(w, "404 Not Found", http.StatusNotFound)
			} else {
				s.errorPage(w, r, http.StatusNotFound)
			}
		}
		return false
	}

	ext := strings.ToLower(path.Ext(name))
	ctype, ok := mimeTypes[ext]
	if !ok {
		if ctype = mime.TypeByExtension(ext); ctype == "" {
			ctype = "text/html; charset=utf-8"
		}
	}
	w.Header().Set("Content-Type", ctype)

	if ext == ".html" || ext == ".htm" {
		data = []byte(s.htmlReplacer(string(data)))
		w.Header().Set("Content-Security-Policy", dashCSP(name))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	return true
}

// dashCSP is the Content-Security-Policy for a dashboard HTML page. The dashboard runs only
// its own script and styles; the error pages carry their style inline and run no script.
// Images may come from anywhere, since the logo and favicons are configurable URLs.
func dashCSP(name string) string {
	style := "'self'"
	if name != "index.html" {
		style = "'unsafe-inline'"
	}
	return "default-src 'none'; script-src 'self'; style-src " + style + "; img-src 'self' data: https: http:; " +
		"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
}

// htmlReplacer fills in the site placeholders, HTML-escaped: they land in text and attributes.
func (s *Server) htmlReplacer(content string) string {
	return strings.NewReplacer(
		"_LOGOURL_", html.EscapeString(s.cfg.LogoURL),
		"_SITETITLE_", html.EscapeString(s.cfg.SiteTitle),
		"_FAVICONPNG_", html.EscapeString(s.cfg.SiteFaviconPNG),
		"_FAVICON_", html.EscapeString(s.cfg.SiteFavicon),
	).Replace(content)
}

// errorPage serves 401.html / 404.html etc. with the given status code.
func (s *Server) errorPage(w http.ResponseWriter, r *http.Request, code int) {
	s.serveDashFile(w, r, strconv.Itoa(code)+".html", code, true)
}

func (s *Server) requestAuth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("WWW-Authenticate", `Basic realm="tunnelOut"`)
	s.errorPage(w, r, http.StatusUnauthorized)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func errorJSON(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"errorMsg": msg})
}

func readJSONBody(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

/* [AUTH] ------------------------------------------------------------------------------------------ */

// constEq compares two secrets in constant time. ConstantTimeCompare returns early when the
// lengths differ, which would reveal the secret's length; comparing hashes avoids that.
func constEq(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// basicAuthMatches checks a "Basic base64(user:pass)" header value.
func basicAuthMatches(header, user, pass string) bool {
	if header == "" || user == "" || pass == "" {
		return false
	}
	_, enc, ok := strings.Cut(header, " ")
	if !ok {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(enc))
	if err != nil {
		return false
	}
	u, p, ok := strings.Cut(string(raw), ":")
	if !ok {
		return false
	}
	// evaluate both to keep the timing independent of which part is wrong
	uOK, pOK := constEq(u, user), constEq(p, pass)
	return uOK && pOK
}

// apiKeyCheck validates the x-api-key header or an "Authorization: Bearer <key>" header.
// A wrong key counts as a failed login.
func (s *Server) apiKeyCheck(r *http.Request) bool {
	key := s.cfg.APIKey
	if key == "" || key == "false" {
		return false
	}
	chk := r.Header.Get("X-Api-Key")
	if chk == "" {
		if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			chk = bearer
		}
	}
	if chk == "" {
		return false
	}
	ip := tunnel.RemoteIP(r)
	if s.authAttempts.blocked(ip) {
		return false
	}
	if constEq(chk, key) {
		s.debugf("apiKeyCheck: API auth: APPROVED")
		return true
	}
	s.authAttempts.fail(ip)
	return false
}

// tooManyLogins answers a request from an IP that is blocked after too many failed logins.
func (s *Server) tooManyLogins(w http.ResponseWriter, r *http.Request) {
	s.debugf("Login blocked for %s: too many failed attempts", tunnel.RemoteIP(r))
	w.Header().Set("Retry-After", strconv.Itoa(int(loginBlockTime.Seconds())))
	errorJSON(w, http.StatusTooManyRequests, "Too many failed logins. Please wait.")
}

// adminCredsOK reports whether the request carries the admin login. It does not count failures.
func (s *Server) adminCredsOK(r *http.Request) bool {
	if s.cfg.DashboardUser == "" || s.cfg.DashboardPass == "" {
		return false
	}
	return basicAuthMatches(r.Header.Get("Authorization"), s.cfg.DashboardUser, s.cfg.DashboardPass)
}

// setAuthTypeCookie tells the dashboard script which login was used. The script reads it, so it
// cannot be HttpOnly; it is Secure when the server runs https.
func (s *Server) setAuthTypeCookie(w http.ResponseWriter, value string) {
	http.SetCookie(w, &http.Cookie{Name: "authType", Value: value, Path: "/", SameSite: http.SameSiteLaxMode,
		Secure: !s.cfg.Insecure})
}

// adminAuthCheck validates the admin dashboard login. A wrong login counts as a failed attempt,
// and an IP with too many is blocked for a while. On failure a response (401 login prompt,
// 404 or 429) has been written.
func (s *Server) adminAuthCheck(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") == "" {
		s.requestAuth(w, r)
		return false
	}
	if s.cfg.DashboardUser == "" || s.cfg.DashboardPass == "" {
		s.debugf("adminAuthCheck: no dashboard user/pass configured")
		s.errorPage(w, r, http.StatusNotFound)
		return false
	}
	ip := tunnel.RemoteIP(r)
	if s.authAttempts.blocked(ip) {
		s.tooManyLogins(w, r)
		return false
	}
	if !s.adminCredsOK(r) {
		s.authAttempts.fail(ip)
		s.requestAuth(w, r)
		return false
	}
	s.authAttempts.success(ip)
	s.setAuthTypeCookie(w, "admin")
	return true
}

// clientAuth validates the login for a tunnel's dashboard (admin is always allowed).
// On failure a response has been written.
func (s *Server) clientAuth(w http.ResponseWriter, r *http.Request, c tunnelClient) bool {
	header := r.Header.Get("Authorization")
	if header == "" {
		s.requestAuth(w, r)
		return false
	}
	ip := tunnel.RemoteIP(r)
	if s.authAttempts.blocked(ip) {
		s.tooManyLogins(w, r)
		return false
	}
	if s.adminCredsOK(r) {
		s.authAttempts.success(ip)
		s.setAuthTypeCookie(w, "admin")
		return true
	}
	if !c.HasAuth() {
		s.errorPage(w, r, http.StatusNotFound)
		return false
	}
	if !basicAuthMatches(header, c.AuthUser, c.AuthPass) {
		s.authAttempts.fail(ip)
		s.requestAuth(w, r)
		return false
	}
	// No success() here: the tunnel login is shared with visitors, and resetting the count on
	// it would let anyone who knows it keep guessing the admin password.
	s.setAuthTypeCookie(w, "client")
	return true
}

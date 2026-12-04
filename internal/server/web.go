package server

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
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
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	return true
}

func (s *Server) htmlReplacer(content string) string {
	return strings.NewReplacer(
		"_LOGOURL_", s.cfg.LogoURL,
		"_SITETITLE_", s.cfg.SiteTitle,
		"_FAVICONPNG_", s.cfg.SiteFaviconPNG,
		"_FAVICON_", s.cfg.SiteFavicon,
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

func constEq(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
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
func (s *Server) apiKeyCheck(r *http.Request) bool {
	key := s.cfg.APIKey
	if key == "" || key == "false" {
		return false
	}
	chk := r.Header.Get("X-Api-Key")
	if chk == "" {
		chk = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if chk != "" && constEq(chk, key) {
		s.debugf("apiKeyCheck: API auth: APPROVED")
		return true
	}
	return false
}

func setAuthTypeCookie(w http.ResponseWriter, value string) {
	http.SetCookie(w, &http.Cookie{Name: "authType", Value: value, Path: "/", SameSite: http.SameSiteLaxMode})
}

// adminAuthCheck validates the admin dashboard login. When prompt is set and the check fails,
// a response (401 login prompt or 404) has been written.
func (s *Server) adminAuthCheck(w http.ResponseWriter, r *http.Request, prompt bool) bool {
	header := r.Header.Get("Authorization")
	if header == "" {
		if prompt {
			s.requestAuth(w, r)
		}
		return false
	}
	if s.cfg.DashboardUser == "" || s.cfg.DashboardPass == "" {
		s.debugf("adminAuthCheck: no dashboard user/pass configured")
		if prompt {
			s.errorPage(w, r, http.StatusNotFound)
		}
		return false
	}
	if !basicAuthMatches(header, s.cfg.DashboardUser, s.cfg.DashboardPass) {
		if prompt {
			s.requestAuth(w, r)
		}
		return false
	}
	setAuthTypeCookie(w, "admin")
	return true
}

// clientAuth validates the login for a tunnel's dashboard (admin is always allowed).
// On failure a response has been written.
func (s *Server) clientAuth(w http.ResponseWriter, r *http.Request, c tunnelClient) bool {
	if r.Header.Get("Authorization") == "" {
		s.requestAuth(w, r)
		return false
	}
	if s.adminAuthCheck(w, r, false) {
		return true
	}
	if !c.HasAuth() {
		s.errorPage(w, r, http.StatusNotFound)
		return false
	}
	if !basicAuthMatches(r.Header.Get("Authorization"), c.AuthUser, c.AuthPass) {
		s.requestAuth(w, r)
		return false
	}
	setAuthTypeCookie(w, "client")
	return true
}

func millis(t time.Time) int64 { return t.UnixMilli() }

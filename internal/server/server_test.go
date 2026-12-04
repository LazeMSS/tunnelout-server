package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LazeMSS/tunnelout-server/internal/config"
)

const (
	testDomain = "tunnel.test"
	testKey    = "SECRETKEY1"
	testAPIKey = "apikey-123"
	dashUser   = "admin"
	dashPass   = "abcDEF12!x"
)

type testEnv struct {
	t           *testing.T
	srv         *Server
	http        *httptest.Server
	clientsFile string
}

func newTestEnv(t *testing.T, mutate func(*config.Config)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	clientsFile := filepath.Join(dir, "clients.json")
	if err := os.WriteFile(clientsFile, []byte(`{"`+testKey+`": "myhost1", "OTHERKEY": {"hostname": "other1", "note": "x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Port: 1, IPAddress: "127.0.0.1", Domain: testDomain, MaxSockets: 4,
		Landing: "https://example.com/", ClientValid: "tunnelout", Insecure: true,
		ClientsFile: clientsFile, MaxClientConnections: 1, APIKey: testAPIKey,
		DashboardUser: dashUser, DashboardPass: dashPass, SiteTitle: "MyTitle",
		SiteFavicon: "favicon.ico", SiteFaviconPNG: "/dashboard/gfx/favicon-32x32.png", LogoURL: "/dashboard/gfx/logo.png",
	}
	if mutate != nil {
		mutate(cfg)
	}
	s, err := New(cfg, os.DirFS("../../dashboard"))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s)
	t.Cleanup(func() {
		for id := range s.manager.Snapshot() {
			s.manager.RemoveClient(id)
		}
		ts.Close()
	})
	return &testEnv{t: t, srv: s, http: ts, clientsFile: clientsFile}
}

// do sends a request to the test server with the given Host header.
func (e *testEnv) do(method, host, path string, hdr map[string]string, body io.Reader) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.http.URL+path, body)
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// openTunnel requests a tunnel and connects `sockets` tunnel sockets that pipe to backend.
func (e *testEnv) openTunnel(path string, hdr map[string]string, backend string, sockets int) map[string]any {
	e.t.Helper()
	h := map[string]string{"User-Agent": "tunnelout/1.0"}
	for k, v := range hdr {
		h[k] = v
	}
	resp := e.do("GET", testDomain, path, h, nil)
	body := readBody(e.t, resp)
	if resp.StatusCode != 200 {
		e.t.Fatalf("tunnel creation failed: %d %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Server"); got != config.ServerHeader {
		e.t.Fatalf("server header = %q", got)
	}
	var info map[string]any
	_ = json.Unmarshal([]byte(body), &info)
	port := int(info["port"].(float64))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < sockets; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				tc, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
				if err != nil {
					return
				}
				bc, err := net.Dial("tcp", backend)
				if err != nil {
					tc.Close()
					return
				}
				done := make(chan struct{}, 2)
				go func() { io.Copy(bc, tc); done <- struct{}{} }()
				go func() { io.Copy(tc, bc); done <- struct{}{} }()
				<-done
				tc.Close()
				bc.Close()
			}
		}()
	}
	e.t.Cleanup(func() { close(stop) })
	// wait until the sockets are connected
	id := info["id"].(string)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c := e.srv.manager.GetClient(id); c != nil && c.Agent.ConnectedSockets() == sockets {
			return info
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("tunnel sockets did not connect")
	return nil
}

func newBackend(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/headers", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"xff": r.Header.Get("X-Forwarded-For"), "real": r.Header.Get("X-Real-IP"), "host": r.Host,
			"proto": r.Header.Get("X-Forwarded-Proto"), "fhost": r.Header.Get("X-Forwarded-Host"),
		})
	})
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(1500 * time.Millisecond)
		io.WriteString(w, "data: second\n\n")
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: %s\r\nConnection: Upgrade\r\nX-Seen-Real-IP: %s\r\n\r\n", r.Header.Get("Upgrade"), r.Header.Get("X-Real-IP"))
		brw.Flush()
		io.Copy(conn, brw) // echo
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func backendAddr(ts *httptest.Server) string { return strings.TrimPrefix(ts.URL, "http://") }

func basic(u, p string) string {
	req, _ := http.NewRequest("GET", "/", nil)
	req.SetBasicAuth(u, p)
	return req.Header.Get("Authorization")
}

func TestTunnelProxying(t *testing.T) {
	e := newTestEnv(t, nil)
	be := newBackend(t)
	info := e.openTunnel("/?new", map[string]string{"X-Client-Key": testKey}, backendAddr(be), 2)
	if info["id"] != "myhost1" {
		t.Fatalf("expected reserved hostname myhost1, got %v", info["id"])
	}
	if info["url"] != "http://myhost1."+testDomain {
		t.Fatalf("url = %v", info["url"])
	}
	host := "myhost1." + testDomain

	t.Run("forwarded headers cannot be spoofed", func(t *testing.T) {
		resp := e.do("GET", host, "/headers", map[string]string{"X-Forwarded-For": "6.6.6.6", "X-Real-IP": "7.7.7.7",
			"X-Forwarded-Proto": "https", "X-Forwarded-Host": "evil.example"}, nil)
		var got map[string]string
		json.Unmarshal([]byte(readBody(t, resp)), &got)
		if got["xff"] != "6.6.6.6, 127.0.0.1" || got["real"] != "127.0.0.1" || got["host"] != host ||
			got["proto"] != "http" || got["fhost"] != host {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("streaming is not buffered", func(t *testing.T) {
		start := time.Now()
		resp := e.do("GET", host, "/stream", nil, nil)
		defer resp.Body.Close()
		line, err := bufio.NewReader(resp.Body).ReadString('\n')
		if err != nil || line != "data: first\n" {
			t.Fatalf("line %q err %v", line, err)
		}
		if el := time.Since(start); el > time.Second {
			t.Fatalf("first event took %v - response is buffered", el)
		}
	})

	t.Run("websocket style upgrade", func(t *testing.T) {
		conn, err := net.Dial("tcp", backendAddr(e.http))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: echo\r\nX-Real-IP: 9.9.9.9\r\n\r\n", host)
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != 101 {
			t.Fatalf("resp %v err %v", resp, err)
		}
		if ip := resp.Header.Get("X-Seen-Real-IP"); ip != "127.0.0.1" {
			t.Fatalf("backend saw X-Real-IP %q", ip)
		}
		io.WriteString(conn, "ping")
		buf := make([]byte, 4)
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
			t.Fatalf("echo %q err %v", buf, err)
		}
	})

	t.Run("unknown subdomain gives 404", func(t *testing.T) {
		resp := e.do("GET", "nope1."+testDomain, "/", nil, nil)
		if readBody(t, resp); resp.StatusCode != 404 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		// but the 404 page's logo and favicon load from the same host
		for _, p := range []string{"/dashboard/gfx/logo.png", "/favicon.ico"} {
			resp = e.do("GET", "nope1."+testDomain, p, nil, nil)
			if readBody(t, resp); resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
				t.Fatalf("%s: %d %s", p, resp.StatusCode, resp.Header.Get("Content-Type"))
			}
		}
		resp = e.do("GET", "nope1."+testDomain, "/dashboard/gfx/nothing.png", nil, nil)
		if readBody(t, resp); resp.StatusCode != 404 {
			t.Fatalf("missing gfx: %d", resp.StatusCode)
		}
	})

	t.Run("reserved hostname in use gives 409 or 406", func(t *testing.T) {
		resp := e.do("GET", testDomain, "/?new", map[string]string{"User-Agent": "tunnelout/1.0", "X-Client-Key": testKey}, nil)
		if readBody(t, resp); resp.StatusCode != 409 {
			t.Fatalf("status %d", resp.StatusCode)
		}
	})

	t.Run("request log hides cookies and credentials", func(t *testing.T) {
		readBody(t, e.do("GET", host, "/headers", map[string]string{
			"Cookie": "session=SECRETCOOKIE", "Authorization": "Bearer SECRETTOKEN"}, nil))
		resp := e.do("GET", testDomain, "/api/tunnels/myhost1", map[string]string{"X-Api-Key": testAPIKey}, nil)
		body := readBody(t, resp)
		if strings.Contains(body, "SECRETCOOKIE") || strings.Contains(body, "SECRETTOKEN") ||
			!strings.Contains(body, `"cookie":"[redacted]"`) || !strings.Contains(body, `"authorization":"[redacted]"`) {
			t.Fatalf("status %d body %s", resp.StatusCode, body)
		}
	})

	t.Run("tunnel status api", func(t *testing.T) {
		resp := e.do("GET", testDomain, "/api/tunnels/myhost1", map[string]string{"X-Api-Key": testAPIKey}, nil)
		body := readBody(t, resp)
		if resp.StatusCode != 200 || !strings.Contains(body, `"last10request":[{`) || !strings.Contains(body, `"ip":"127.0.0.1"`) {
			t.Fatalf("status %d body %s", resp.StatusCode, body)
		}
	})

	t.Run("status api lists the tunnel", func(t *testing.T) {
		resp := e.do("GET", testDomain, "/api/status", map[string]string{"Authorization": basic(dashUser, dashPass)}, nil)
		body := readBody(t, resp)
		if resp.StatusCode != 200 || !strings.Contains(body, `"myhost1":{"ip_adr":"127.0.0.1"`) || strings.Contains(body, dashPass) || strings.Contains(body, testAPIKey) ||
			!strings.Contains(body, `"sockets":`) || !strings.Contains(body, `"requests":`) {
			t.Fatalf("status %d body %s", resp.StatusCode, body)
		}
	})
}

// After ordinary requests every tunnel socket sits idle in the tunnel's HTTP transport. An
// upgrade request uses another connection pool there (HTTP/1 only), so it could not reuse them
// and waited for a free socket forever: browsers' WebSockets never opened after a page load.
func TestWebSocketAfterRequestsGetsASocket(t *testing.T) {
	e := newTestEnv(t, nil)
	be := newBackend(t)
	e.openTunnel("/?new", map[string]string{"X-Client-Key": testKey}, backendAddr(be), 3)
	host := "myhost1." + testDomain

	// Each round loads "a page" with parallel requests, so every free socket ends up in the
	// transport's idle pool, and then opens a WebSocket that stays open, like a browser tab.
	for round := 0; round < 2; round++ {
		var wg sync.WaitGroup
		for i := 0; i < 3-round; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				readBody(t, e.do("GET", host, "/stream", nil, nil))
			}()
		}
		wg.Wait()

		conn, err := net.Dial("tcp", backendAddr(e.http))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		// "websocket" matters: Go only uses the separate HTTP/1 pool for that upgrade
		fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", host)
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != 101 || resp.Header.Get("Upgrade") != "websocket" {
			t.Fatalf("round %d: upgrade after ordinary requests: resp %v err %v", round, resp, err)
		}
		io.WriteString(conn, "ping")
		buf := make([]byte, 4)
		if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
			t.Fatalf("round %d: echo %q err %v", round, buf, err)
		}
	}

	// The third socket still serves ordinary requests while both WebSockets are open.
	if resp := e.do("GET", host, "/headers", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("request after the websockets: %d", resp.StatusCode)
	}
}

func TestFailedLoginsAreBlocked(t *testing.T) {
	admin := func(pass string) map[string]string {
		return map[string]string{"Authorization": basic(dashUser, pass)}
	}

	t.Run("admin login", func(t *testing.T) {
		e := newTestEnv(t, nil)
		for i := 0; i < maxFailedLogins+1; i++ {
			if resp := e.do("GET", testDomain, "/api/status", admin("wrong"), nil); resp.StatusCode != 401 {
				t.Fatalf("attempt %d: status %d", i+1, resp.StatusCode)
			}
		}
		// blocked now, even with the right password
		resp := e.do("GET", testDomain, "/api/status", admin(dashPass), nil)
		if readBody(t, resp); resp.StatusCode != 429 {
			t.Fatalf("status %d after too many failures", resp.StatusCode)
		}
	})

	t.Run("api key", func(t *testing.T) {
		e := newTestEnv(t, nil)
		for i := 0; i < maxFailedLogins+1; i++ {
			readBody(t, e.do("GET", testDomain, "/api/clients/", map[string]string{"X-Api-Key": "wrong"}, nil))
		}
		resp := e.do("GET", testDomain, "/api/clients/", map[string]string{"X-Api-Key": testAPIKey}, nil)
		if readBody(t, resp); resp.StatusCode == 200 {
			t.Fatal("api key still accepted after too many failures")
		}
	})

	t.Run("tunnel login", func(t *testing.T) {
		e := newTestEnv(t, nil)
		be := newBackend(t)
		e.openTunnel("/?new", map[string]string{"X-Client-Key": testKey, "X-Authuser": "visitor", "X-Authpass": "tunnelpw"}, backendAddr(be), 1)
		host := "myhost1." + testDomain

		// The right tunnel login on the tunnel dashboard API is not counted as a failed admin login.
		for i := 0; i < maxFailedLogins+2; i++ {
			resp := e.do("GET", testDomain, "/api/tunnels/myhost1", map[string]string{"Authorization": basic("visitor", "tunnelpw")}, nil)
			if readBody(t, resp); resp.StatusCode != 200 {
				t.Fatalf("tunnel dashboard login %d: status %d", i+1, resp.StatusCode)
			}
		}
		// A browser's first request without credentials is not a failure.
		for i := 0; i < maxFailedLogins+2; i++ {
			if resp := e.do("GET", host, "/headers", nil, nil); resp.StatusCode != 401 {
				t.Fatalf("no credentials: status %d", resp.StatusCode)
			}
		}
		for i := 0; i < maxFailedLogins+1; i++ {
			readBody(t, e.do("GET", host, "/headers", map[string]string{"Authorization": basic("visitor", "wrong")}, nil))
		}
		resp := e.do("GET", host, "/headers", map[string]string{"Authorization": basic("visitor", "tunnelpw")}, nil)
		if readBody(t, resp); resp.StatusCode != 429 {
			t.Fatalf("status %d after too many failures", resp.StatusCode)
		}
	})
}

// Without a configured domain the status must not contain null values: the dashboard's
// buildUlItems reads .length of every value and crashed on "valid_hosts": null.
func TestStatusWithoutDomainHasNoNulls(t *testing.T) {
	e := newTestEnv(t, func(c *config.Config) { c.Domain = "" })
	resp := e.do("GET", "styrdithus.dk", "/api/status", map[string]string{"Authorization": basic(dashUser, dashPass)}, nil)
	body := readBody(t, resp)
	if resp.StatusCode != 200 || strings.Contains(body, "null") {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
}

// Devices behind some tunnels close idle connections quickly. The tunnel client then closes
// its tunnel socket too, and the server must not hand such a dead socket to a request.
func TestTunnelBackendClosesIdleConnections(t *testing.T) {
	e := newTestEnv(t, nil)
	be := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	be.Config.ReadHeaderTimeout = 150 * time.Millisecond
	be.Config.IdleTimeout = 150 * time.Millisecond
	be.Start()
	t.Cleanup(be.Close)

	e.openTunnel("/?new", map[string]string{"X-Client-Key": testKey}, backendAddr(be), 4)
	for i := 0; i < 8; i++ {
		time.Sleep(400 * time.Millisecond) // let every idle socket die and get replaced
		resp := e.do("GET", "myhost1."+testDomain, "/", nil, nil)
		if body := readBody(t, resp); resp.StatusCode != 200 || body != "ok" {
			t.Fatalf("request %d: %d %q", i, resp.StatusCode, body)
		}
	}
}

func TestTunnelBasicAuth(t *testing.T) {
	e := newTestEnv(t, func(c *config.Config) { c.PublicServer = true })
	be := newBackend(t)
	info := e.openTunnel("/secured1", map[string]string{"X-Authuser": "bob", "X-Authpass": "pw"}, backendAddr(be), 1)
	if info["dashboard"] != "http://"+testDomain+"/dashboard/c/secured1/" {
		t.Fatalf("dashboard = %v", info["dashboard"])
	}
	host := "secured1." + testDomain

	resp := e.do("GET", host, "/headers", nil, nil)
	if body := readBody(t, resp); resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") == "" || strings.Contains(body, "_SITETITLE_") {
		t.Fatalf("no auth: %d", resp.StatusCode)
	}
	// graphics for the 401 page are served without auth
	resp = e.do("GET", host, "/dashboard/gfx/logo.png", nil, nil)
	if readBody(t, resp); resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("gfx: %d", resp.StatusCode)
	}
	resp = e.do("GET", host, "/headers", map[string]string{"Authorization": basic("bob", "pw")}, nil)
	if readBody(t, resp); resp.StatusCode != 200 {
		t.Fatalf("with auth: %d", resp.StatusCode)
	}

	// upgrades need auth too
	conn, _ := net.Dial("tcp", backendAddr(e.http))
	defer conn.Close()
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n", host)
	r, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || r.StatusCode != 401 {
		t.Fatalf("upgrade without auth: %v %v", r, err)
	}

	// client dashboard: client login and admin login both work
	resp = e.do("GET", testDomain, "/dashboard/c/secured1/", map[string]string{"Authorization": basic("bob", "pw")}, nil)
	if body := readBody(t, resp); resp.StatusCode != 200 || !strings.Contains(body, "MyTitle") {
		t.Fatalf("client dash: %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Set-Cookie"), "authType=client") {
		t.Fatalf("cookie %q", resp.Header.Get("Set-Cookie"))
	}
	resp = e.do("GET", testDomain, "/dashboard/c/secured1", nil, nil)
	if readBody(t, resp); resp.StatusCode != 301 || resp.Header.Get("Location") != "/dashboard/c/secured1/" {
		t.Fatalf("redirect: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestDashboardAndClientsAPI(t *testing.T) {
	e := newTestEnv(t, nil)
	admin := map[string]string{"Authorization": basic(dashUser, dashPass)}

	resp := e.do("GET", testDomain, "/dashboard/", nil, nil)
	if readBody(t, resp); resp.StatusCode != 401 {
		t.Fatalf("dash no auth: %d", resp.StatusCode)
	}
	resp = e.do("GET", testDomain, "/dashboard", admin, nil)
	if readBody(t, resp); resp.StatusCode != 301 {
		t.Fatalf("dash redirect: %d", resp.StatusCode)
	}
	resp = e.do("GET", testDomain, "/dashboard/", admin, nil)
	if body := readBody(t, resp); resp.StatusCode != 200 || !strings.Contains(body, "MyTitle") || strings.Contains(body, "_LOGOURL_") {
		t.Fatalf("dash: %d", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("dash CSP: %q", csp)
	}
	resp = e.do("GET", testDomain, "/dashboard/nope/", nil, nil)
	if body := readBody(t, resp); resp.StatusCode != 401 || strings.Contains(body, "<script") || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "style-src 'unsafe-inline'") {
		t.Fatalf("401 page: %d %q", resp.StatusCode, resp.Header.Get("Content-Security-Policy"))
	}
	resp = e.do("GET", testDomain, "/dashboard/theme.js", admin, nil)
	if readBody(t, resp); resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") {
		t.Fatalf("theme.js: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	resp = e.do("GET", testDomain, "/dashboard/main.js", admin, nil)
	if readBody(t, resp); resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") {
		t.Fatalf("main.js: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	resp = e.do("GET", testDomain, "/dashboard/../../go.mod", admin, nil)
	if body := readBody(t, resp); strings.Contains(body, "module ") {
		t.Fatal("path traversal")
	}

	// landing redirect and agent validation
	resp = e.do("GET", testDomain, "/", nil, nil)
	if readBody(t, resp); resp.StatusCode != 302 || resp.Header.Get("Location") != "https://example.com/" {
		t.Fatalf("landing: %d", resp.StatusCode)
	}
	resp = e.do("GET", testDomain, "/?new", map[string]string{"User-Agent": "curl/8"}, nil)
	if readBody(t, resp); resp.StatusCode != 307 {
		t.Fatalf("agent check: %d", resp.StatusCode)
	}
	resp = e.do("POST", testDomain, "/api/status", admin, nil)
	if readBody(t, resp); resp.StatusCode != 405 {
		t.Fatalf("method: %d", resp.StatusCode)
	}

	// add, conflict, list, rename secret, delete
	post := func(host, body string) *http.Response {
		h := map[string]string{"X-Api-Key": testAPIKey, "Content-Type": "application/json"}
		return e.do("POST", testDomain, "/api/clients/"+host, h, strings.NewReader(body))
	}
	if r := post("newhost", `{"secret":"NEWKEY","note":"hello"}`); readBody(t, r) == "" || r.StatusCode != 200 {
		t.Fatalf("add: %d", r.StatusCode)
	}
	if r := post("myhost1", `{"secret":"NEWKEY"}`); readBody(t, r) == "" || r.StatusCode != 409 {
		t.Fatalf("conflict: %d", r.StatusCode)
	}
	if r := post("newhost", `{"secret":"NEWKEY","newsecret":"OTHERKEY"}`); readBody(t, r) == "" || r.StatusCode != 409 {
		t.Fatalf("secret conflict: %d", r.StatusCode)
	}
	if r := post("newhost", `{"secret":"NEWKEY","newsecret":"RENAMED","note":"x"}`); readBody(t, r) == "" || r.StatusCode != 200 {
		t.Fatalf("rename: %d", r.StatusCode)
	}
	data, _ := os.ReadFile(e.clientsFile)
	s := string(data)
	if !(strings.Index(s, testKey) < strings.Index(s, "OTHERKEY") && strings.Index(s, "OTHERKEY") < strings.Index(s, "RENAMED")) || strings.Contains(s, "NEWKEY") || strings.Contains(s, "online") {
		t.Fatalf("clients file order/content wrong:\n%s", s)
	}

	resp = e.do("GET", testDomain, "/api/clients/", map[string]string{"X-Api-Key": testAPIKey}, nil)
	if body := readBody(t, resp); !strings.HasPrefix(body, `{"`+testKey+`":{"hostname":"myhost1","online":false}`) {
		t.Fatalf("list: %s", body)
	}

	resp = e.do("DELETE", testDomain, "/api/clients/newhost", map[string]string{"X-Api-Key": testAPIKey}, nil)
	if readBody(t, resp); resp.StatusCode != 200 {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	resp = e.do("DELETE", testDomain, "/api/clients/newhost", map[string]string{"X-Api-Key": testAPIKey}, nil)
	if readBody(t, resp); resp.StatusCode != 404 {
		t.Fatalf("delete again: %d", resp.StatusCode)
	}
	resp = e.do("GET", testDomain, "/api/clients/reload", map[string]string{"X-Api-Key": "wrong"}, nil)
	if readBody(t, resp); resp.StatusCode != 401 {
		t.Fatalf("bad api key: %d", resp.StatusCode)
	}
}

// Concurrent changes from the dashboard/API must not overwrite each other, and the previous
// version of the file is kept as .bak.
func TestClientsConcurrentUpserts(t *testing.T) {
	e := newTestEnv(t, nil)
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"secret":"KEY%02d"}`, i)
			req, _ := http.NewRequest("POST", e.http.URL+fmt.Sprintf("/api/clients/host%02d", i), strings.NewReader(body))
			req.Host = testDomain
			req.Header.Set("X-Api-Key", testAPIKey)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs <- err.Error()
				return
			}
			resp.Body.Close()
			if resp.StatusCode != 200 {
				errs <- fmt.Sprintf("host%02d: status %d", i, resp.StatusCode)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}

	data, err := os.ReadFile(e.clientsFile)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if !strings.Contains(string(data), fmt.Sprintf(`"KEY%02d"`, i)) {
			t.Errorf("KEY%02d lost from the clients file", i)
		}
	}
	if bak, err := os.ReadFile(e.clientsFile + ".bak"); err != nil || !strings.Contains(string(bak), testKey) {
		t.Errorf("no usable backup: %v", err)
	}
}

func TestLoginAttemptsPerIPv6Network(t *testing.T) {
	l := newLoginAttempts()
	for i := 1; i <= maxFailedLogins+1; i++ {
		l.fail(fmt.Sprintf("2001:db8:1:2::%x", i)) // a new address in the same /64 each time
	}
	if !l.blocked("2001:db8:1:2::ffff") {
		t.Fatal("other addresses in the /64 are not blocked")
	}
	if l.blocked("2001:db8:1:3::1") {
		t.Fatal("another /64 is blocked")
	}
	for i := 1; i <= maxFailedLogins+1; i++ {
		l.fail("192.0.2.1")
	}
	if !l.blocked("::ffff:192.0.2.1") || l.blocked("192.0.2.2") {
		t.Fatal("IPv4 must be blocked per address, also when written as IPv4-mapped IPv6")
	}
}

func TestMaskSecretArgs(t *testing.T) {
	in := []string{"./tunnelout-server", "--dashboard-pass", "PW1", "-dp=PW2", "--apikey=KEY1", "-ak", "KEY2", "--port", "443", "--debug"}
	got := strings.Join(maskSecretArgs(in), " ")
	want := "./tunnelout-server --dashboard-pass *** -dp=*** --apikey=*** -ak *** --port 443 --debug"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if in[2] != "PW1" {
		t.Fatal("the input was modified")
	}
}

func TestClientsUpsertRequiresJSON(t *testing.T) {
	for _, form := range []string{"object", "array"} {
		t.Run(form, func(t *testing.T) {
			e := newTestEnv(t, nil)
			if form == "array" {
				os.WriteFile(e.clientsFile, []byte(`["myhost1"]`), 0o600)
			}
			// what a cross-site HTML form can send, with the browser's cached admin login
			h := map[string]string{"Authorization": basic(dashUser, dashPass), "Content-Type": "text/plain"}
			resp := e.do("POST", testDomain, "/api/clients/evilhost", h, strings.NewReader(`{"secret":"EVILKEY"}`))
			if readBody(t, resp); resp.StatusCode != http.StatusUnsupportedMediaType {
				t.Fatalf("status %d", resp.StatusCode)
			}
			if data, _ := os.ReadFile(e.clientsFile); strings.Contains(string(data), "evil") {
				t.Fatalf("client added: %s", data)
			}
		})
	}
}

func TestLoginBlocking(t *testing.T) {
	e := newTestEnv(t, nil)
	h := map[string]string{"User-Agent": "tunnelout/1.0", "X-Client-Key": "WRONGKEY"}
	for i := 1; i <= 6; i++ {
		resp := e.do("GET", testDomain, "/?new", h, nil)
		if readBody(t, resp); resp.StatusCode != 403 {
			t.Fatalf("attempt %d: %d", i, resp.StatusCode)
		}
	}
	h["X-Client-Key"] = testKey // even a valid key is blocked now
	resp := e.do("GET", testDomain, "/?new", h, nil)
	if readBody(t, resp); resp.StatusCode != 429 {
		t.Fatalf("expected 429, got %d", resp.StatusCode)
	}
	// an active block survives the cleanup, even when the first failure is old
	e.srv.attempts.entries["127.0.0.1"].lastSeen = time.Now().Add(-time.Hour)
	e.srv.attempts.cleanup(time.Now())
	if !e.srv.attempts.blocked("127.0.0.1") {
		t.Fatal("cleanup removed an active block")
	}
}

func TestClientIDFromHost(t *testing.T) {
	s := &Server{cfg: &config.Config{}}
	cases := map[string]string{
		"foo.styrdithus.dk":     "foo",
		"foo.styrdithus.dk:443": "foo",
		"styrdithus.dk":         "",
		"a.b.example.co.uk":     "a.b",
		"127.0.0.1:8080":        "",
		"[::1]:80":              "",
		"localhost":             "",
		"FOO.Styrdithus.DK.":    "foo",
	}
	for in, want := range cases {
		if got := s.clientIDFromHost(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	s.cfg.Domain = "t.example.com"
	if got := s.clientIDFromHost("abc.t.example.com"); got != "abc" {
		t.Errorf("with domain: %q", got)
	}
	if got := s.clientIDFromHost("t.example.com"); got != "" {
		t.Errorf("domain itself: %q", got)
	}
}

func TestReservedHostnameIsLowerCased(t *testing.T) {
	e := newTestEnv(t, nil)
	if err := os.WriteFile(e.clientsFile, []byte(`{"MIXKEY": {"hostname": "MixedCase1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.clients.load(); err != nil {
		t.Fatal(err)
	}
	be := newBackend(t)
	info := e.openTunnel("/?new", map[string]string{"X-Client-Key": "MIXKEY"}, backendAddr(be), 1)
	if info["id"] != "mixedcase1" {
		t.Fatalf("id = %v", info["id"])
	}
	// visitors reach it: the host of a request is matched in lower case
	resp := e.do("GET", "MixedCase1."+testDomain, "/headers", nil, nil)
	if readBody(t, resp); resp.StatusCode != 200 {
		t.Fatalf("visit: %d", resp.StatusCode)
	}

	admin := map[string]string{"Authorization": basic(dashUser, dashPass)}
	resp = e.do("GET", testDomain, "/api/clients/", admin, nil)
	if body := readBody(t, resp); !strings.Contains(body, `"hostname":"mixedcase1"`) || !strings.Contains(body, `"online":true`) {
		t.Fatalf("clients list: %s", body)
	}

	js := map[string]string{"Authorization": basic(dashUser, dashPass), "Content-Type": "application/json"}
	for _, bad := range []string{"no", "has_underscore", "api"} {
		resp = e.do("POST", testDomain, "/api/clients/"+bad, js, strings.NewReader(`{"secret":"k9"}`))
		if readBody(t, resp); resp.StatusCode != 400 {
			t.Fatalf("POST %s: %d", bad, resp.StatusCode)
		}
	}
	resp = e.do("POST", testDomain, "/api/clients/UPPER123", js, strings.NewReader(`{"secret":"k9"}`))
	if readBody(t, resp); resp.StatusCode != 200 {
		t.Fatalf("POST upper: %d", resp.StatusCode)
	}
	if data, _ := os.ReadFile(e.clientsFile); !strings.Contains(string(data), `"upper123"`) {
		t.Fatalf("file: %s", data)
	}
}

func TestLastSeen(t *testing.T) {
	e := newTestEnv(t, func(c *config.Config) { c.LastSeen = true })
	file := filepath.Join(filepath.Dir(e.clientsFile), "lastseen.json")
	be := newBackend(t)
	e.openTunnel("/?new", map[string]string{"X-Client-Key": testKey}, backendAddr(be), 1)

	// noted on creation, written by the loop (called directly here)
	before := time.Now().UnixMilli()
	e.srv.noteOnline()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var times map[string]int64
	if err := json.Unmarshal(data, &times); err != nil || times["myhost1"] < before {
		t.Fatalf("file: %s (%v)", data, err)
	}

	// the tunnel goes away: the API still tells when it was last online
	e.srv.manager.RemoveClient("myhost1")
	admin := map[string]string{"Authorization": basic(dashUser, dashPass)}
	resp := e.do("GET", testDomain, "/api/clients/", admin, nil)
	var list map[string]map[string]any
	if err := json.Unmarshal([]byte(readBody(t, resp)), &list); err != nil {
		t.Fatal(err)
	}
	if got, _ := list[testKey]["lastSeen"].(float64); int64(got) != times["myhost1"] || list[testKey]["online"] != false {
		t.Fatalf("api entry: %v", list[testKey])
	}
	if _, ok := list["OTHERKEY"]["lastSeen"]; ok {
		t.Fatalf("never-seen client has lastSeen: %v", list["OTHERKEY"])
	}

	// survives a restart, and names no longer in the clients file are dropped
	ls := newLastSeenStore(true, "", e.clientsFile)
	if ls.get("myhost1") != times["myhost1"] {
		t.Fatalf("reloaded: %d", ls.get("myhost1"))
	}
	ls.note(nil, map[string]bool{"other1": true}, time.Now())
	if ls.get("myhost1") != 0 {
		t.Fatal("removed client kept")
	}
	// an unreadable clients file (nil) drops nothing
	ls2 := newLastSeenStore(true, "", e.clientsFile)
	ls2.note(nil, nil, time.Now())
	if ls2.get("myhost1") == 0 {
		t.Fatal("dropped without a clients list")
	}
}

func TestLastSeenOff(t *testing.T) {
	if newLastSeenStore(false, "", "clients.json") != nil || newLastSeenStore(true, "", "") != nil {
		t.Fatal("store made while off or without clients file")
	}
	e := newTestEnv(t, nil) // LastSeen false
	be := newBackend(t)
	e.openTunnel("/?new", map[string]string{"X-Client-Key": testKey}, backendAddr(be), 1)
	e.srv.noteOnline()
	if _, err := os.Stat(filepath.Join(filepath.Dir(e.clientsFile), "lastseen.json")); !os.IsNotExist(err) {
		t.Fatalf("file written while off: %v", err)
	}
}

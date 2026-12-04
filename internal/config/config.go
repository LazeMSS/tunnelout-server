package config

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	Version     = "1.0.0"
	PackageName = "tunnelout-server"
	// ServerHeader is sent when a tunnel is created; existing clients validate against it,
	// so it must stay identical to what the node server sent.
	ServerHeader = "tunnelout-server/0.6"
)

// Revision is the git commit the binary was built from (short hash, "-dirty" with uncommitted
// changes), or "" when unknown. go build stamps it when building inside a git checkout.
func Revision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var rev, dirty string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "-dirty"
			}
		}
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if rev == "" {
		return ""
	}
	return rev + dirty
}

// FullVersion is Version plus the revision when known, e.g. "1.0.0 (a0208bf)".
func FullVersion() string {
	if r := Revision(); r != "" {
		return Version + " (" + r + ")"
	}
	return Version
}

// Config holds all server configuration parsed from CLI flags and TO_* environment variables.
type Config struct {
	Port                 int    `json:"port"`
	IPAddress            string `json:"ipaddress"`
	Domain               string `json:"domain,omitempty"`
	MaxSockets           int    `json:"maxSockets"`
	Landing              string `json:"landing"`
	ClientValid          string `json:"clientvalid"`
	Insecure             bool   `json:"insecure"`
	KickSameIP           bool   `json:"kicksameip"`
	NoHTTPRedir          bool   `json:"nohttpredir"`
	PublicServer         bool   `json:"publicServer"`
	KeyFile              string `json:"keyFile,omitempty"`
	CertFile             string `json:"certFile,omitempty"`
	ClientsFile          string `json:"clientsFile,omitempty"`
	LastSeen             bool   `json:"lastSeen"`
	LastSeenFile         string `json:"lastSeenFile,omitempty"`
	MaxClientConnections int    `json:"maxClientConnections"`
	ClientOverride       bool   `json:"clientOverride"`
	TunnelIPCheck        string `json:"tunnelIpCheck"` // log, true or false
	TunnelIPPrefix4      int    `json:"tunnelIpPrefix4"`
	TunnelIPPrefix6      int    `json:"tunnelIpPrefix6"`
	APIKey               string `json:"-"`
	DashboardUser        string `json:"dashboardUser,omitempty"`
	DashboardPass        string `json:"-"`
	SiteTitle            string `json:"siteTitle,omitempty"`
	SiteFavicon          string `json:"siteFavicon,omitempty"`
	SiteFaviconPNG       string `json:"siteFaviconPng,omitempty"`
	LogoURL              string `json:"logoUrl,omitempty"`
	Debug                bool   `json:"debug,omitempty"`
}

// LoadDotEnv reads a .env file in the current directory if present and sets
// environment variables that are not already set in the process environment.
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return scanner.Err()
}

func envString(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid ENV argument for %s: %q is not a number", key, v)
	}
	return n, nil
}

func envBool(key string, def bool) (bool, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	switch strings.ToLower(v) {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return false, fmt.Errorf("invalid ENV argument for %s: value %q is not a boolean value", key, v)
	}
}

// Parse loads .env, reads TO_* environment variables, parses CLI flags, and validates the configuration.
func Parse(args []string) (*Config, error) {
	// .env.local wins over .env; real environment variables win over both
	for _, f := range []string{".env.local", ".env"} {
		if err := LoadDotEnv(f); err != nil {
			return nil, fmt.Errorf("failed to load %s: %w", f, err)
		}
	}

	portDef, err := envInt("TO_PORT", 443)
	if err != nil {
		return nil, err
	}
	ipPrefix4Def, err := envInt("TO_TUNNEL_IP_PREFIX4", 16)
	if err != nil {
		return nil, err
	}
	ipPrefix6Def, err := envInt("TO_TUNNEL_IP_PREFIX6", 48)
	if err != nil {
		return nil, err
	}
	maxSockDef, err := envInt("TO_MAX_SOCKETS", 10)
	if err != nil {
		return nil, err
	}
	maxClientConnsDef, err := envInt("TO_MAX_CLIENT_CONNECTIONS", 1)
	if err != nil {
		return nil, err
	}
	insecureDef, err := envBool("TO_INSECURE", false)
	if err != nil {
		return nil, err
	}
	kickSameIPDef, err := envBool("TO_KICKSAMEIP", false)
	if err != nil {
		return nil, err
	}
	noHTTPRedirDef, err := envBool("TO_NOHTTPREDIR", false)
	if err != nil {
		return nil, err
	}
	publicServerDef, err := envBool("TO_PUBLIC_SERVER", false)
	if err != nil {
		return nil, err
	}
	clientOverrideDef, err := envBool("TO_CLIENT_OVERRIDE", false)
	if err != nil {
		return nil, err
	}
	lastSeenDef, err := envBool("TO_LASTSEEN", true)
	if err != nil {
		return nil, err
	}

	debugEnv := strings.Contains(os.Getenv("DEBUG"), "tunnelout") || strings.Contains(os.Getenv("DEBUG"), "lt:")

	cfg := &Config{}
	fs := flag.NewFlagSet("tunnelout-server", flag.ContinueOnError)

	var showVersion bool
	fs.BoolVar(&showVersion, "version", false, "Print version and exit")
	fs.BoolVar(&showVersion, "v", false, "Print version and exit")

	bindInt := func(dst *int, long, short string, def int, usage string) {
		fs.IntVar(dst, long, def, usage)
		if short != "" {
			fs.IntVar(dst, short, def, usage+" (shorthand)")
		}
	}
	bindStr := func(dst *string, long, short, def, usage string) {
		fs.StringVar(dst, long, def, usage)
		if short != "" {
			fs.StringVar(dst, short, def, usage+" (shorthand)")
		}
	}
	bindBool := func(dst *bool, long, short string, def bool, usage string) {
		fs.BoolVar(dst, long, def, usage)
		if short != "" {
			fs.BoolVar(dst, short, def, usage+" (shorthand)")
		}
	}

	bindInt(&cfg.Port, "port", "p", portDef, "Listen on this port for outside requests")
	bindStr(&cfg.IPAddress, "ipaddress", "a", envString("TO_IPADDRESS", "0.0.0.0"), "IP address to bind to")
	bindStr(&cfg.Domain, "domain", "d", envString("TO_DOMAIN", ""), "Base domain name for the tunnel server")
	bindInt(&cfg.MaxSockets, "max-sockets", "m", maxSockDef, "Maximum number of TCP sockets per client")
	bindStr(&cfg.Landing, "landing", "l", envString("TO_LANDING", "https://google.com"), "Landing page URL for root domain redirect")
	bindStr(&cfg.ClientValid, "clientvalid", "c", envString("TO_CLIENTVALID", "tunnelout"), "Client user-agent prefix to validate against")
	bindBool(&cfg.Insecure, "insecure", "i", insecureDef, "Run tunnel over insecure HTTP")
	bindBool(&cfg.KickSameIP, "kicksameip", "k", kickSameIPDef, "Allow kicking existing client from same IP when max connections reached")
	bindBool(&cfg.NoHTTPRedir, "nohttpredir", "nr", noHTTPRedirDef, "Disable HTTP->HTTPS redirect server on port 80")
	bindBool(&cfg.PublicServer, "public-server", "ps", publicServerDef, "Allow anyone to connect without clients file")
	bindStr(&cfg.KeyFile, "key-file", "pf", envString("TO_KEY_FILE", ""), "Path to TLS private key (privkey.pem)")
	bindStr(&cfg.CertFile, "cert-file", "cf", envString("TO_CERT_FILE", ""), "Path to TLS certificate chain (fullchain.pem)")
	bindStr(&cfg.ClientsFile, "clients-file", "cl", envString("TO_CLIENTS_FILE", ""), "Path to clients JSON file")
	bindBool(&cfg.LastSeen, "last-seen", "", lastSeenDef, "Remember when each client in the clients file was last online (--last-seen=false to turn off)")
	bindStr(&cfg.LastSeenFile, "last-seen-file", "", envString("TO_LASTSEENFILE", ""), "Where to keep the last-seen times (default: lastseen.json next to the clients file)")
	bindInt(&cfg.MaxClientConnections, "max-client-connections", "mc", maxClientConnsDef, "Max tunnels per client key")
	bindBool(&cfg.ClientOverride, "client-override", "co", clientOverrideDef, "Allow client to override assigned subdomain")
	bindStr(&cfg.TunnelIPCheck, "tunnel-ip-check", "", envString("TO_TUNNEL_IP_CHECK", "log"),
		"Tunnel sockets from another IP than the one that opened the tunnel: log (accept and log), true (reject) or false (accept)")
	bindInt(&cfg.TunnelIPPrefix4, "tunnel-ip-prefix4", "", ipPrefix4Def,
		"IP check: IPv4 sockets from the same /N network as the tunnel are accepted (32 = the same address only)")
	bindInt(&cfg.TunnelIPPrefix6, "tunnel-ip-prefix6", "", ipPrefix6Def,
		"IP check: IPv6 sockets from the same /N network as the tunnel are accepted (128 = the same address only)")
	bindStr(&cfg.APIKey, "apikey", "ak", envString("TO_APIKEY", ""), "API key for x-api-key/Authorization header")
	bindStr(&cfg.DashboardUser, "dashboard-user", "du", envString("TO_DASHBOARD_USER", ""), "Admin dashboard username")
	bindStr(&cfg.DashboardPass, "dashboard-pass", "dp", envString("TO_DASHBOARD_PASS", ""), "Admin dashboard password")
	bindStr(&cfg.SiteTitle, "site-title", "st", envString("TO_SITETITLE", "tunnelOut"), "Site title")
	bindStr(&cfg.SiteFavicon, "site-favicon", "sf", envString("TO_FAVICON", "favicon.ico"), "Favicon path/URL")
	bindStr(&cfg.SiteFaviconPNG, "site-favicon-png", "sfp", envString("TO_FAVICONPNG", "/dashboard/gfx/favicon-32x32.png"), "PNG favicon path/URL")
	bindStr(&cfg.LogoURL, "logo-url", "lu", envString("TO_LOGOURL", "/dashboard/gfx/logo.png"), "Logo image URL")
	bindBool(&cfg.Debug, "debug", "", debugEnv, "Enable verbose debug logging")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	if showVersion {
		fmt.Println(FullVersion())
		os.Exit(0)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks all configuration constraints.
func (c *Config) Validate() error {
	if c.Port <= 0 || c.Port > 65535 {
		return errors.New(`invalid argument: "port" must be between 1 and 65535`)
	}
	if c.MaxSockets <= 0 {
		return errors.New(`invalid argument: "max-sockets" must be a positive number`)
	}
	if c.Landing != "" {
		u, err := url.ParseRequestURI(c.Landing)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return errors.New(`invalid argument: "landing" must be a valid URL`)
		}
	}
	if c.IPAddress != "" && c.IPAddress != "localhost" {
		ip := net.ParseIP(c.IPAddress)
		if ip == nil || ip.To4() == nil {
			return errors.New(`invalid argument: "ipaddress" must be a valid IPv4 or "localhost"`)
		}
	}

	switch strings.ToLower(c.TunnelIPCheck) {
	case "", "log":
		c.TunnelIPCheck = "log"
	case "true", "1":
		c.TunnelIPCheck = "true"
	case "false", "0":
		c.TunnelIPCheck = "false"
	default:
		return fmt.Errorf(`invalid argument: "tunnel-ip-check" must be log, true or false, not %q`, c.TunnelIPCheck)
	}
	if c.TunnelIPPrefix4 < 8 || c.TunnelIPPrefix4 > 32 {
		return errors.New(`invalid argument: "tunnel-ip-prefix4" must be between 8 and 32`)
	}
	if c.TunnelIPPrefix6 < 16 || c.TunnelIPPrefix6 > 128 {
		return errors.New(`invalid argument: "tunnel-ip-prefix6" must be between 16 and 128`)
	}

	if (c.DashboardUser == "") != (c.DashboardPass == "") {
		return errors.New("both --dashboard-user and --dashboard-pass must be supplied if you want to use dashboard")
	}
	if c.DashboardPass != "" {
		if c.DashboardPass == c.DashboardUser {
			return errors.New("--dashboard-user and --dashboard-pass parameters must be different")
		}
		if !isStrongPassword(c.DashboardPass) {
			return errors.New("insecure --dashboard-pass: minimum 8 chars, at least 3 lowercase, 2 uppercase, 2 digits, and 1 special char (!@#$%^&*()-__+.)")
		}
	}

	if !c.Insecure {
		if c.KeyFile == "" {
			return errors.New(`missing file parameter for "--key-file"`)
		}
		if err := checkReadable(c.KeyFile); err != nil {
			return fmt.Errorf(`invalid parameter for "--key-file": %w`, err)
		}
		if c.CertFile == "" {
			return errors.New(`missing file parameter for "--cert-file"`)
		}
		if err := checkReadable(c.CertFile); err != nil {
			return fmt.Errorf(`invalid parameter for "--cert-file": %w`, err)
		}
	}

	if !c.PublicServer {
		if c.ClientsFile == "" {
			return errors.New(`missing file parameter for "--clients-file"`)
		}
		if err := checkReadable(c.ClientsFile); err != nil {
			return fmt.Errorf(`invalid parameter for "--clients-file": %w`, err)
		}
	} else if c.ClientsFile != "" {
		if err := checkReadable(c.ClientsFile); err != nil {
			return fmt.Errorf(`invalid parameter for "--clients-file": %w`, err)
		}
	}

	return nil
}

func checkReadable(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

var specialCharRe = regexp.MustCompile(`[!@#$%^&*()\-__+.]`)

func isStrongPassword(p string) bool {
	if len(p) < 8 {
		return false
	}
	var lower, upper, digit int
	for _, r := range p {
		switch {
		case r >= 'a' && r <= 'z':
			lower++
		case r >= 'A' && r <= 'Z':
			upper++
		case r >= '0' && r <= '9':
			digit++
		}
	}
	return lower >= 3 && upper >= 2 && digit >= 2 && specialCharRe.MatchString(p)
}

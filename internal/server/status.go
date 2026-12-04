package server

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/LazeMSS/tunnelout-server/internal/config"
)

type statusClient struct {
	IPAdr        string `json:"ip_adr"`
	LastActivity int64  `json:"lastActivity"`
	Uptime       int64  `json:"uptime"`
	Agent        string `json:"agent"`
	Sockets      int    `json:"sockets"`  // connected tunnel sockets
	Requests     int64  `json:"requests"` // proxied since the tunnel opened
}

type statusEnv struct {
	Mem        map[string]uint64 `json:"mem"`
	CPUUsage   map[string]int64  `json:"cpu_usage,omitempty"`
	Uptime     int64             `json:"uptime"`
	Exec       string            `json:"exec"`
	Self       string            `json:"self"`
	PID        int               `json:"pid"`
	GoVersion  string            `json:"go_version"`
	Goroutines int               `json:"goroutines"`
}

type statusOS struct {
	CPUs     int      `json:"cpus"`
	FreeMem  string   `json:"free_mem"`
	TotalMem string   `json:"total_mem"`
	Uptime   int64    `json:"uptime,omitempty"`
	Hostname string   `json:"hostname"`
	LoadAvg  []string `json:"load_avg,omitempty"`
	Platform string   `json:"platform"`
	Version  string   `json:"version,omitempty"`
}

type statusConfig struct {
	ValidHosts  []string       `json:"valid_hosts,omitempty"` // node left it out (undefined) without a domain; null breaks the dashboard
	LandingPage string         `json:"landing_page"`
	Schema      string         `json:"schema"`
	Arguments   *config.Config `json:"arguments"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request, _ []string) {
	if !s.apiAuth(w, r) {
		return
	}

	clients := map[string]statusClient{}
	for id, c := range s.manager.Snapshot() {
		clients[id] = statusClient{
			IPAdr:        c.IPAddr,
			LastActivity: c.LastActivityMillis(),
			Uptime:       int64(time.Since(c.ConnectedAt).Seconds()),
			Agent:        c.AgentName,
			Sockets:      c.Agent.ConnectedSockets(),
			Requests:     c.Requests(),
		}
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	exe, _ := os.Executable()
	host, _ := os.Hostname()

	var validHosts []string
	if s.cfg.Domain != "" {
		validHosts = []string{s.cfg.Domain}
	}

	total, free := memInfo()
	writeJSON(w, http.StatusOK, struct {
		TotalClients  int                     `json:"totalClients"`
		Clients       map[string]statusClient `json:"clients"`
		Enviroment    statusEnv               `json:"enviroment"`
		OS            statusOS                `json:"os"`
		Configuration statusConfig            `json:"configuration"`
		PackInfo      map[string]any          `json:"packinfo"`
	}{
		TotalClients: s.clients.count(),
		Clients:      clients,
		Enviroment: statusEnv{
			Mem: map[string]uint64{
				"sys":        ms.Sys,
				"heapAlloc":  ms.HeapAlloc,
				"heapSys":    ms.HeapSys,
				"stackInUse": ms.StackInuse,
				"numGC":      uint64(ms.NumGC),
			},
			CPUUsage:   cpuUsage(),
			Uptime:     int64(time.Since(s.startedAt).Seconds()),
			Exec:       exe,
			Self:       strings.Join(maskSecretArgs(os.Args), " "),
			PID:        os.Getpid(),
			GoVersion:  runtime.Version(),
			Goroutines: runtime.NumGoroutine(),
		},
		OS: statusOS{
			CPUs:     runtime.NumCPU(),
			FreeMem:  fmt.Sprintf("%d MB", free/1024/1024),
			TotalMem: fmt.Sprintf("%d MB", total/1024/1024),
			Uptime:   osUptime(),
			Hostname: host,
			LoadAvg:  loadAvg(),
			Platform: runtime.GOOS,
			Version:  osRelease(),
		},
		Configuration: statusConfig{
			ValidHosts:  validHosts,
			LandingPage: s.cfg.Landing,
			Schema:      s.schema(),
			Arguments:   s.cfg, // secrets are excluded by the json tags
		},
		PackInfo: map[string]any{
			"name":        config.PackageName,
			"version":     config.Version,
			"revision":    config.Revision(),
			"description": "expose localhost to the world",
			"license":     "MIT",
			"repository":  map[string]string{"type": "git", "url": "git@github.com:LazeMSS/tunnelout-server.git"},
		},
	})
}

// secretFlags are the CLI flags whose values must not be shown in the status.
var secretFlags = map[string]bool{"apikey": true, "ak": true, "dashboard-pass": true, "dp": true}

// maskSecretArgs returns a copy of args with the values of secret flags replaced, in both the
// "-flag value" and the "-flag=value" form.
func maskSecretArgs(args []string) []string {
	out := slices.Clone(args)
	for i := 0; i < len(out); i++ {
		a := out[i]
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !secretFlags[name] {
			continue
		}
		if hasValue {
			out[i] = a[:strings.IndexByte(a, '=')+1] + "***"
		} else if i+1 < len(out) {
			out[i+1] = "***"
			i++
		}
	}
	return out
}

/* The helpers below read /proc on Linux and return zero values elsewhere. */

var memRe = regexp.MustCompile(`(?m)^(MemTotal|MemAvailable):\s+(\d+) kB`)

func memInfo() (total, avail uint64) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	for _, m := range memRe.FindAllStringSubmatch(string(data), -1) {
		v, _ := strconv.ParseUint(m[2], 10, 64)
		if m[1] == "MemTotal" {
			total = v * 1024
		} else {
			avail = v * 1024
		}
	}
	return total, avail
}

func loadAvg() []string {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return nil
	}
	f := strings.Fields(string(data))
	if len(f) < 3 {
		return nil
	}
	return f[:3]
}

func osUptime() int64 {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(data))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return int64(v)
}

func osRelease() string {
	data, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// cpuUsage returns user/system CPU time of this process in microseconds (Linux only).
func cpuUsage() map[string]int64 {
	data, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return nil
	}
	s := string(data)
	// fields after the "(comm)" part; utime and stime are fields 14 and 15
	if i := strings.LastIndexByte(s, ')'); i >= 0 {
		s = s[i+1:]
	}
	f := strings.Fields(s)
	if len(f) < 13 {
		return nil
	}
	const ticksPerSec = 100 // USER_HZ on practically all Linux systems
	utime, _ := strconv.ParseInt(f[11], 10, 64)
	stime, _ := strconv.ParseInt(f[12], 10, 64)
	return map[string]int64{"user": utime * 1e6 / ticksPerSec, "system": stime * 1e6 / ticksPerSec}
}

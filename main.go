// Command tunnelout-server is the tunnelOut server: it exposes clients' local web servers
// through subdomains of this server.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/LazeMSS/tunnelout-server/internal/config"
	"github.com/LazeMSS/tunnelout-server/internal/server"
)

// The dashboard is built into the binary. A "dashboard" folder in the working directory
// (or next to the binary) overrides it file by file, so it can be customized without a rebuild.
//
//go:embed all:dashboard
var embeddedDashboard embed.FS

func main() {
	cfg, err := config.Parse(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}

	srv, err := server.New(cfg, dashboardFS())
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.Run(ctx); err != nil {
		log.Fatal(err)
	}
}

func dashboardFS() fs.FS {
	embedded, err := fs.Sub(embeddedDashboard, "dashboard")
	if err != nil {
		log.Fatal(err)
	}

	candidates := []string{"dashboard"}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "dashboard"))
	}
	for _, dir := range candidates {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			abs, _ := filepath.Abs(dir)
			log.Printf("Using local dashboard folder %s (missing files fall back to the embedded ones)", abs)
			return overlayFS{primary: os.DirFS(dir), fallback: embedded}
		}
	}
	log.Printf("Using embedded dashboard")
	return embedded
}

// overlayFS serves files from primary and falls back to fallback for files primary lacks.
type overlayFS struct {
	primary, fallback fs.FS
}

func (o overlayFS) Open(name string) (fs.File, error) {
	f, err := o.primary.Open(name)
	if err == nil {
		return f, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return o.fallback.Open(name)
	}
	return nil, err
}

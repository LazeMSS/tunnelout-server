package server

import (
	"crypto/tls"
	"log"
	"os"
	"sync"
	"time"
)

// certReloader serves the TLS certificate and reloads it when the files change on disk
// (e.g. after a Let's Encrypt renewal), so no restart is needed.
type certReloader struct {
	certFile, keyFile string

	mu        sync.Mutex
	cert      *tls.Certificate
	certMod   time.Time
	keyMod    time.Time
	lastCheck time.Time
}

const certCheckInterval = time.Minute

func newCertReloader(certFile, keyFile string) (*certReloader, error) {
	r := &certReloader{certFile: certFile, keyFile: keyFile}
	if err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *certReloader) reload() error {
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return err
	}
	certMod, keyMod := modTime(r.certFile), modTime(r.keyFile)
	r.cert = &cert
	r.certMod, r.keyMod = certMod, keyMod
	r.lastCheck = time.Now()
	return nil
}

func modTime(path string) time.Time {
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// GetCertificate implements tls.Config.GetCertificate.
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.lastCheck) >= certCheckInterval {
		r.lastCheck = time.Now()
		if !modTime(r.certFile).Equal(r.certMod) || !modTime(r.keyFile).Equal(r.keyMod) {
			if err := r.reload(); err != nil {
				log.Printf("TLS certificate reload failed, keeping the current one: %v", err)
			} else {
				log.Printf("TLS certificate reloaded from %s", r.certFile)
			}
		}
	}
	return r.cert, nil
}

package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// lastSeenInterval is how often the online clients are noted and the file is written (when
// something changed): a time shown for an offline client is at most this much too early.
const lastSeenInterval = time.Minute

// lastSeenStore remembers when each client of the clients file was last online, in a small
// JSON file of hostname -> Unix milliseconds, so it survives a restart. Only reserved names are
// kept: random names on a public server would make the file grow without end.
type lastSeenStore struct {
	path string

	mu    sync.Mutex
	times map[string]int64
	dirty bool
}

// newLastSeenStore returns nil when last-seen is off or there is no clients file.
func newLastSeenStore(enabled bool, path, clientsFile string) *lastSeenStore {
	if !enabled || clientsFile == "" {
		return nil
	}
	if path == "" {
		path = filepath.Join(filepath.Dir(clientsFile), "lastseen.json")
	}
	ls := &lastSeenStore{path: path, times: map[string]int64{}}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		log.Printf("Last seen: can not read %s: %v", path, err)
	default:
		if err := json.Unmarshal(data, &ls.times); err != nil {
			log.Printf("Last seen: %s is not valid JSON, starting empty: %v", path, err)
			ls.times = map[string]int64{}
		}
	}
	return ls
}

// get returns the last time hostname was online (Unix ms), or 0 if not known.
func (ls *lastSeenStore) get(hostname string) int64 {
	if ls == nil {
		return 0
	}
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.times[hostname]
}

// note marks the online reserved clients as seen now, and drops names that are no longer
// reserved. reserved == nil means the clients file could not be read: then nothing is dropped.
func (ls *lastSeenStore) note(online []string, reserved map[string]bool, now time.Time) {
	ms := now.UnixMilli()
	ls.mu.Lock()
	defer ls.mu.Unlock()
	for _, h := range online {
		if reserved == nil || reserved[h] {
			ls.times[h] = ms
			ls.dirty = true
		}
	}
	if reserved != nil {
		for h := range ls.times {
			if !reserved[h] {
				delete(ls.times, h)
				ls.dirty = true
			}
		}
	}
}

// save writes the file if anything changed, through a temporary file so a crash can not leave
// it half written.
func (ls *lastSeenStore) save() {
	ls.mu.Lock()
	if !ls.dirty {
		ls.mu.Unlock()
		return
	}
	data, err := json.MarshalIndent(ls.times, "", "  ")
	ls.dirty = false
	ls.mu.Unlock()
	if err != nil {
		return
	}
	tmp := ls.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Printf("Last seen: can not write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, ls.path); err != nil {
		log.Printf("Last seen: can not replace %s: %v", ls.path, err)
	}
}

// noteOnline records the clients online right now and writes the file.
func (s *Server) noteOnline() {
	if s.lastSeen == nil {
		return
	}
	var online []string
	for id := range s.manager.Snapshot() {
		online = append(online, id)
	}
	s.lastSeen.note(online, s.clients.reservedHostnames(), time.Now())
	s.lastSeen.save()
}

// lastSeenLoop notes the online clients every lastSeenInterval until ctx ends.
func (s *Server) lastSeenLoop(ctx context.Context) {
	if s.lastSeen == nil {
		return
	}
	t := time.NewTicker(lastSeenInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.noteOnline()
		}
	}
}

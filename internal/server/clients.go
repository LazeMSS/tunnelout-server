package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
)

// clientStore is the clients file: either an object of secret -> hostname / {hostname, ...},
// or an array of keys where the key is also the hostname. The key order of the file is kept.
type clientStore struct {
	path string

	// fileMu serializes file access: a change holds it from reading the file to writing it,
	// so a concurrent load or change cannot make it lose another change.
	fileMu sync.Mutex

	mu      sync.Mutex // protects the fields below
	loaded  bool
	isArray bool
	arr     []string
	keys    []string       // object keys in file order
	vals    map[string]any // secret -> string | map[string]any
}

func newClientStore(path string) *clientStore {
	return &clientStore{path: path, vals: map[string]any{}}
}

func (c *clientStore) enabled() bool { return c.path != "" }

// load (re)reads the clients file. On failure the previous content is kept.
func (c *clientStore) load() error {
	c.fileMu.Lock()
	defer c.fileMu.Unlock()
	return c.loadFileLocked()
}

// modify reloads the file and runs fn (which changes the store and writes it) without letting
// any other load or change in between.
func (c *clientStore) modify(fn func()) error {
	c.fileMu.Lock()
	defer c.fileMu.Unlock()
	if err := c.loadFileLocked(); err != nil {
		return err
	}
	fn()
	return nil
}

// loadFileLocked reads the file; fileMu must be held.
func (c *clientStore) loadFileLocked() error {
	if !c.enabled() {
		return nil
	}
	data, err := os.ReadFile(c.path)
	if err != nil {
		return fmt.Errorf("%q file not found or unreadable: %w", c.path, err)
	}

	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '[' {
		var arr []string
		if err := json.Unmarshal(data, &arr); err != nil {
			return fmt.Errorf("unable to parse the clients file: %w", err)
		}
		c.mu.Lock()
		c.isArray, c.arr, c.keys, c.vals, c.loaded = true, arr, nil, map[string]any{}, true
		c.mu.Unlock()
		for _, k := range arr {
			warnBadHostname(strings.ToLower(k))
		}
		return nil
	}

	keys, vals, err := decodeOrderedObject(data)
	if err != nil {
		return fmt.Errorf("unable to parse the clients file: %w", err)
	}
	c.mu.Lock()
	c.isArray, c.arr, c.keys, c.vals, c.loaded = false, nil, keys, vals, true
	c.mu.Unlock()
	for _, k := range keys {
		if h, ok := hostnameOf(vals[k]); ok {
			warnBadHostname(h)
		}
	}
	return nil
}

// warnBadHostname logs a reserved name that can not work as a subdomain. (Upper case is fine:
// names are used in lower case, as the host of a request always is.)
func warnBadHostname(h string) {
	if !subdomainRe.MatchString(h) {
		log.Printf("Clients file: hostname %q is not a valid subdomain (4-63 letters, digits and dashes); visitors can not reach it", h)
	}
}

func decodeOrderedObject(data []byte) ([]string, map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, nil, errors.New("expected a JSON object or array")
	}
	var keys []string
	vals := map[string]any{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		key, _ := tok.(string)
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, nil, err
		}
		if _, dup := vals[key]; !dup {
			keys = append(keys, key)
		}
		vals[key] = v
	}
	return keys, vals, nil
}

func (c *clientStore) ensureLoaded() {
	c.mu.Lock()
	loaded := c.loaded
	c.mu.Unlock()
	if !loaded {
		if err := c.load(); err != nil {
			log.Printf("Clients file load failed: %v", err)
		}
	}
}

// hostnameOf returns the hostname of a clients file entry, in lower case: the host of a
// request is matched in lower case, so a name like "myHouse" must become tunnel "myhouse".
func hostnameOf(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		return strings.ToLower(t), t != ""
	case map[string]any:
		h, ok := t["hostname"].(string)
		return strings.ToLower(h), ok && h != ""
	}
	return "", false
}

// lookup returns the reserved hostname for a client key.
func (c *clientStore) lookup(key string) (string, bool) {
	if !c.enabled() || key == "" {
		return "", false
	}
	c.ensureLoaded()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isArray {
		if slices.Contains(c.arr, key) {
			return strings.ToLower(key), true
		}
		return "", false
	}
	v, ok := c.vals[key]
	if !ok {
		return "", false
	}
	return hostnameOf(v)
}

func (c *clientStore) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isArray {
		return len(c.arr)
	}
	return len(c.keys)
}

// orderedObject marshals as a JSON object with keys in the given order.
type orderedObject struct {
	keys []string
	vals map[string]any
}

func (o orderedObject) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		vb, err := json.Marshal(o.vals[k])
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// reservedHostnames returns the hostnames of the clients file (in lower case), or nil if the
// file is off or not loaded.
func (c *clientStore) reservedHostnames() map[string]bool {
	if !c.enabled() {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded {
		return nil
	}
	out := map[string]bool{}
	if c.isArray {
		for _, k := range c.arr {
			out[strings.ToLower(k)] = true
		}
		return out
	}
	for _, v := range c.vals {
		if h, ok := hostnameOf(v); ok {
			out[h] = true
		}
	}
	return out
}

// listWithStatus returns the clients list for the API, with an "online" flag per client and,
// when known, "lastSeen": the last time it was online (Unix ms).
func (c *clientStore) listWithStatus(online func(hostname string) bool, lastSeen func(hostname string) int64) any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isArray {
		return slices.Clone(c.arr)
	}
	out := orderedObject{keys: slices.Clone(c.keys), vals: make(map[string]any, len(c.vals))}
	for _, k := range c.keys {
		entry := map[string]any{}
		switch t := c.vals[k].(type) {
		case map[string]any:
			for fk, fv := range t {
				entry[fk] = fv
			}
		case string:
			entry["hostname"] = t
		}
		h, _ := hostnameOf(c.vals[k])
		if h != "" {
			entry["hostname"] = h // the name the tunnel really gets
		}
		entry["online"] = h != "" && online(h)
		if t := lastSeen(h); t > 0 && h != "" {
			entry["lastSeen"] = t
		}
		out.vals[k] = entry
	}
	return out
}

// upsert adds or updates a client from the dashboard/API. body holds "secret", optionally
// "newsecret", and any other fields to store. Returns an HTTP status and error message.
func (c *clientStore) upsert(hostname string, body map[string]any) (int, string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.isArray {
		if !slices.ContainsFunc(c.arr, func(k string) bool { return strings.EqualFold(k, hostname) }) {
			c.arr = append(c.arr, hostname)
		}
		if err := c.writeLocked(); err != nil {
			return http.StatusInternalServerError, "Failed to write clients file"
		}
		return http.StatusOK, ""
	}

	secret, _ := body["secret"].(string)
	if body == nil || secret == "" {
		return http.StatusNotFound, "Invalid JSON data"
	}

	// hostname reserved by another client?
	for _, k := range c.keys {
		if h, _ := hostnameOf(c.vals[k]); h == hostname && k != secret {
			return http.StatusConflict, "Conflict - hostname reserved by another client!"
		}
	}

	entry := make(map[string]any, len(body))
	for k, v := range body {
		if k != "secret" && k != "newsecret" {
			entry[k] = v
		}
	}
	entry["hostname"] = hostname

	newSecret, _ := body["newsecret"].(string)
	if newSecret != "" && newSecret != secret {
		if _, used := c.vals[newSecret]; used {
			return http.StatusConflict, "Conflict - secret used by another client!"
		}
		// rename the key in place (or append if the old secret did not exist)
		if i := slices.Index(c.keys, secret); i >= 0 {
			c.keys[i] = newSecret
			delete(c.vals, secret)
		} else {
			c.keys = append(c.keys, newSecret)
		}
		c.vals[newSecret] = entry
	} else {
		if _, exists := c.vals[secret]; !exists {
			c.keys = append(c.keys, secret)
		}
		c.vals[secret] = entry
	}

	if err := c.writeLocked(); err != nil {
		return http.StatusInternalServerError, "Failed to write clients file"
	}
	return http.StatusOK, ""
}

// remove deletes every client with the given hostname. found reports whether any existed.
func (c *clientStore) remove(hostname string) (found bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isArray {
		before := len(c.arr)
		c.arr = slices.DeleteFunc(c.arr, func(k string) bool { return strings.EqualFold(k, hostname) })
		found = len(c.arr) != before
	} else {
		c.keys = slices.DeleteFunc(c.keys, func(k string) bool {
			if h, _ := hostnameOf(c.vals[k]); h == hostname {
				delete(c.vals, k)
				found = true
				return true
			}
			return false
		})
	}
	if !found {
		return false, nil
	}
	return true, c.writeLocked()
}

// writeLocked writes the file in place (not via rename) so ownership and ACLs are kept. That is
// not atomic, so the current content is first copied to <file>.bak, and the new content is
// synced to disk before returning.
func (c *clientStore) writeLocked() error {
	var v any = orderedObject{keys: c.keys, vals: c.vals}
	if c.isArray {
		v = c.arr
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}

	// The backup is best effort: the folder may not be writable for the service user (create
	// the .bak file once, owned by that user, to enable it).
	if old, err := os.ReadFile(c.path); err == nil && len(bytes.TrimSpace(old)) > 0 {
		if err := os.WriteFile(c.path+".bak", old, 0o600); err != nil {
			log.Printf("Clients file backup failed (the file is still saved): %v", err)
		}
	}

	f, err := os.OpenFile(c.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return fmt.Errorf("failed to write clients file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("failed to write clients file: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("failed to sync clients file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to write clients file: %w", err)
	}
	return nil
}

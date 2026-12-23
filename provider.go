package cdnrealip

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	userAgent        = "traefik-plugin-cdn/1.0 (+https://github.com/aldy505/traefik-plugin-cdn)"
	maxResponseBytes = 8 << 20
)

// vendorSpec describes where a vendor publishes its edge ranges and which
// headers carry the visitor IP.
type vendorSpec struct {
	name            string
	urls            []string
	cidrs           []string
	clientIPHeaders []string
}

func defaultVendorNames() []string {
	return []string{"cloudflare", "fastly", "gcore", "bunny"}
}

// builtinVendorSpecs returns the supported CDNs.
func builtinVendorSpecs() map[string]vendorSpec {
	return map[string]vendorSpec{
		// https://developers.cloudflare.com/api/resources/ips/methods/list/
		// CF-Connecting-IP is always present. True-Client-IP is Enterprise only.
		"cloudflare": {
			name:            "cloudflare",
			urls:            []string{"https://api.cloudflare.com/client/v4/ips"},
			clientIPHeaders: []string{"CF-Connecting-IP", "True-Client-IP", headerXForwardedFor},
		},
		// https://www.fastly.com/documentation/reference/http/http-headers/Fastly-Client-IP/
		// The value is not protected at the edge unless VCL pins it, so
		// Fastly-Client-IP is only trusted from a Fastly edge address.
		"fastly": {
			name:            "fastly",
			urls:            []string{"https://api.fastly.com/public-ip-list"},
			clientIPHeaders: []string{"Fastly-Client-IP", headerXForwardedFor},
		},
		// https://api.gcore.com/cdn/public-ip-list
		"gcore": {
			name:            "gcore",
			urls:            []string{"https://api.gcore.com/cdn/public-ip-list"},
			clientIPHeaders: []string{headerXRealIP, headerXForwardedFor},
		},
		// https://bunny.net/docs/cdn/ip-addresses/
		// Bunny replaces X-Real-IP and X-Forwarded-For with the visitor IP.
		"bunny": {
			name: "bunny",
			urls: []string{
				"https://api.bunny.net/system/edgeserverlist",
				"https://api.bunny.net/system/edgeserverlist/ipv6",
			},
			clientIPHeaders: []string{headerXRealIP, headerXForwardedFor},
		},
	}
}

// ipStore holds the current matcher. The matcher is immutable, so requests read
// the pointer under a read lock and match without it.
type ipStore struct {
	mu        sync.RWMutex
	set       *ipSet
	updatedAt time.Time
}

func (s *ipStore) get() *ipSet {
	s.mu.RLock()
	set := s.set
	s.mu.RUnlock()
	return set
}

func (s *ipStore) replace(set *ipSet, at time.Time) {
	s.mu.Lock()
	s.set = set
	s.updatedAt = at
	s.mu.Unlock()
}

type runtimeOptions struct {
	client   *http.Client
	interval time.Duration
	cacheDir string
	debug    bool
}

type vendorRuntime struct {
	spec     vendorSpec
	store    *ipStore
	cacheDir string
	debug    bool
}

// The lists are shared by every middleware instance that uses the same vendor
// definition, so Traefik reloads and multiple routers do not multiply fetches.
var (
	registryMu sync.Mutex
	registry   = make(map[string]*vendorRuntime)
)

func (s vendorSpec) registryKey() string {
	return s.name + "|" + strings.Join(s.urls, ",") + "|" + strings.Join(s.cidrs, ",")
}

// acquireStore returns the shared store for spec, loading any cached list and
// starting the refresher exactly once.
func acquireStore(spec vendorSpec, opts runtimeOptions) (*ipStore, error) {
	key := spec.registryKey()

	registryMu.Lock()
	if rt, ok := registry[key]; ok {
		registryMu.Unlock()
		return rt.store, nil
	}

	rt := &vendorRuntime{spec: spec, store: &ipStore{}, cacheDir: opts.cacheDir, debug: opts.debug}

	if len(spec.urls) == 0 {
		set, err := newIPSet(spec.cidrs)
		if err != nil {
			registryMu.Unlock()
			return nil, fmt.Errorf("traefik-plugin-cdn: vendor %q: %w", spec.name, err)
		}
		rt.store.replace(set, time.Now())
		registry[key] = rt
		registryMu.Unlock()
		return rt.store, nil
	}

	if opts.cacheDir != "" {
		path := cachePath(opts.cacheDir, spec)
		if set, at, err := loadCache(path); err == nil {
			rt.store.replace(set, at)
			rt.debugf("loaded %d networks from %s", set.count(), path)
		} else if !os.IsNotExist(err) {
			rt.logf("cache read failed: %v", err)
		}
	}

	registry[key] = rt
	registryMu.Unlock()

	// The refresher lives as long as the process: the store is shared between
	// middleware instances, and Traefik cancels a plugin's context when it
	// rebuilds its configuration. Stopping here could hand a dead store to the
	// next instance.
	go rt.run(opts)
	return rt.store, nil
}

const initialRetryInterval = time.Minute

func (rt *vendorRuntime) run(opts runtimeOptions) {
	retry := initialRetryInterval
	delay := time.Duration(0)

	for {
		if delay > 0 {
			time.Sleep(delay)
		}
		delay, retry = nextDelay(opts.interval, retry, rt.refresh(opts.client))
	}
}

// nextDelay returns the wait before the next refresh and the retry delay to use
// after it. Successes wait for the configured interval; failures back off from
// one minute up to that interval.
func nextDelay(interval, retry time.Duration, ok bool) (time.Duration, time.Duration) {
	if ok {
		return interval, initialRetryInterval
	}
	base := initialRetryInterval
	if interval < base {
		base = interval
	}
	if retry <= 0 || retry > interval {
		retry = base
	}
	delay := retry
	retry *= 2
	if retry > interval {
		retry = interval
	}
	return delay, retry
}

// refresh fetches every URL and swaps the matcher only when the whole list was
// retrieved and parsed, so a failed fetch never shrinks the trusted set.
func (rt *vendorRuntime) refresh(client *http.Client) bool {
	addresses := make([]string, 0, 128)
	addresses = append(addresses, rt.spec.cidrs...)

	for _, url := range rt.spec.urls {
		fetched, err := fetchAddresses(client, url)
		if err != nil {
			rt.logf("refresh failed: %v", err)
			return false
		}
		addresses = append(addresses, fetched...)
	}

	set, err := newIPSet(addresses)
	if err != nil {
		rt.logf("refresh failed: %v", err)
		return false
	}
	if set.empty() {
		rt.logf("refresh failed: no addresses returned")
		return false
	}

	now := time.Now()
	rt.store.replace(set, now)

	if rt.cacheDir != "" {
		if err := saveCache(cachePath(rt.cacheDir, rt.spec), addresses, now); err != nil {
			rt.logf("cache write failed: %v", err)
		}
	}
	rt.debugf("refreshed %d networks from %d sources", set.count(), len(rt.spec.urls))
	return true
}

func (rt *vendorRuntime) logf(format string, args ...interface{}) {
	fmt.Printf("[traefik-plugin-cdn] vendor=%s "+format+"\n", append([]interface{}{rt.spec.name}, args...)...)
}

func (rt *vendorRuntime) debugf(format string, args ...interface{}) {
	if rt.debug {
		rt.logf(format, args...)
	}
}

func fetchAddresses(client *http.Client, url string) ([]string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json, text/plain;q=0.9, */*;q=0.1")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: unexpected status %d", url, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("%s: response exceeds %d bytes", url, maxResponseBytes)
	}

	addresses, err := collectAddresses(body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	return addresses, nil
}

// collectAddresses understands plain text lists and JSON documents. For JSON it
// collects every string that parses as an IP or CIDR, which covers the shapes
// used by Cloudflare (result.ipv4_cidrs), Fastly (addresses), Gcore (addresses,
// addresses_v6) and Bunny (flat array of hosts).
func collectAddresses(body []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty response")
	}

	if trimmed[0] == '{' || trimmed[0] == '[' {
		var document interface{}
		if err := json.Unmarshal(trimmed, &document); err != nil {
			return nil, fmt.Errorf("invalid JSON: %w", err)
		}
		addresses := make([]string, 0, 64)
		walkJSON(document, &addresses)
		if len(addresses) == 0 {
			return nil, fmt.Errorf("no IP addresses in JSON response")
		}
		return addresses, nil
	}

	lines := strings.Split(string(trimmed), "\n")
	addresses := make([]string, 0, len(lines))
	for _, line := range lines {
		if hash := strings.IndexByte(line, '#'); hash >= 0 {
			line = line[:hash]
		}
		line = strings.TrimSpace(line)
		if line == "" || !validAddress(line) {
			continue
		}
		addresses = append(addresses, line)
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("no IP addresses in plain text response")
	}
	return addresses, nil
}

func walkJSON(value interface{}, out *[]string) {
	switch v := value.(type) {
	case string:
		if validAddress(v) {
			*out = append(*out, v)
		}
	case []interface{}:
		for _, item := range v {
			walkJSON(item, out)
		}
	case map[string]interface{}:
		for _, item := range v {
			walkJSON(item, out)
		}
	}
}

type cacheFile struct {
	UpdatedAt time.Time `json:"updatedAt"`
	Addresses []string  `json:"addresses"`
}

// cachePath includes a digest of the definition so changing a vendor's URLs
// cannot load a list fetched for a different definition from a shared cache.
func cachePath(dir string, spec vendorSpec) string {
	h := fnv.New64a()
	h.Write([]byte(spec.registryKey()))
	return filepath.Join(dir, sanitizeName(spec.name)+"-"+fmt.Sprintf("%x", h.Sum64())+".json")
}

func sanitizeName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func loadCache(path string) (*ipSet, time.Time, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	var cached cacheFile
	if err := json.Unmarshal(data, &cached); err != nil {
		return nil, time.Time{}, fmt.Errorf("%s: %w", path, err)
	}
	set, err := newIPSet(cached.Addresses)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%s: %w", path, err)
	}
	if set.empty() {
		return nil, time.Time{}, fmt.Errorf("%s: no addresses", path)
	}
	return set, cached.UpdatedAt, nil
}

func saveCache(path string, addresses []string, at time.Time) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(cacheFile{UpdatedAt: at, Addresses: addresses})
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".cdn-realip-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

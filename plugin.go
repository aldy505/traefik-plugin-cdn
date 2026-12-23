// Package cdnrealip is a Traefik middleware that restores the real visitor IP
// headers (X-Real-IP and X-Forwarded-For) when a request reaches Traefik from a
// known CDN edge node.
package cdnrealip

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	headerXRealIP       = "X-Real-IP"
	headerXForwardedFor = "X-Forwarded-For"
	headerForwarded     = "Forwarded"

	forwardedForReplace  = "replace"
	forwardedForAppend   = "append"
	forwardedForPrepend  = "prepend"
	forwardedForPreserve = "preserve"
)

const (
	defaultRefreshInterval = 12 * time.Hour
	minRefreshInterval     = 5 * time.Minute
	defaultHTTPTimeout     = 10 * time.Second
	minHTTPTimeout         = time.Second
)

// Config is the plugin configuration.
type Config struct {
	// Vendors selects the built-in CDN providers to trust. Defaults to
	// cloudflare, fastly, gcore and bunny.
	Vendors []string `json:"vendors,omitempty"`
	// ClientIPHeaders overrides the client IP header priority of a built-in
	// vendor. Keys are vendor names, values are header names in priority order.
	ClientIPHeaders map[string][]string `json:"clientIPHeaders,omitempty"`
	// ExtraVendors adds providers that are not built in.
	ExtraVendors []VendorConfig `json:"extraVendors,omitempty"`
	// RefreshInterval controls how often the IP lists are fetched. Minimum 5m.
	RefreshInterval string `json:"refreshInterval,omitempty"`
	// HTTPTimeout bounds a single list fetch. Minimum 1s.
	HTTPTimeout string `json:"httpTimeout,omitempty"`
	// CacheDir persists the last successfully fetched lists so a restart can
	// trust known CDN ranges before the first fetch completes.
	CacheDir string `json:"cacheDir,omitempty"`
	// ForwardedForMode is one of replace (default), append, prepend or preserve.
	ForwardedForMode string `json:"forwardedForMode,omitempty"`
	// StripUntrustedCDNHeaders removes vendor-specific client IP headers from
	// requests that do not come from that vendor, preventing header spoofing
	// downstream. X-Real-IP, X-Forwarded-For and Forwarded are left alone.
	StripUntrustedCDNHeaders bool `json:"stripUntrustedCDNHeaders,omitempty"`
	// Debug logs every rewrite decision.
	Debug bool `json:"debug,omitempty"`
}

// VendorConfig describes a CDN provider that is not built in.
type VendorConfig struct {
	// Name identifies the vendor in logs and cache files.
	Name string `json:"name,omitempty"`
	// URLs return the vendor's current IP list, as plain text (one address per
	// line) or JSON. Any string that parses as an IP or CIDR is collected.
	URLs []string `json:"urls,omitempty"`
	// CIDRs are statically trusted ranges, merged with the fetched lists.
	CIDRs []string `json:"cidrs,omitempty"`
	// ClientIPHeaders are the request headers carrying the visitor IP, in
	// priority order.
	ClientIPHeaders []string `json:"clientIPHeaders,omitempty"`
}

// CreateConfig creates the default plugin configuration.
func CreateConfig() *Config {
	return &Config{
		Vendors:          nil,
		ForwardedForMode: forwardedForReplace,
	}
}

// Middleware rewrites forwarding headers for requests coming from trusted CDNs.
type Middleware struct {
	next                     http.Handler
	name                     string
	vendors                  []*vendor
	forwardedForMode         string
	stripUntrustedCDNHeaders bool
	debug                    bool
}

type vendor struct {
	spec  vendorSpec
	store *ipStore
	warn  *sync.Once
}

// New creates the middleware. The context is part of the plugin contract; the
// IP list refreshers live for the process so a configuration reload cannot
// leave a shared store without one.
func New(_ context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	if next == nil {
		return nil, fmt.Errorf("traefik-plugin-cdn: next handler is required")
	}
	if config == nil {
		return nil, fmt.Errorf("traefik-plugin-cdn: config is required")
	}

	forwardedForMode, err := normalizeForwardedForMode(config.ForwardedForMode)
	if err != nil {
		return nil, err
	}
	refreshInterval, err := parseDurationOption("refreshInterval", config.RefreshInterval, defaultRefreshInterval, minRefreshInterval)
	if err != nil {
		return nil, err
	}
	httpTimeout, err := parseDurationOption("httpTimeout", config.HTTPTimeout, defaultHTTPTimeout, minHTTPTimeout)
	if err != nil {
		return nil, err
	}

	opts := runtimeOptions{
		client:   &http.Client{Timeout: httpTimeout},
		interval: refreshInterval,
		cacheDir: strings.TrimSpace(config.CacheDir),
		debug:    config.Debug,
	}

	overrides := make(map[string][]string, len(config.ClientIPHeaders))
	for key, headers := range config.ClientIPHeaders {
		overrides[strings.ToLower(strings.TrimSpace(key))] = headers
	}

	builtins := builtinVendorSpecs()
	names := config.Vendors
	if len(names) == 0 {
		names = defaultVendorNames()
	}

	m := &Middleware{
		next:                     next,
		name:                     name,
		forwardedForMode:         forwardedForMode,
		stripUntrustedCDNHeaders: config.StripUntrustedCDNHeaders,
		debug:                    config.Debug,
	}

	seen := make(map[string]bool, len(names)+len(config.ExtraVendors))
	for _, configured := range names {
		key := strings.ToLower(strings.TrimSpace(configured))
		if key == "" {
			continue
		}
		spec, ok := builtins[key]
		if !ok {
			return nil, fmt.Errorf("traefik-plugin-cdn: unknown vendor %q", configured)
		}
		if seen[key] {
			continue
		}
		seen[key] = true

		if headers, ok := overrides[key]; ok {
			cleaned := make([]string, 0, len(headers))
			for _, header := range headers {
				if header = strings.TrimSpace(header); header != "" {
					cleaned = append(cleaned, header)
				}
			}
			if len(cleaned) == 0 {
				return nil, fmt.Errorf("traefik-plugin-cdn: clientIPHeaders override for vendor %q is empty", key)
			}
			spec.clientIPHeaders = cleaned
		}
		store, err := acquireStore(spec, opts)
		if err != nil {
			return nil, err
		}
		m.vendors = append(m.vendors, &vendor{spec: spec, store: store, warn: &sync.Once{}})
	}

	for _, extra := range config.ExtraVendors {
		spec, err := extra.spec()
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(spec.name)
		if seen[key] {
			return nil, fmt.Errorf("traefik-plugin-cdn: duplicate vendor %q", spec.name)
		}
		seen[key] = true

		store, err := acquireStore(spec, opts)
		if err != nil {
			return nil, err
		}
		m.vendors = append(m.vendors, &vendor{spec: spec, store: store, warn: &sync.Once{}})
	}

	if len(m.vendors) == 0 {
		return nil, fmt.Errorf("traefik-plugin-cdn: no vendors configured")
	}

	return m, nil
}

func (c VendorConfig) spec() (vendorSpec, error) {
	name := strings.TrimSpace(c.Name)
	if name == "" {
		return vendorSpec{}, fmt.Errorf("traefik-plugin-cdn: extraVendors entry is missing a name")
	}
	if len(c.ClientIPHeaders) == 0 {
		return vendorSpec{}, fmt.Errorf("traefik-plugin-cdn: vendor %q is missing clientIPHeaders", name)
	}
	if len(c.URLs) == 0 && len(c.CIDRs) == 0 {
		return vendorSpec{}, fmt.Errorf("traefik-plugin-cdn: vendor %q needs urls or cidrs", name)
	}
	headers := make([]string, 0, len(c.ClientIPHeaders))
	for _, header := range c.ClientIPHeaders {
		header = strings.TrimSpace(header)
		if header == "" {
			continue
		}
		headers = append(headers, header)
	}
	if len(headers) == 0 {
		return vendorSpec{}, fmt.Errorf("traefik-plugin-cdn: vendor %q is missing clientIPHeaders", name)
	}
	return vendorSpec{
		name:            name,
		urls:            append([]string(nil), c.URLs...),
		cidrs:           append([]string(nil), c.CIDRs...),
		clientIPHeaders: headers,
	}, nil
}

func (m *Middleware) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	remote := remoteIP(req.RemoteAddr)
	matched := false

	if remote != nil {
		for _, v := range m.vendors {
			if !v.store.get().contains(remote) {
				continue
			}
			matched = true
			clientIP := clientIPFromHeaders(req.Header, v.spec.clientIPHeaders)
			if clientIP == "" {
				m.debugf("vendor %s matched %s but none of %v carried a valid IP", v.spec.name, remote, v.spec.clientIPHeaders)
				break
			}
			// Traefik's entrypoint strips untrusted X-Real-IP/X-Forwarded-For
			// values and sets X-Real-IP to the peer before middlewares run. A
			// "visitor" equal to the edge is that replacement, not a real client:
			// rewriting would only duplicate the edge address downstream.
			if clientIP == remote.String() {
				v.warnOnce()
				m.debugf("vendor %s: resolved IP equals the edge %s, skipping rewrite", v.spec.name, remote)
				break
			}
			req.Header.Set(headerXRealIP, clientIP)
			applyForwardedFor(req.Header, clientIP, m.forwardedForMode)
			m.debugf("vendor %s: remote %s, visitor %s, mode %s", v.spec.name, remote, clientIP, m.forwardedForMode)
			break
		}
	}

	if !matched && m.stripUntrustedCDNHeaders {
		m.stripCDNHeaders(req.Header)
	}

	m.next.ServeHTTP(rw, req)
}

// stripCDNHeaders removes headers that only a CDN is allowed to set. Generic
// forwarding headers are kept: Traefik and upstream proxies legitimately use
// them, and rewriting them here would break unrelated setups.
func (m *Middleware) stripCDNHeaders(h http.Header) {
	for _, v := range m.vendors {
		for _, header := range v.spec.clientIPHeaders {
			if isGenericForwardingHeader(header) {
				continue
			}
			h.Del(header)
		}
	}
}

func (v *vendor) warnOnce() {
	if v.warn == nil {
		return
	}
	v.warn.Do(func() {
		fmt.Printf("[traefik-plugin-cdn] vendor=%s: resolved visitor IP equals the edge IP; the client IP header was likely removed by Traefik's forwardedHeaders sanitization. Add this vendor's ranges to entryPoints.<name>.forwardedHeaders.trustedIPs to preserve it. Skipping rewrite.\n", v.spec.name)
	})
}

func (m *Middleware) debugf(format string, args ...interface{}) {
	if m.debug {
		fmt.Printf("[traefik-plugin-cdn] middleware=%s %s\n", m.name, fmt.Sprintf(format, args...))
	}
}

func isGenericForwardingHeader(header string) bool {
	return strings.EqualFold(header, headerXRealIP) ||
		strings.EqualFold(header, headerXForwardedFor) ||
		strings.EqualFold(header, headerForwarded)
}

func normalizeForwardedForMode(value string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(value))
	switch mode {
	case "":
		return forwardedForReplace, nil
	case forwardedForReplace, forwardedForAppend, forwardedForPrepend, forwardedForPreserve:
		return mode, nil
	default:
		return "", fmt.Errorf("traefik-plugin-cdn: invalid forwardedForMode %q (want replace, append, prepend or preserve)", value)
	}
}

func parseDurationOption(field, value string, fallback, minimum time.Duration) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("traefik-plugin-cdn: invalid %s %q: %w", field, value, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("traefik-plugin-cdn: %s must be positive", field)
	}
	if d < minimum {
		d = minimum
	}
	return d, nil
}

// applyForwardedFor rewrites X-Forwarded-For according to the configured mode.
// replace is the default: CDN-added chains are inconsistent (Bunny replaces the
// header, Cloudflare appends to whatever the visitor sent), so only the client
// IP we validated is trustworthy.
func applyForwardedFor(h http.Header, clientIP, mode string) {
	switch mode {
	case forwardedForPreserve:
		return
	case forwardedForAppend:
		if prior := strings.TrimSpace(h.Get(headerXForwardedFor)); prior != "" {
			h.Set(headerXForwardedFor, prior+", "+clientIP)
			return
		}
		h.Set(headerXForwardedFor, clientIP)
	case forwardedForPrepend:
		if prior := strings.TrimSpace(h.Get(headerXForwardedFor)); prior != "" {
			h.Set(headerXForwardedFor, clientIP+", "+prior)
			return
		}
		h.Set(headerXForwardedFor, clientIP)
	default:
		h.Set(headerXForwardedFor, clientIP)
	}
}

// clientIPFromHeaders returns the rightmost valid IP found in the first header
// that carries one. The rightmost entry is the one the CDN appended, so a
// visitor-supplied prefix cannot spoof it.
func clientIPFromHeaders(h http.Header, headers []string) string {
	for _, header := range headers {
		value := h.Get(header)
		if value == "" {
			continue
		}
		if ip := lastValidIP(value); ip != "" {
			return ip
		}
	}
	return ""
}

func lastValidIP(value string) string {
	end := len(value)
	for end > 0 {
		start := strings.LastIndexByte(value[:end], ',') + 1
		if ip := normalizeIP(value[start:end]); ip != "" {
			return ip
		}
		if start == 0 {
			break
		}
		end = start - 1
	}
	return ""
}

// normalizeIP accepts an IP, ip:port, [ipv6]:port, [ipv6] or an IPv6 zone and
// returns the canonical IP, or "" when the value is not an IP address.
func normalizeIP(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	if value[0] == '[' {
		if close := strings.IndexByte(value, ']'); close > 0 {
			value = value[1:close]
		}
	} else if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	if zone := strings.IndexByte(value, '%'); zone >= 0 {
		value = value[:zone]
	}
	ip := net.ParseIP(value)
	if ip == nil {
		return ""
	}
	return ip.String()
}

func remoteIP(remoteAddr string) net.IP {
	if remoteAddr == "" {
		return nil
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	if zone := strings.IndexByte(host, '%'); zone >= 0 {
		host = host[:zone]
	}
	return net.ParseIP(strings.Trim(host, "[]"))
}

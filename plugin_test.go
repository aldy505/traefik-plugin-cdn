package cdnrealip

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type headerCapture struct {
	headers http.Header
}

func (c *headerCapture) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	c.headers = r.Header.Clone()
}

func staticVendor(t *testing.T, name string, cidrs, headers []string) *vendor {
	t.Helper()
	set, err := newIPSet(cidrs)
	if err != nil {
		t.Fatalf("newIPSet: %v", err)
	}
	store := &ipStore{}
	store.replace(set, time.Now())
	return &vendor{spec: vendorSpec{name: name, clientIPHeaders: headers}, store: store}
}

func testMiddleware(t *testing.T, mode string, vendors ...*vendor) (*Middleware, *headerCapture) {
	t.Helper()
	next := &headerCapture{}
	return &Middleware{next: next, forwardedForMode: mode, vendors: vendors}, next
}

func serve(m *Middleware, remoteAddr string, headers map[string]string) http.Header {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = remoteAddr
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	next := m.next.(*headerCapture)
	m.ServeHTTP(httptest.NewRecorder(), req)
	return next.headers
}

func TestTrustedVendorRewritesHeaders(t *testing.T) {
	cf := staticVendor(t, "cloudflare", []string{"173.245.48.0/20"}, []string{"CF-Connecting-IP", "True-Client-IP", headerXForwardedFor})

	tests := []struct {
		name        string
		mode        string
		incomingXFF string
		wantXFF     string
	}{
		{"replace", forwardedForReplace, "198.51.100.1, 10.0.0.1", "203.0.113.5"},
		{"append", forwardedForAppend, "198.51.100.1", "198.51.100.1, 203.0.113.5"},
		{"append empty", forwardedForAppend, "", "203.0.113.5"},
		{"prepend", forwardedForPrepend, "198.51.100.1", "203.0.113.5, 198.51.100.1"},
		{"prepend empty", forwardedForPrepend, "", "203.0.113.5"},
		{"preserve", forwardedForPreserve, "198.51.100.1", "198.51.100.1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := testMiddleware(t, tc.mode, cf)
			headers := serve(m, "173.245.48.10:443", map[string]string{
				"CF-Connecting-IP":  "203.0.113.5",
				headerXForwardedFor: tc.incomingXFF,
			})
			if got := headers.Get(headerXRealIP); got != "203.0.113.5" {
				t.Errorf("X-Real-IP = %q, want %q", got, "203.0.113.5")
			}
			if got := headers.Get(headerXForwardedFor); got != tc.wantXFF {
				t.Errorf("X-Forwarded-For = %q, want %q", got, tc.wantXFF)
			}
		})
	}
}

func TestUntrustedSourceLeavesHeadersAlone(t *testing.T) {
	cf := staticVendor(t, "cloudflare", []string{"173.245.48.0/20"}, []string{"CF-Connecting-IP", headerXForwardedFor})
	m, _ := testMiddleware(t, forwardedForReplace, cf)

	headers := serve(m, "192.0.2.10:443", map[string]string{
		"CF-Connecting-IP":  "203.0.113.5",
		headerXRealIP:       "192.0.2.10",
		headerXForwardedFor: "198.51.100.1",
	})

	if got := headers.Get("CF-Connecting-IP"); got != "203.0.113.5" {
		t.Errorf("CDN header should be untouched by default, got %q", got)
	}
	if got := headers.Get(headerXRealIP); got != "192.0.2.10" {
		t.Errorf("X-Real-IP = %q, want unchanged", got)
	}
	if got := headers.Get(headerXForwardedFor); got != "198.51.100.1" {
		t.Errorf("X-Forwarded-For = %q, want unchanged", got)
	}
}

func TestHeaderPriorityAndFallbacks(t *testing.T) {
	cf := staticVendor(t, "cloudflare", []string{"173.245.48.0/20"}, []string{"CF-Connecting-IP", "True-Client-IP", headerXForwardedFor})
	m, _ := testMiddleware(t, forwardedForReplace, cf)

	tests := []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{
			name:    "connecting ip wins over true client ip",
			headers: map[string]string{"CF-Connecting-IP": "203.0.113.5", "True-Client-IP": "203.0.113.6"},
			want:    "203.0.113.5",
		},
		{
			name:    "invalid connecting ip falls through",
			headers: map[string]string{"CF-Connecting-IP": "unknown", "True-Client-IP": "203.0.113.6"},
			want:    "203.0.113.6",
		},
		{
			name:    "forwarded for uses rightmost entry",
			headers: map[string]string{headerXForwardedFor: "203.0.113.1, 203.0.113.2"},
			want:    "203.0.113.2",
		},
		{
			name:    "garbage suffix is skipped",
			headers: map[string]string{headerXForwardedFor: "203.0.113.7, not-an-ip"},
			want:    "203.0.113.7",
		},
		{
			name:    "host port is normalized",
			headers: map[string]string{"CF-Connecting-IP": "203.0.113.8:1234"},
			want:    "203.0.113.8",
		},
		{
			name:    "ipv6 is normalized",
			headers: map[string]string{"CF-Connecting-IP": "2001:0db8:0000:0000:0000:0000:0000:0009"},
			want:    "2001:db8::9",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			headers := serve(m, "173.245.48.10:443", tc.headers)
			if got := headers.Get(headerXRealIP); got != tc.want {
				t.Errorf("X-Real-IP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEdgeAddressInHeaderIsNotRewritten(t *testing.T) {
	v := staticVendor(t, "gcore", []string{"92.223.40.0/24"}, []string{headerXRealIP, headerXForwardedFor})
	m, _ := testMiddleware(t, forwardedForReplace, v)

	// Traefik's entrypoint sets X-Real-Ip to the peer after stripping
	// untrusted forwarding headers. That must not be forwarded as a visitor.
	headers := serve(m, "92.223.40.16:443", map[string]string{
		headerXRealIP:       "92.223.40.16",
		headerXForwardedFor: "92.223.40.16",
	})

	if got := headers.Get(headerXRealIP); got != "92.223.40.16" {
		t.Errorf("X-Real-IP = %q, want unchanged", got)
	}
	if got := headers.Get(headerXForwardedFor); got != "92.223.40.16" {
		t.Errorf("X-Forwarded-For = %q, want no duplicated edge entry", got)
	}
}

func TestTrustedSourceWithoutValidHeader(t *testing.T) {
	cf := staticVendor(t, "cloudflare", []string{"173.245.48.0/20"}, []string{"CF-Connecting-IP"})
	m, _ := testMiddleware(t, forwardedForReplace, cf)

	headers := serve(m, "173.245.48.10:443", map[string]string{})
	if got := headers.Get(headerXRealIP); got != "" {
		t.Errorf("X-Real-IP = %q, want unset", got)
	}
	if got := headers.Get(headerXForwardedFor); got != "" {
		t.Errorf("X-Forwarded-For = %q, want unset", got)
	}
}

func TestStripUntrustedCDNHeaders(t *testing.T) {
	cf := staticVendor(t, "cloudflare", []string{"173.245.48.0/20"}, []string{"CF-Connecting-IP", "True-Client-IP", headerXForwardedFor})
	m, _ := testMiddleware(t, forwardedForReplace, cf)
	m.stripUntrustedCDNHeaders = true

	headers := serve(m, "192.0.2.10:443", map[string]string{
		"CF-Connecting-IP":  "203.0.113.5",
		"True-Client-IP":    "203.0.113.6",
		headerXRealIP:       "192.0.2.10",
		headerXForwardedFor: "198.51.100.1",
	})

	if got := headers.Get("CF-Connecting-IP"); got != "" {
		t.Errorf("CF-Connecting-IP should be stripped, got %q", got)
	}
	if got := headers.Get("True-Client-IP"); got != "" {
		t.Errorf("True-Client-IP should be stripped, got %q", got)
	}
	if got := headers.Get(headerXRealIP); got != "192.0.2.10" {
		t.Errorf("X-Real-IP should be kept, got %q", got)
	}
	if got := headers.Get(headerXForwardedFor); got != "198.51.100.1" {
		t.Errorf("X-Forwarded-For should be kept, got %q", got)
	}
}

func TestFirstMatchingVendorWins(t *testing.T) {
	first := staticVendor(t, "first", []string{"173.245.48.0/20"}, []string{"X-First-IP"})
	second := staticVendor(t, "second", []string{"173.245.48.0/20"}, []string{"X-Second-IP"})
	m, _ := testMiddleware(t, forwardedForReplace, first, second)

	headers := serve(m, "173.245.48.10:443", map[string]string{
		"X-First-IP":  "203.0.113.5",
		"X-Second-IP": "203.0.113.6",
	})
	if got := headers.Get(headerXRealIP); got != "203.0.113.5" {
		t.Errorf("X-Real-IP = %q, want the first vendor's value", got)
	}
}

func TestNewValidation(t *testing.T) {
	next := &headerCapture{}
	validExtra := VendorConfig{
		Name:            "edge",
		CIDRs:           []string{"10.0.0.0/8"},
		ClientIPHeaders: []string{"X-Edge-IP"},
	}

	tests := []struct {
		name   string
		config *Config
	}{
		{"nil config", nil},
		{"unknown vendor", &Config{Vendors: []string{"akamai"}}},
		{"invalid mode", &Config{Vendors: []string{"cloudflare"}, ForwardedForMode: "merge"}},
		{"invalid refresh interval", &Config{RefreshInterval: "soon"}},
		{"invalid http timeout", &Config{HTTPTimeout: "-1s"}},
		{"extra vendor without headers", &Config{ExtraVendors: []VendorConfig{{Name: "edge", CIDRs: []string{"10.0.0.0/8"}}}}},
		{"extra vendor without sources", &Config{ExtraVendors: []VendorConfig{{Name: "edge", ClientIPHeaders: []string{"X-Edge-IP"}}}}},
		{"duplicate vendor", &Config{ExtraVendors: []VendorConfig{validExtra, validExtra}}},
		{"empty header override", &Config{Vendors: []string{"cloudflare"}, ClientIPHeaders: map[string][]string{"cloudflare": {"  "}}}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(context.Background(), next, tc.config, "test"); err == nil {
				t.Fatal("New should fail")
			}
		})
	}
}

func TestNewWithStaticVendor(t *testing.T) {
	next := &headerCapture{}
	config := &Config{
		ExtraVendors: []VendorConfig{{
			Name:            "edge",
			CIDRs:           []string{"10.0.0.0/8", "2001:db8::/32"},
			ClientIPHeaders: []string{"X-Edge-IP"},
		}},
		ForwardedForMode: forwardedForAppend,
	}

	handler, err := New(context.Background(), next, config, "test")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "[2001:db8::1]:443"
	req.Header.Set("X-Edge-IP", "203.0.113.9")
	req.Header.Set(headerXForwardedFor, "198.51.100.1")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if got := next.headers.Get(headerXRealIP); got != "203.0.113.9" {
		t.Errorf("X-Real-IP = %q, want %q", got, "203.0.113.9")
	}
	if got := next.headers.Get(headerXForwardedFor); got != "198.51.100.1, 203.0.113.9" {
		t.Errorf("X-Forwarded-For = %q", got)
	}
}

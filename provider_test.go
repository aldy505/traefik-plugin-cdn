package cdnrealip

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func parseIP(t *testing.T, raw string) net.IP {
	t.Helper()
	ip := net.ParseIP(raw)
	if ip == nil {
		t.Fatalf("invalid test IP %q", raw)
	}
	return ip
}

func TestCollectAddresses(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "fastly",
			body: `{"addresses":["23.235.32.0/20","151.101.0.0/16"],"ipv6_addresses":["2a04:4e40::/32"]}`,
			want: []string{"23.235.32.0/20", "151.101.0.0/16", "2a04:4e40::/32"},
		},
		{
			name: "cloudflare",
			body: `{"result":{"ipv4_cidrs":["173.245.48.0/20"],"ipv6_cidrs":["2606:4700::/32"]},"success":true}`,
			want: []string{"173.245.48.0/20", "2606:4700::/32"},
		},
		{
			name: "gcore",
			body: `{"addresses":["92.223.40.16/32"],"addresses_v6":["2001:db8::8/128"]}`,
			want: []string{"92.223.40.16/32", "2001:db8::8/128"},
		},
		{
			name: "bunny",
			body: `["89.187.188.227","2a01:4f8::1"]`,
			want: []string{"89.187.188.227", "2a01:4f8::1"},
		},
		{
			name: "plain text with comments and noise",
			body: "# list\n\n23.235.32.0/20\nnot-an-ip\n2a04:4e40::/32\n",
			want: []string{"23.235.32.0/20", "2a04:4e40::/32"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := collectAddresses([]byte(tc.body))
			if err != nil {
				t.Fatalf("collectAddresses: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			// JSON object keys are walked in map order.
			sort.Strings(got)
			want := append([]string(nil), tc.want...)
			sort.Strings(want)
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestCollectAddressesRejectsEmptyAndHTML(t *testing.T) {
	for _, body := range []string{"", "   ", "<html><body>error</body></html>", `{"success":false}`} {
		if _, err := collectAddresses([]byte(body)); err == nil {
			t.Errorf("collectAddresses(%q) should fail", body)
		}
	}
}

func TestRefreshWritesCacheAndKeepsLastGoodList(t *testing.T) {
	var fail bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"addresses":["23.235.32.0/20"],"ipv6_addresses":["2a04:4e40::/32"]}`))
	}))
	defer server.Close()

	cacheDir := t.TempDir()
	rt := &vendorRuntime{
		spec:     vendorSpec{name: "fastly-test", urls: []string{server.URL}},
		store:    &ipStore{},
		cacheDir: cacheDir,
	}

	if ok := rt.refresh(server.Client()); !ok {
		t.Fatal("first refresh should succeed")
	}

	set := rt.store.get()
	if !set.contains(parseIP(t, "23.235.32.10")) || !set.contains(parseIP(t, "2a04:4e40::1")) {
		t.Fatalf("refreshed set is missing expected ranges")
	}
	firstUpdated := rt.store.updatedAt

	path := cachePath(cacheDir, rt.spec)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("cache file not written: %v", err)
	}
	cached, at, err := loadCache(path)
	if err != nil {
		t.Fatalf("loadCache: %v", err)
	}
	if at.IsZero() {
		t.Error("cached timestamp is zero")
	}
	if !cached.contains(parseIP(t, "23.235.32.10")) {
		t.Error("cached set is missing expected range")
	}

	fail = true
	if ok := rt.refresh(server.Client()); ok {
		t.Fatal("refresh should fail when the server errors")
	}

	if rt.store.updatedAt != firstUpdated {
		t.Error("failed refresh should not replace the list")
	}
	if !rt.store.get().contains(parseIP(t, "23.235.32.10")) {
		t.Error("failed refresh dropped the previous list")
	}
}

func TestRefreshRejectsOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(bytes.Repeat([]byte("\n"), maxResponseBytes+1))
	}))
	defer server.Close()

	rt := &vendorRuntime{
		spec:  vendorSpec{name: "huge-test", urls: []string{server.URL}},
		store: &ipStore{},
	}
	if ok := rt.refresh(server.Client()); ok {
		t.Fatal("oversized response should be rejected")
	}
	if rt.store.get() != nil {
		t.Fatal("store should stay empty")
	}
}

func TestLoadCacheRejectsCorruptFiles(t *testing.T) {
	dir := t.TempDir()

	invalid := []string{`not json`, `{"addresses":[]}`, `{"addresses":["nope"]}`}
	for i, body := range invalid {
		path := filepath.Join(dir, "bad"+string(rune('a'+i))+".json")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := loadCache(path); err == nil {
			t.Errorf("loadCache(%q) should fail", body)
		}
	}
}

func TestSaveCacheRequiresParentCreation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "cache")
	path := cachePath(dir, vendorSpec{name: "vendor/name", urls: []string{"https://example.com/ips"}})
	if err := saveCache(path, []string{"10.0.0.0/8"}, time.Now()); err != nil {
		t.Fatalf("saveCache: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("cache file missing: %v", err)
	}
}

func TestNextDelay(t *testing.T) {
	interval := 12 * time.Hour
	tests := []struct {
		name      string
		interval  time.Duration
		retry     time.Duration
		ok        bool
		wantDelay time.Duration
		wantRetry time.Duration
	}{
		{"success resets retry", interval, 4 * time.Minute, true, interval, time.Minute},
		{"first failure", interval, time.Minute, false, time.Minute, 2 * time.Minute},
		{"failure backs off", interval, 8 * time.Minute, false, 8 * time.Minute, 16 * time.Minute},
		{"retry capped at interval", 5 * time.Minute, 4 * time.Minute, false, 4 * time.Minute, 5 * time.Minute},
		{"zero retry starts at one minute", interval, 0, false, time.Minute, 2 * time.Minute},
		{"stale retry above interval resets", 5 * time.Minute, time.Hour, false, time.Minute, 2 * time.Minute},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			delay, retry := nextDelay(tc.interval, tc.retry, tc.ok)
			if delay != tc.wantDelay || retry != tc.wantRetry {
				t.Fatalf("nextDelay() = (%v, %v), want (%v, %v)", delay, retry, tc.wantDelay, tc.wantRetry)
			}
		})
	}
}

func TestAcquireStoreWithStaticCIDRs(t *testing.T) {
	store, err := acquireStore(vendorSpec{
		name:  "static-test",
		cidrs: []string{"10.0.0.0/8"},
	}, runtimeOptions{})
	if err != nil {
		t.Fatalf("acquireStore: %v", err)
	}
	if !store.get().contains(parseIP(t, "10.1.2.3")) {
		t.Fatal("static store does not match its CIDR")
	}
}

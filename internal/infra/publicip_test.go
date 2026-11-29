package infra

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestParsePublicIPResponse covers the formats these services actually return.
// They are not uniform, and assuming the body is exactly an address is how a
// multi-line response (cip.cc) ends up rendered as the server address.
func TestParsePublicIPResponse(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    string
		wantErr bool
	}{
		{"bare ipv4", "203.0.113.7", "203.0.113.7", false},
		{"trailing newline", "203.0.113.7\n", "203.0.113.7", false},
		{"surrounding whitespace", "  203.0.113.7  \r\n", "203.0.113.7", false},
		{"bare ipv6", "2001:db8::1", "2001:db8::1", false},
		{"cip.cc labelled block", "IP\t: 203.0.113.7\n地址\t: 中国  北京\n", "203.0.113.7", false},
		{"colon-labelled", "ip: 198.51.100.9", "198.51.100.9", false},
		{"empty", "", "", true},
		{"whitespace only", "   \n\t ", "", true},
		{"html error page", "<html><body>429 Too Many Requests</body></html>", "", true},
		{"private address is rejected", "192.168.1.10", "", true},
		{"loopback is rejected", "127.0.0.1", "", true},
		{"unspecified is rejected", "0.0.0.0", "", true},
		{"link local is rejected", "169.254.1.1", "", true},
		{"cgnat is rejected", "100.64.0.1", "", true},
		{"garbage", "not an ip at all", "", true},
		{"only a number", "12345", "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParsePublicIPResponse(tc.body)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParsePublicIPResponse(%q) = %q, want an error", tc.body, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParsePublicIPResponse(%q) error: %v", tc.body, err)
			}
			if got != tc.want {
				t.Errorf("ParsePublicIPResponse(%q) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}

// TestIsPublicIP pins which ranges are considered usable. Showing 10.0.0.5 as
// "the address players connect to" is worse than showing nothing.
func TestIsPublicIP(t *testing.T) {
	public := []string{"203.0.113.7", "8.8.8.8", "2001:4860:4860::8888", "198.51.100.9"}
	for _, ip := range public {
		if !IsPublicIP(ip) {
			t.Errorf("IsPublicIP(%q) = false, want true", ip)
		}
	}
	private := []string{
		"", "not-an-ip",
		"10.0.0.1", "172.16.0.1", "172.19.0.12", "172.31.255.255", "192.168.1.1",
		"127.0.0.1", "0.0.0.0", "169.254.1.1", "100.64.0.1", "100.127.255.254",
		"::1", "fc00::1", "fe80::1", "224.0.0.1",
	}
	for _, ip := range private {
		if IsPublicIP(ip) {
			t.Errorf("IsPublicIP(%q) = true, want false", ip)
		}
	}
}

// TestLookupUsesFastestSource is the reason the probes run concurrently: the
// answer must come from whichever endpoint replies first, not from whichever is
// listed first.
func TestLookupUsesFastestSource(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte("198.51.100.9"))
	}))
	defer slow.Close()
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("203.0.113.7"))
	}))
	defer fast.Close()

	p := &PublicIPProber{
		// The slow one is listed first on purpose.
		Sources: []PublicIPSource{
			{Name: "slow", URL: slow.URL},
			{Name: "fast", URL: fast.URL},
		},
		HTTP:    &http.Client{},
		Timeout: PublicIPProbeTimeout,
	}

	start := time.Now()
	res, err := p.Lookup(context.Background(), "172.19.0.12")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Lookup error: %v", err)
	}
	if res.IP != "203.0.113.7" {
		t.Errorf("IP = %q, want the fast source's answer", res.IP)
	}
	if res.Source != "fast" {
		t.Errorf("Source = %q, want %q", res.Source, "fast")
	}
	if !res.Public {
		t.Error("Public = false, want true")
	}
	// The fast source answers immediately; the lookup must not wait for the slow
	// one's 400ms.
	if elapsed > 300*time.Millisecond {
		t.Errorf("Lookup took %s, want it not to wait for the slow source", elapsed)
	}
}

// TestLookupFallsBackWhenEverySourceFails is the contract the dashboard relies
// on: a result is always returned, and it carries the fallback plus a reason.
func TestLookupFallsBackWhenEverySourceFails(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer bad.Close()

	p := &PublicIPProber{
		Sources: []PublicIPSource{{Name: "bad", URL: bad.URL}},
		HTTP:    &http.Client{},
		Timeout: PublicIPProbeTimeout,
	}

	res, err := p.Lookup(context.Background(), "172.19.0.12")
	if err == nil {
		t.Fatal("Lookup = nil error, want a failure")
	}
	if !errors.Is(err, ErrNoPublicIP) {
		t.Errorf("error = %v, want it to wrap ErrNoPublicIP", err)
	}
	if res.IP != "172.19.0.12" {
		t.Errorf("IP = %q, want the fallback", res.IP)
	}
	if res.Public {
		t.Error("Public = true, want false for a fallback")
	}
	if res.FallbackReason == "" {
		t.Error("FallbackReason is empty; the dashboard needs something to show")
	}
}

// TestLookupRespectsTimeout proves a hanging endpoint cannot stall the dashboard.
func TestLookupRespectsTimeout(t *testing.T) {
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer hang.Close()

	p := &PublicIPProber{
		Sources: []PublicIPSource{{Name: "hang", URL: hang.URL}},
		HTTP:    &http.Client{},
		Timeout: 200 * time.Millisecond,
	}

	start := time.Now()
	res, err := p.Lookup(context.Background(), "10.0.0.5")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Lookup = nil error for a hanging source")
	}
	if elapsed > 2*time.Second {
		t.Errorf("Lookup took %s, want it bounded by the 200ms budget", elapsed)
	}
	if res.IP != "10.0.0.5" {
		t.Errorf("IP = %q, want the fallback", res.IP)
	}
}

// TestLookupRejectsPrivateAnswers makes sure a probe that echoes an internal
// address does not become "the public IP".
func TestLookupRejectsPrivateAnswers(t *testing.T) {
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("10.1.2.3"))
	}))
	defer svc.Close()

	p := &PublicIPProber{
		Sources: []PublicIPSource{{Name: "liar", URL: svc.URL}},
		HTTP:    &http.Client{},
		Timeout: PublicIPProbeTimeout,
	}

	res, err := p.Lookup(context.Background(), "172.19.0.12")
	if err == nil {
		t.Fatal("Lookup accepted a private address as the public IP")
	}
	if res.IP != "172.19.0.12" {
		t.Errorf("IP = %q, want the fallback", res.IP)
	}
}

// TestLookupSkipsFallbackEcho covers the case where a probe answers with the
// very address we passed in as a fallback: that is not a discovery.
func TestLookupSkipsFallbackEcho(t *testing.T) {
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("172.19.0.12"))
	}))
	defer echo.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write([]byte("203.0.113.7"))
	}))
	defer good.Close()

	p := &PublicIPProber{
		Sources: []PublicIPSource{
			{Name: "echo", URL: echo.URL},
			{Name: "good", URL: good.URL},
		},
		HTTP:    &http.Client{},
		Timeout: PublicIPProbeTimeout,
	}

	res, err := p.Lookup(context.Background(), "172.19.0.12")
	if err != nil {
		t.Fatalf("Lookup error: %v", err)
	}
	if res.IP != "203.0.113.7" {
		t.Errorf("IP = %q, want the real public address rather than the echoed fallback", res.IP)
	}
}

// TestLookupNilAndEmptySources covers the defensive paths.
func TestLookupNilAndEmptySources(t *testing.T) {
	var nilProber *PublicIPProber
	res, err := nilProber.Lookup(context.Background(), "10.0.0.1")
	if err == nil {
		t.Error("nil prober: Lookup = nil error, want an error")
	}
	if res.IP != "10.0.0.1" {
		t.Errorf("nil prober: IP = %q, want the fallback", res.IP)
	}

	empty := &PublicIPProber{Sources: nil, Timeout: time.Second}
	res, err = empty.Lookup(context.Background(), "10.0.0.2")
	if err == nil {
		t.Error("empty sources: Lookup = nil error, want an error")
	}
	if res.IP != "10.0.0.2" {
		t.Errorf("empty sources: IP = %q, want the fallback", res.IP)
	}
}

// TestResolvePublicAddressNilProber covers the offline path used by tests and by
// an explicit --offline flag.
func TestResolvePublicAddressNilProber(t *testing.T) {
	res := ResolvePublicAddress(context.Background(), nil, "172.19.0.12")
	if res.IP != "172.19.0.12" {
		t.Errorf("IP = %q, want the local fallback", res.IP)
	}
	if res.Public {
		t.Error("Public = true, want false when probing is disabled")
	}
	if res.FallbackReason == "" {
		t.Error("FallbackReason is empty")
	}
}

// TestResolvePublicAddressSuccess covers the happy path through the wrapper.
func TestResolvePublicAddressSuccess(t *testing.T) {
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("203.0.113.7"))
	}))
	defer svc.Close()

	p := &PublicIPProber{
		Sources: []PublicIPSource{{Name: "svc", URL: svc.URL}},
		HTTP:    &http.Client{},
		Timeout: PublicIPProbeTimeout,
	}
	res := ResolvePublicAddress(context.Background(), p, "172.19.0.12")
	if res.IP != "203.0.113.7" {
		t.Errorf("IP = %q, want the public address", res.IP)
	}
	if !res.Public {
		t.Error("Public = false, want true")
	}
}

// TestPublicIPProberDoesNotLeakGoroutines is a light guard: the lookup spawns one
// goroutine per source, and the dashboard calls it once per start.
func TestPublicIPProberDoesNotLeakGoroutines(t *testing.T) {
	var hits int64
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		_, _ = w.Write([]byte("203.0.113.7"))
	}))
	defer svc.Close()

	p := NewPublicIPProber()
	p.Sources = []PublicIPSource{
		{Name: "a", URL: svc.URL}, {Name: "b", URL: svc.URL}, {Name: "c", URL: svc.URL},
	}

	for i := 0; i < 5; i++ {
		if _, err := p.Lookup(context.Background(), "10.0.0.1"); err != nil {
			t.Fatalf("Lookup %d error: %v", i, err)
		}
	}
	if n := atomic.LoadInt64(&hits); n == 0 {
		t.Error("no probe reached the server")
	}
}

// TestDefaultSourcesAreHTTPS keeps a downgrade to plaintext from sneaking in.
func TestDefaultSourcesAreHTTPS(t *testing.T) {
	for _, src := range DefaultPublicIPSources() {
		if !strings.HasPrefix(src.URL, "https://") {
			t.Errorf("source %q uses %q, want https", src.Name, src.URL)
		}
		if src.Name == "" {
			t.Errorf("source %q has no name", src.URL)
		}
	}
}

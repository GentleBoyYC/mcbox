package infra

// Public IP discovery.
//
// Cloud VMs are the normal deployment target for mcbox, and on a cloud VM the
// primary interface holds a *private* VPC address (172.19.0.12, 10.0.0.5, ...).
// Showing that address in the dashboard is worse than showing nothing: it is a
// real-looking IP that no player can connect to, so operators copy it into Discord
// and nobody can join. This file resolves the address players should actually
// use.
//
// The design constraints:
//   - It must never block the dashboard. Every probe has a hard timeout and all
//     probes run concurrently, so the worst case is one deadline, not N.
//   - It must never lie. If every probe fails we fall back to the private
//     address and say so, rather than inventing one.
//   - It must be testable without the internet, so the HTTP client and the
//     endpoint list are injectable.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// PublicIPProbeTimeout is the hard budget for the whole public-IP lookup.
	// 1.5s is short enough that a dashboard start is not delayed perceptibly and
	// long enough that a healthy resolver answers.
	PublicIPProbeTimeout = 1500 * time.Millisecond

	// publicIPMaxBody caps how much of a probe response is read. These services
	// answer with a few dozen bytes; anything larger is not an IP and reading it
	// unbounded would let a hostile endpoint stall or exhaust the process.
	publicIPMaxBody = 256

	// maxPublicIPLength bounds the accepted string before parsing.
	maxPublicIPLength = 64
)

// PublicIPSource is one endpoint that echoes the caller's public address.
type PublicIPSource struct {
	// Name is used only in diagnostics.
	Name string
	// URL is fetched with GET.
	URL string
}

// DefaultPublicIPSources are the endpoints probed by default, in preference
// order. Several are included because any single one is regularly unreachable
// from some network (this is especially true from mainland China, where
// ifconfig.me in particular is often blocked), and the lookup must not depend on
// one vendor staying up.
func DefaultPublicIPSources() []PublicIPSource {
	return []PublicIPSource{
		{Name: "ip.sb", URL: "https://api.ip.sb/ip"},
		{Name: "ifconfig.me", URL: "https://ifconfig.me/ip"},
		{Name: "cip.cc", URL: "https://cip.cc"},
		{Name: "icanhazip", URL: "https://icanhazip.com"},
		{Name: "ipify", URL: "https://api.ipify.org"},
	}
}

// PublicIPResult is the outcome of a lookup.
type PublicIPResult struct {
	// IP is the best address found: public when available, otherwise the
	// fallback that was supplied. Never empty if a fallback was given.
	IP string
	// Public reports whether IP came from a probe (true) or is the fallback
	// (false). The dashboard uses this to decide whether to warn.
	Public bool
	// Source names the endpoint that answered, for diagnostics.
	Source string
	// FallbackReason explains, when Public is false, why no probe succeeded.
	FallbackReason string
}

// ErrNoPublicIP reports that no probe returned a usable address.
var ErrNoPublicIP = errors.New("no public IP source answered with a usable address")

// PublicIPProber resolves the host's public address. The zero value is not
// usable; construct one with NewPublicIPProber.
type PublicIPProber struct {
	// Sources are probed concurrently; the first usable answer wins.
	Sources []PublicIPSource
	// HTTP is the client used for every probe. Its Timeout is ignored in favour
	// of the per-call context deadline.
	HTTP *http.Client
	// Timeout is the budget for the whole lookup.
	Timeout time.Duration
}

// NewPublicIPProber returns a prober with the default sources and a client that
// is safe to reuse.
func NewPublicIPProber() *PublicIPProber {
	return &PublicIPProber{
		Sources: DefaultPublicIPSources(),
		HTTP: &http.Client{
			// No client timeout: the context deadline governs, so one slow
			// endpoint cannot consume a retry budget it does not own.
			Timeout: 0,
			Transport: &http.Transport{
				// A fresh connection per probe: a pooled connection to a dead
				// endpoint would make the next lookup inherit its failure.
				DisableKeepAlives: true,
				DialContext: (&net.Dialer{
					Timeout: PublicIPProbeTimeout,
				}).DialContext,
			},
		},
		Timeout: PublicIPProbeTimeout,
	}
}

// probeAnswer is one probe's result.
type probeAnswer struct {
	ip     string
	source string
}

// Lookup resolves the public IP and falls back to fallback on total failure.
//
// It returns a result and an error; when the error is non-nil the result still
// carries the fallback, so a caller can render something useful and show a
// warning. This "value plus warning" contract mirrors ReadHostInfo, and exists
// for the same reason: refusing to draw a dashboard because an IP lookup failed
// would be a worse user experience than showing a private address with a caveat.
func (p *PublicIPProber) Lookup(ctx context.Context, fallback string) (PublicIPResult, error) {
	if p == nil || len(p.Sources) == 0 {
		return PublicIPResult{
			IP:             fallback,
			FallbackReason: "no probe sources configured",
		}, fmt.Errorf("resolving public IP: %w", ErrNoPublicIP)
	}

	timeout := p.Timeout
	if timeout <= 0 {
		timeout = PublicIPProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := p.HTTP
	if client == nil {
		client = &http.Client{}
	}

	// Buffered so that a probe finishing after the winner is chosen does not
	// block forever on send.
	results := make(chan probeAnswer, len(p.Sources))
	var wg sync.WaitGroup

	for _, src := range p.Sources {
		if strings.TrimSpace(src.URL) == "" {
			continue
		}
		wg.Add(1)
		go func(s PublicIPSource) {
			defer wg.Done()
			ip, err := fetchPublicIP(probeCtx, client, s)
			if err != nil {
				return
			}
			select {
			case results <- probeAnswer{ip: ip, source: s.Name}:
			case <-probeCtx.Done():
			}
		}(src)
	}

	// Close the channel once every probe has returned, so the select below can
	// distinguish "nobody answered yet" from "nobody will ever answer".
	go func() {
		wg.Wait()
		close(results)
	}()

	return p.awaitAnswer(probeCtx, results, fallback, timeout)
}

// awaitAnswer waits for the first usable probe answer, the exhaustion of every
// probe, or the deadline. It is factored out of Lookup so that the success,
// failure and timeout paths are three short statements each rather than a deeply
// indented select.
func (p *PublicIPProber) awaitAnswer(
	probeCtx context.Context,
	results <-chan probeAnswer,
	fallback string,
	timeout time.Duration,
) (PublicIPResult, error) {
	for {
		select {
		case got, ok := <-results:
			if !ok {
				return p.exhausted(fallback, timeout)
			}
			if got.ip == fallback && fallback != "" {
				// The probe echoed the address we already have; not a public IP.
				continue
			}
			return PublicIPResult{IP: got.ip, Public: true, Source: got.source}, nil
		case <-probeCtx.Done():
			return p.deadlineExceeded(fallback, timeout)
		}
	}
}

// exhausted is the "every probe failed" outcome.
//
// The result is built in a variable rather than returned as a composite literal
// beside the error. `return T{...}, fmt.Errorf(...)` is indented differently by
// gofmt 1.23 and gofmt 1.24+, so that shape made the same file fail `gofmt -l` on
// CI's pinned toolchain while passing locally. Avoiding the construct is better
// than pinning a formatter version.
func (p *PublicIPProber) exhausted(fallback string, timeout time.Duration) (PublicIPResult, error) {
	result := PublicIPResult{
		IP:             fallback,
		FallbackReason: "every public IP probe failed or timed out",
	}
	err := fmt.Errorf("resolving public IP: %w (tried %d sources within %s)",
		ErrNoPublicIP, len(p.Sources), timeout)
	return result, err
}

// deadlineExceeded is the "no probe answered in time" outcome.
func (p *PublicIPProber) deadlineExceeded(fallback string, timeout time.Duration) (PublicIPResult, error) {
	result := PublicIPResult{
		IP:             fallback,
		FallbackReason: fmt.Sprintf("no probe answered within %s", timeout),
	}
	err := fmt.Errorf("resolving public IP: %w after %s", ErrNoPublicIP, timeout)
	return result, err
}

// fetchPublicIP performs one probe and validates the answer.
func fetchPublicIP(ctx context.Context, client *http.Client, src PublicIPSource) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL, nil)
	if err != nil {
		return "", fmt.Errorf("building request for %s: %w", src.Name, err)
	}
	// Some of these services return HTML or 403 without a user agent.
	req.Header.Set("User-Agent", "mcbox/public-ip")
	req.Header.Set("Accept", "text/plain")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("probing %s: %w", src.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("probing %s: HTTP %d", src.Name, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, publicIPMaxBody))
	if err != nil {
		return "", fmt.Errorf("reading %s response: %w", src.Name, err)
	}
	return ParsePublicIPResponse(string(body))
}

// ParsePublicIPResponse extracts an IP from a probe body.
//
// The endpoints are not uniform: some return a bare address, some return it with
// a trailing newline, and cip.cc returns a multi-line block:
//
//	IP	: 203.0.113.7
//	地址	: 中国  北京
//
// so the parser scans tokens rather than assuming the whole body is an address.
// It is exported so the parsing can be tested without a network.
func ParsePublicIPResponse(body string) (string, error) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "", errors.New("empty response")
	}
	if len(trimmed) > publicIPMaxBody {
		return "", fmt.Errorf("response of %d bytes is too large to be an IP address", len(trimmed))
	}

	// Fast path: the whole body is an address.
	if ip := net.ParseIP(trimmed); ip != nil && isPublicIP(ip) {
		return ip.String(), nil
	}

	// Slow path: scan whitespace- and punctuation-separated tokens for the first
	// token that parses as a public IP. This handles the labelled formats.
	for _, token := range strings.FieldsFunc(trimmed, isPublicIPSplitRune) {
		if len(token) > maxPublicIPLength {
			continue
		}
		ip := net.ParseIP(token)
		if ip == nil {
			continue
		}
		if isPublicIP(ip) {
			return ip.String(), nil
		}
	}
	return "", fmt.Errorf("%q does not contain a public IP address", truncateForError(body))
}

// isPublicIPSplitRune reports whether r separates tokens in a probe response.
func isPublicIPSplitRune(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\r', ':', '=', ',', '>', '"', '\'':
		return true
	}
	return false
}

// isPublicIP rejects addresses that would be useless to a player: loopback,
// link-local, private RFC1918/ULA ranges, unspecified, and multicast.
//
// This matters because a misconfigured service or a transparent proxy can answer
// with 127.0.0.1 or 10.0.0.1, and showing that in the header is worse than
// showing the private VPC address with a warning.
func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip.IsPrivate() {
		return false
	}
	// 100.64.0.0/10 is carrier-grade NAT: a "public-looking" address that is not
	// reachable from the internet.
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
		return false
	}
	return true
}

// IsPublicIP reports whether an address is routable on the public internet.
// It is exported for the dashboard, which uses it to decide whether the address
// it was handed deserves a "private address" warning.
func IsPublicIP(raw string) bool {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil {
		return false
	}
	return isPublicIP(ip)
}

// ResolvePublicAddress returns the address to show in the dashboard header.
//
// It wraps the prober with the fallback policy the product wants: probe the
// public address; if that fails, use the best local address and explain why.
// A caller that wants to skip the network entirely (tests, --offline) passes a
// nil prober and gets the local address with a reason.
func ResolvePublicAddress(ctx context.Context, prober *PublicIPProber, localFallback string) PublicIPResult {
	if prober == nil {
		return PublicIPResult{
			IP:             localFallback,
			FallbackReason: "public IP probing is disabled",
		}
	}
	result, err := prober.Lookup(ctx, localFallback)
	if err != nil {
		if result.IP == "" {
			result.IP = localFallback
		}
		return result
	}
	return result
}

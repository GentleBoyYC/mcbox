package infra

// Tests for the Modrinth and PaperMC clients.
//
// Two rules apply to every test in this file:
//
//   - No real network. Every request goes to an httptest.Server, so the suite
//     passes on a build machine with no internet access and cannot be broken by
//     Modrinth or PaperMC ratelimiting or changing their live data.
//   - No unbounded wait. The one test that deliberately stalls keeps its own
//     timeout short, so a hang in the production code shows up as a failure
//     instead of a stuck test binary.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestHTTPServer starts an httptest server and shuts it down when the test
// ends. Registering the shutdown here keeps every test free of deferred cleanup.
func newTestHTTPServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

// decodeFacets parses the JSON facets query value into its nested string slices.
// Going through the decoded value rather than the raw string is what proves the
// parameter survived the URL round trip intact.
func decodeFacets(t *testing.T, raw string) [][]string {
	t.Helper()
	if raw == "" {
		t.Fatal("the request carried no facets parameter")
	}
	var facets [][]string
	if err := json.Unmarshal([]byte(raw), &facets); err != nil {
		t.Fatalf("facets %q are not valid JSON: %v", raw, err)
	}
	return facets
}

// facetContains reports whether any inner facet group contains want.
func facetContains(facets [][]string, want string) bool {
	for _, group := range facets {
		for _, value := range group {
			if value == want {
				return true
			}
		}
	}
	return false
}

// facetGroupContaining returns the single inner group that holds want, failing
// the test when want is absent or appears in more than one group.
func facetGroupContaining(t *testing.T, facets [][]string, want string) []string {
	t.Helper()
	var found []string
	for _, group := range facets {
		for _, value := range group {
			if value == want {
				found = group
				break
			}
		}
	}
	if found == nil {
		t.Fatalf("no facet group contains %q; facets were %v", want, facets)
	}
	return found
}

// searchResponseFixture mirrors the documented Modrinth /search envelope, trimmed
// to the fields mcbox reads. The second hit deliberately omits icon_url,
// downloads and categories so that optional-field tolerance is covered.
const searchResponseFixture = `{
  "hits": [
    {
      "project_id": "hXiIvTyT",
      "slug": "essentialsx",
      "title": "EssentialsX",
      "description": "The essential plugin suite for Paper and Spigot servers.",
      "author": "mdcfe",
      "downloads": 950412,
      "icon_url": "https://cdn.modrinth.com/data/hXiIvTyT/icon.png",
      "categories": ["bukkit", "economy", "paper", "utility"]
    },
    {
      "project_id": "9eGKb6K1",
      "slug": "simple-voice-chat",
      "title": "Simple Voice Chat",
      "description": "A working voice chat in Minecraft!",
      "author": "henkelmax"
    }
  ],
  "offset": 0,
  "limit": 2,
  "total_hits": 2
}`

// TestSearchBuildsEncodedFacetsAndParsesHits is the core search test: it pins the
// request shape (path, encoded facets, query) and the parsing of hits[] at once.
func TestSearchBuildsEncodedFacetsAndParsesHits(t *testing.T) {
	var (
		gotPath     string
		gotRawQuery string
		gotQuery    url.Values
	)
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotRawQuery = r.URL.RawQuery
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, searchResponseFixture)
	}))

	client := NewPluginClient(server.URL)
	hits, err := client.Search(context.Background(), PluginSearchOptions{
		Query:     "essentials",
		MCVersion: "1.21.4",
		CoreType:  "paper",
		Limit:     5,
	})
	if err != nil {
		t.Fatalf("Search() error: %v", err)
	}

	// Request shape.
	if gotPath != "/search" {
		t.Errorf("request path = %q, want %q", gotPath, "/search")
	}
	if got := gotQuery.Get("query"); got != "essentials" {
		t.Errorf("query parameter = %q, want %q", got, "essentials")
	}
	if got := gotQuery.Get("limit"); got != "5" {
		t.Errorf("limit parameter = %q, want %q", got, "5")
	}
	if got := gotQuery.Get("offset"); got != "0" {
		t.Errorf("offset parameter = %q, want %q", got, "0")
	}

	// Facets: correctly encoded and carrying all three constraints.
	facets := decodeFacets(t, gotQuery.Get("facets"))
	for _, want := range []string{"project_type:plugin", "versions:1.21.4", "categories:paper"} {
		if !facetContains(facets, want) {
			t.Errorf("facets %v are missing %q", facets, want)
		}
	}
	// The brackets, quotes and colons must be percent-encoded on the wire, not
	// sent raw: an unencoded facets value is rejected by strict proxies.
	if strings.ContainsAny(gotRawQuery, `[]"`) {
		t.Errorf("raw query %q still contains unencoded JSON punctuation, want it percent-encoded", gotRawQuery)
	}
	if !strings.Contains(gotRawQuery, "%5B") {
		t.Errorf("raw query %q does not contain a percent-encoded '['", gotRawQuery)
	}

	// Parsed hits.
	if len(hits) != 2 {
		t.Fatalf("Search() returned %d hits, want 2", len(hits))
	}
	first := hits[0]
	if first.ProjectID != "hXiIvTyT" {
		t.Errorf("hits[0].ProjectID = %q, want %q", first.ProjectID, "hXiIvTyT")
	}
	if first.Slug != "essentialsx" {
		t.Errorf("hits[0].Slug = %q, want %q", first.Slug, "essentialsx")
	}
	if first.Title != "EssentialsX" {
		t.Errorf("hits[0].Title = %q, want %q", first.Title, "EssentialsX")
	}
	if first.Author != "mdcfe" {
		t.Errorf("hits[0].Author = %q, want %q", first.Author, "mdcfe")
	}
	if first.Downloads != 950412 {
		t.Errorf("hits[0].Downloads = %d, want 950412", first.Downloads)
	}
	if first.IconURL != "https://cdn.modrinth.com/data/hXiIvTyT/icon.png" {
		t.Errorf("hits[0].IconURL = %q, want the CDN URL", first.IconURL)
	}
	if len(first.Categories) != 4 || first.Categories[2] != "paper" {
		t.Errorf("hits[0].Categories = %v, want the four categories from the fixture", first.Categories)
	}
	if !strings.Contains(first.Description, "essential plugin suite") {
		t.Errorf("hits[0].Description = %q, want the fixture description", first.Description)
	}

	// Optional fields that the second hit omits must decode as zero values rather
	// than failing the whole search.
	second := hits[1]
	if second.Slug != "simple-voice-chat" {
		t.Errorf("hits[1].Slug = %q, want %q", second.Slug, "simple-voice-chat")
	}
	if second.Downloads != 0 || second.IconURL != "" || len(second.Categories) != 0 {
		t.Errorf("hits[1] = %+v, want zero values for the omitted optional fields", second)
	}
}

// TestSearchMirrorURLUsed proves the mirror substitution: with NewPluginClient the
// request must land on the test server, not on api.modrinth.com.
func TestSearchMirrorURLUsed(t *testing.T) {
	var calls int32
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"hits":[]}`)
	}))

	client := NewPluginClient(server.URL)
	if client.BaseURL != server.URL {
		t.Errorf("NewPluginClient(mirror).BaseURL = %q, want %q", client.BaseURL, server.URL)
	}
	if _, err := client.Search(context.Background(), PluginSearchOptions{Query: "essentials"}); err != nil {
		t.Fatalf("Search() against the mirror error: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("the mirror handler was called %d time(s), want exactly 1", got)
	}
}

// TestSearchMirrorTrailingSlashAndSubPath covers the trailing-slash trim and the
// sub-path preservation that a mirror proxy such as /modrinth/v2 needs.
func TestSearchMirrorTrailingSlashAndSubPath(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		mirror   string
		wantBase string
		wantPath string
	}{
		{
			name:     "trailing slash",
			mirror:   "SERVER/",
			wantBase: "SERVER",
			wantPath: "/search",
		},
		{
			name:     "several trailing slashes",
			mirror:   "SERVER///",
			wantBase: "SERVER",
			wantPath: "/search",
		},
		{
			name:     "mirror with a sub-path",
			mirror:   "SERVER/modrinth/v2/",
			wantBase: "SERVER/modrinth/v2",
			wantPath: "/modrinth/v2/search",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var gotPath string
			server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"hits":[]}`)
			}))

			mirror := strings.ReplaceAll(testCase.mirror, "SERVER", server.URL)
			wantBase := strings.ReplaceAll(testCase.wantBase, "SERVER", server.URL)

			client := NewPluginClient(mirror)
			if client.BaseURL != wantBase {
				t.Errorf("NewPluginClient(%q).BaseURL = %q, want %q", mirror, client.BaseURL, wantBase)
			}
			if _, err := client.Search(context.Background(), PluginSearchOptions{}); err != nil {
				t.Fatalf("Search() error: %v", err)
			}
			if gotPath != testCase.wantPath {
				t.Errorf("request path = %q, want %q", gotPath, testCase.wantPath)
			}
		})
	}
}

// TestMirrorEmptyUsesOfficialAPI checks that an empty or blank mirror falls back to
// the official API. No request is issued here: the assertion is on the resolved
// base URL, so the tester never touches the real network.
func TestMirrorEmptyUsesOfficialAPI(t *testing.T) {
	for _, mirror := range []string{"", "   ", "\t\n"} {
		client := NewPluginClient(mirror)
		if client.BaseURL != modrinthBaseURL {
			t.Errorf("NewPluginClient(%q).BaseURL = %q, want the official %q", mirror, client.BaseURL, modrinthBaseURL)
		}
		if client.HTTP == nil {
			t.Errorf("NewPluginClient(%q).HTTP = nil, want a client with a timeout", mirror)
			continue
		}
		if client.HTTP.Timeout <= 0 {
			t.Errorf("NewPluginClient(%q).HTTP.Timeout = %v, want a positive timeout", mirror, client.HTTP.Timeout)
		}
	}
}

// TestSearchLimitDefaultingAndClamping pins the documented default (10) and the
// 1..100 clamp, plus the non-negative offset.
func TestSearchLimitDefaultingAndClamping(t *testing.T) {
	var gotLimit, gotOffset string
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLimit = r.URL.Query().Get("limit")
		gotOffset = r.URL.Query().Get("offset")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"hits":[]}`)
	}))
	client := NewPluginClient(server.URL)

	for _, testCase := range []struct {
		limit, offset      int
		wantLimit, wantOff string
	}{
		{limit: 0, offset: 0, wantLimit: "10", wantOff: "0"},
		{limit: -5, offset: 0, wantLimit: "10", wantOff: "0"},
		{limit: 1, offset: 0, wantLimit: "1", wantOff: "0"},
		{limit: 10, offset: 0, wantLimit: "10", wantOff: "0"},
		{limit: 100, offset: 0, wantLimit: "100", wantOff: "0"},
		{limit: 101, offset: 0, wantLimit: "100", wantOff: "0"},
		{limit: 1000, offset: 0, wantLimit: "100", wantOff: "0"},
		{limit: 5, offset: 50, wantLimit: "5", wantOff: "50"},
		{limit: 5, offset: -3, wantLimit: "5", wantOff: "0"},
	} {
		if _, err := client.Search(context.Background(), PluginSearchOptions{Limit: testCase.limit, Offset: testCase.offset}); err != nil {
			t.Fatalf("Search(limit=%d, offset=%d) error: %v", testCase.limit, testCase.offset, err)
		}
		if gotLimit != testCase.wantLimit {
			t.Errorf("Search(limit=%d) sent limit=%q, want %q", testCase.limit, gotLimit, testCase.wantLimit)
		}
		if gotOffset != testCase.wantOff {
			t.Errorf("Search(offset=%d) sent offset=%q, want %q", testCase.offset, gotOffset, testCase.wantOff)
		}
	}
}

// TestSearchPurpurFacetAllowsPaperAndPurpur is the loader-OR test. Purpur is a
// Paper fork, so a purpur core must accept plugins tagged either way; that is a
// single ORed facet group, not two ANDed ones (which would match nothing).
func TestSearchPurpurFacetAllowsPaperAndPurpur(t *testing.T) {
	var facetsRaw string
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		facetsRaw = r.URL.Query().Get("facets")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"hits":[]}`)
	}))
	client := NewPluginClient(server.URL)

	if _, err := client.Search(context.Background(), PluginSearchOptions{MCVersion: "1.21.4", CoreType: "purpur"}); err != nil {
		t.Fatalf("Search(core=purpur) error: %v", err)
	}
	facets := decodeFacets(t, facetsRaw)
	loaderGroup := facetGroupContaining(t, facets, "categories:paper")
	if !facetContains([][]string{loaderGroup}, "categories:purpur") {
		t.Errorf("purpur loader group = %v, want both categories:paper and categories:purpur in ONE group (OR)", loaderGroup)
	}
	if !facetContains(facets, "versions:1.21.4") {
		t.Errorf("facets %v lost the version constraint", facets)
	}
	if !facetContains(facets, "project_type:plugin") {
		t.Errorf("facets %v lost the project_type constraint", facets)
	}

	// A paper core must not ask for purpur-only plugins.
	if _, err := client.Search(context.Background(), PluginSearchOptions{MCVersion: "1.21.4", CoreType: "paper"}); err != nil {
		t.Fatalf("Search(core=paper) error: %v", err)
	}
	paperFacets := decodeFacets(t, facetsRaw)
	paperGroup := facetGroupContaining(t, paperFacets, "categories:paper")
	if facetContains([][]string{paperGroup}, "categories:purpur") {
		t.Errorf("paper loader group = %v, want only categories:paper", paperGroup)
	}
	if len(paperGroup) != 1 {
		t.Errorf("paper loader group = %v, want exactly one loader", paperGroup)
	}
}

// TestSearchOmitsVersionFacetWhenUnset guards against sending the useless and
// possibly invalid "versions:" facet for an empty MC version.
func TestSearchOmitsVersionFacetWhenUnset(t *testing.T) {
	var facetsRaw string
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		facetsRaw = r.URL.Query().Get("facets")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"hits":[]}`)
	}))
	client := NewPluginClient(server.URL)

	if _, err := client.Search(context.Background(), PluginSearchOptions{Query: "essentials"}); err != nil {
		t.Fatalf("Search() error: %v", err)
	}
	facets := decodeFacets(t, facetsRaw)
	for _, group := range facets {
		for _, value := range group {
			if strings.HasPrefix(value, "versions:") {
				t.Errorf("facets %v contain %q for an empty MCVersion, want no version facet", facets, value)
			}
		}
	}
	if !facetContains(facets, "project_type:plugin") {
		t.Errorf("facets %v lost the project_type constraint", facets)
	}
}

// TestSearchReportsAPIError checks that a non-2xx answer is an error and not an
// empty result that the browser would render as "no plugins found".
func TestSearchReportsAPIError(t *testing.T) {
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))

	client := NewPluginClient(server.URL)
	hits, err := client.Search(context.Background(), PluginSearchOptions{Query: "essentials"})
	if err == nil {
		t.Fatalf("Search() against a 429 = %v, nil error; want an error", hits)
	}
	if !strings.Contains(err.Error(), "429") {
		t.Errorf("error %q does not mention the HTTP status 429", err)
	}
}

// TestSearchRejectsMalformedJSON makes sure a broken mirror produces a readable
// error instead of a silently truncated list.
func TestSearchRejectsMalformedJSON(t *testing.T) {
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"hits": [ this is not json`)
	}))

	client := NewPluginClient(server.URL)
	if _, err := client.Search(context.Background(), PluginSearchOptions{}); err == nil {
		t.Fatal("Search() against malformed JSON = nil error, want a decoding error")
	}
}

// paperVersionsFixture uses the live Fill v3 shape: a project object next to a
// "versions" map keyed by minor line, with the concrete versions as arrays. The
// entries are deliberately out of order so that sorting is exercised.
const paperVersionsFixture = `{
  "project": {"id": "paper", "name": "Paper"},
  "versions": {
    "1.21": ["1.21.4", "1.21.11", "1.21.11-rc3", "1.21.3"],
    "1.20": ["1.20.6", "1.20.1"],
    "1.12": ["1.12.2"]
  }
}`

// TestPaperListVersionsParsesAndSortsNewestFirst covers the happy path, including
// the numeric ordering that a plain string sort would get wrong (1.21.11 comes
// after 1.21.4) and the derived stable flag for release candidates.
func TestPaperListVersionsParsesAndSortsNewestFirst(t *testing.T) {
	var gotPath, gotUserAgent string
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotUserAgent = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, paperVersionsFixture)
	}))

	client := &PaperVersionClient{BaseURL: server.URL, HTTP: &http.Client{Timeout: 5 * time.Second}}
	versions, err := client.ListVersions(context.Background())
	if err != nil {
		t.Fatalf("ListVersions() error: %v", err)
	}

	// The client must ask for the project descriptor of paper, relative to its base.
	if gotPath != "/projects/paper" {
		t.Errorf("request path = %q, want %q", gotPath, "/projects/paper")
	}
	// Paper's CDN rejects unidentified clients, so the header is load-bearing.
	if gotUserAgent != pluginsUserAgent {
		t.Errorf("User-Agent = %q, want %q", gotUserAgent, pluginsUserAgent)
	}
	if !strings.HasPrefix(gotUserAgent, "mcbox/") {
		t.Errorf("User-Agent = %q, want it to start with %q", gotUserAgent, "mcbox/")
	}

	want := []PaperVersion{
		{Version: "1.21.11", Stable: true},
		{Version: "1.21.11-rc3", Stable: false},
		{Version: "1.21.4", Stable: true},
		{Version: "1.21.3", Stable: true},
		{Version: "1.20.6", Stable: true},
		{Version: "1.20.1", Stable: true},
		{Version: "1.12.2", Stable: true},
	}
	if len(versions) != len(want) {
		t.Fatalf("ListVersions() returned %d versions (%v), want %d", len(versions), versions, len(want))
	}
	for index, expected := range want {
		if versions[index] != expected {
			t.Errorf("versions[%d] = %+v, want %+v (full list: %v)", index, versions[index], expected, versions)
		}
	}
}

// TestPaperListVersionsToleratesOtherShapes exercises the defensive parsing: the
// documented shape is only one of several plausible ones, and a revision of the
// API must not break the wizard.
func TestPaperListVersionsToleratesOtherShapes(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		payload string
		want    []string
	}{
		{
			name:    "versions nested one level deeper",
			payload: `{"data":{"project":{"id":"paper"},"versions":{"1.21":["1.21.4"],"1.20":["1.20.6"]}}}`,
			want:    []string{"1.21.4", "1.20.6"},
		},
		{
			name:    "array of version objects",
			payload: `{"versions":[{"version":"1.20.6","stable":true},{"version":"1.21.4","stable":true}]}`,
			want:    []string{"1.21.4", "1.20.6"},
		},
		{
			name:    "top-level array",
			payload: `[{"version":"1.19.4"},{"version":"1.21.4"}]`,
			want:    []string{"1.21.4", "1.19.4"},
		},
		{
			name:    "flat array of strings",
			payload: `{"versions":["1.20.6","1.21.4"]}`,
			want:    []string{"1.21.4", "1.20.6"},
		},
		{
			// Numbers are decoded as float64, and JSON itself drops the trailing
			// zero of 1.20 to 1.2, so only unambiguous numeric forms are used
			// here. This branch is defensive: no real API emits versions as bare
			// numbers.
			name:    "versions as bare numbers",
			payload: `{"versions":[1.21,1.5]}`,
			want:    []string{"1.21", "1.5"},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, testCase.payload)
			}))
			client := NewPaperVersionClient()
			client.BaseURL = server.URL

			versions, err := client.ListVersions(context.Background())
			if err != nil {
				t.Fatalf("ListVersions() on %q error: %v", testCase.payload, err)
			}
			if len(versions) != len(testCase.want) {
				t.Fatalf("ListVersions() = %v, want %v", versions, testCase.want)
			}
			for index, expected := range testCase.want {
				if versions[index].Version != expected {
					t.Errorf("versions[%d].Version = %q, want %q (full list: %v)", index, versions[index].Version, expected, versions)
				}
			}
		})
	}
}

// TestPaperListVersionsFallsBack asserts the offline contract for every failure
// mode: a non-empty fallback list AND a non-nil error, never an empty slice with a
// nil error.
func TestPaperListVersionsFallsBack(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "HTTP 500",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "boom", http.StatusInternalServerError)
			},
		},
		{
			name: "garbage JSON",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `<html><body>maintenance window</body></html>`)
			},
		},
		{
			name: "valid JSON without any version",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"project":{"id":"paper","name":"Paper"}}`)
			},
		},
		{
			name: "empty body",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := newTestHTTPServer(t, testCase.handler)
			client := &PaperVersionClient{BaseURL: server.URL, HTTP: &http.Client{Timeout: 5 * time.Second}}

			versions, err := client.ListVersions(context.Background())
			if err == nil {
				t.Fatalf("ListVersions() on %s = %v, nil error; want a non-nil error", testCase.name, versions)
			}
			if len(versions) == 0 {
				t.Fatalf("ListVersions() on %s returned an empty list alongside the error %v; want the built-in fallback", testCase.name, err)
			}
			fallback := FallbackVersions()
			if len(versions) != len(fallback) {
				t.Errorf("ListVersions() on %s returned %d versions, want the %d built-in ones", testCase.name, len(versions), len(fallback))
			}
			for index := range fallback {
				if versions[index] != fallback[index] {
					t.Errorf("versions[%d] = %+v, want the built-in %+v", index, versions[index], fallback[index])
					break
				}
			}
		})
	}
}

// TestFallbackVersionsNeverEmpty pins the embedded list: non-empty, newest first,
// no duplicates, and the newest entry is stable so the wizard has a default.
func TestFallbackVersionsNeverEmpty(t *testing.T) {
	versions := FallbackVersions()
	if len(versions) == 0 {
		t.Fatal("FallbackVersions() is empty; the wizard would have nothing to offer offline")
	}
	if !versions[0].Stable {
		t.Errorf("the newest fallback version %q is not marked stable, so the wizard has no default", versions[0].Version)
	}
	seen := make(map[string]bool, len(versions))
	for index, version := range versions {
		if version.Version == "" {
			t.Errorf("versions[%d] has an empty Version", index)
		}
		if seen[version.Version] {
			t.Errorf("version %q appears more than once", version.Version)
		}
		seen[version.Version] = true
		if !version.Stable {
			t.Errorf("versions[%d] (%q) is not stable; the fallback list should only hold final releases", index, version.Version)
		}
		if index > 0 {
			if compared := paperCompareVersions(versions[index-1].Version, version.Version); compared <= 0 {
				t.Errorf("versions are not newest-first at index %d: %q then %q", index, versions[index-1].Version, version.Version)
			}
		}
	}

	// The returned slice must be a copy: a caller sorting it must not corrupt the
	// embedded list.
	versions[0] = PaperVersion{Version: "broken"}
	if FallbackVersions()[0].Version == "broken" {
		t.Error("FallbackVersions() returns the embedded slice itself; callers can corrupt it")
	}
}

// TestPaperVersionClientTimeout is the anti-hang test for the version API: a
// stalled server must produce an error, not block the wizard for ever.
func TestPaperVersionClientTimeout(t *testing.T) {
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Return as soon as the client gives up, so the test server itself never
		// keeps the handler goroutine alive for long.
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))

	client := &PaperVersionClient{BaseURL: server.URL, HTTP: &http.Client{Timeout: 150 * time.Millisecond}}
	started := time.Now()
	versions, err := client.ListVersions(context.Background())
	elapsed := time.Since(started)

	if err == nil {
		t.Fatalf("ListVersions() against a stalled server = %v, nil error; want a timeout error", versions)
	}
	if len(versions) == 0 {
		t.Error("ListVersions() returned no versions alongside the timeout error; want the built-in fallback")
	}
	if elapsed > 5*time.Second {
		t.Errorf("ListVersions() took %v to give up, want roughly the 150ms client timeout", elapsed)
	}
}

// TestPluginClientTimeout is the anti-hang test for the search API. A wizard that
// hangs for ever on a dead mirror is the exact failure mode this guards.
func TestPluginClientTimeout(t *testing.T) {
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))

	client := &PluginClient{BaseURL: server.URL, HTTP: &http.Client{Timeout: 150 * time.Millisecond}}
	started := time.Now()
	hits, err := client.Search(context.Background(), PluginSearchOptions{Query: "essentials"})
	elapsed := time.Since(started)

	if err == nil {
		t.Fatalf("Search() against a stalled server = %v, nil error; want a timeout error", hits)
	}
	if elapsed > 5*time.Second {
		t.Errorf("Search() took %v to give up, want roughly the 150ms client timeout", elapsed)
	}
}

// TestPluginHTTPClientAlwaysHasTimeout pins the guarantee that no caller can hand
// the clients an unbounded *http.Client.
func TestPluginHTTPClientAlwaysHasTimeout(t *testing.T) {
	if got := pluginsHTTPClient(nil); got.Timeout <= 0 {
		t.Errorf("pluginsHTTPClient(nil).Timeout = %v, want a positive timeout", got.Timeout)
	}
	if got := pluginsHTTPClient(&http.Client{}); got.Timeout <= 0 {
		t.Errorf("pluginsHTTPClient(&http.Client{}).Timeout = %v, want the default timeout", got.Timeout)
	}
	if got := pluginsHTTPClient(&http.Client{Timeout: -time.Second}); got.Timeout <= 0 {
		t.Errorf("pluginsHTTPClient(negative timeout).Timeout = %v, want the default timeout", got.Timeout)
	}
	// An explicit finite timeout must be respected, not overwritten.
	if got := pluginsHTTPClient(&http.Client{Timeout: 2 * time.Second}); got.Timeout != 2*time.Second {
		t.Errorf("pluginsHTTPClient(2s).Timeout = %v, want 2s", got.Timeout)
	}
}

// -----------------------------------------------------------------------------
// DownloadLatest
// -----------------------------------------------------------------------------

// jarPayload is a fake plugin jar. It starts with the zip magic bytes, as a real
// jar does, so the HTML-sniffing guard must leave it alone.
var jarPayload = append([]byte("PK\x03\x04"), bytes.Repeat([]byte{0x42}, 200)...)

// modrinthVersionObject is one entry of a fake project version list.
type modrinthVersionObject struct {
	ID           string
	GameVersions []string
	Loaders      []string
	FileURL      string
	Filename     string
	Primary      bool
}

// jsonPayload marshals the object into the documented Modrinth version shape.
func (version modrinthVersionObject) jsonPayload(t *testing.T) string {
	t.Helper()
	primary := version.Primary
	payload := map[string]any{
		"id":             version.ID,
		"project_id":     "prj123",
		"name":           "Release " + version.ID,
		"version_number": "1.0-" + version.ID,
		"game_versions":  version.GameVersions,
		"loaders":        version.Loaders,
		"files": []map[string]any{
			{
				"url":      version.FileURL,
				"filename": version.Filename,
				"primary":  primary,
				"size":     len(jarPayload),
			},
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshalling the fake version %+v: %v", version, err)
	}
	return string(encoded)
}

// versionsArray renders the JSON array served at /project/{id}/version.
func versionsArray(t *testing.T, versions ...modrinthVersionObject) string {
	t.Helper()
	parts := make([]string, 0, len(versions))
	for _, version := range versions {
		parts = append(parts, version.jsonPayload(t))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// newFakeModrinthDownload wires a fake Modrinth API serving exactly the three
// endpoints DownloadLatest uses: the project, its version list and the jar.
//
// buildVersions receives the jar URL so that the version list can point at this
// same test server. It also returns a pointer to the recorded request paths so a
// test can assert the call sequence.
func newFakeModrinthDownload(t *testing.T, projectRef, projectID string, jar []byte, buildVersions func(jarURL string) string) (*httptest.Server, *[]string) {
	t.Helper()

	requests := new([]string)
	var server *httptest.Server
	server = newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests = append(*requests, r.URL.Path)
		switch r.URL.Path {
		case "/project/" + projectRef, "/project/" + projectID:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"`+projectID+`","slug":"`+projectRef+`"}`)
		case "/project/" + projectID + "/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, buildVersions(server.URL+"/files/plugin.jar"))
		case "/files/plugin.jar":
			w.Header().Set("Content-Type", "application/java-archive")
			_, _ = w.Write(jar)
		default:
			http.NotFound(w, r)
		}
	}))
	return server, requests
}

// TestDownloadLatestInstallsJar is the end-to-end download test: it walks the
// three requests, installs the jar and checks the bytes on disk exactly.
func TestDownloadLatestInstallsJar(t *testing.T) {
	server, requests := newFakeModrinthDownload(t, "essentialsx", "prj123", jarPayload, func(jarURL string) string {
		return versionsArray(t,
			modrinthVersionObject{ID: "v2", GameVersions: []string{"1.21.4"}, Loaders: []string{"paper"}, FileURL: jarURL, Filename: "essentialsx-2.0.jar"},
			modrinthVersionObject{ID: "v1", GameVersions: []string{"1.20.6"}, Loaders: []string{"paper"}, FileURL: jarURL, Filename: "essentialsx-1.0.jar"},
		)
	})

	root := t.TempDir()
	pluginsDir := filepath.Join(root, "plugins")

	client := NewPluginClient(server.URL)
	result, err := client.DownloadLatest(context.Background(), "essentialsx", "1.21.4", "paper", pluginsDir, 0, 0)
	if err != nil {
		t.Fatalf("DownloadLatest() error: %v", err)
	}

	// The three calls must happen in order: project, versions, jar.
	wantRequests := []string{"/project/essentialsx", "/project/prj123/version", "/files/plugin.jar"}
	if len(*requests) != len(wantRequests) {
		t.Fatalf("requested %v, want %v", *requests, wantRequests)
	}
	for index, want := range wantRequests {
		if (*requests)[index] != want {
			t.Errorf("request %d = %q, want %q (full sequence: %v)", index, (*requests)[index], want, *requests)
		}
	}

	if result.ProjectID != "prj123" {
		t.Errorf("result.ProjectID = %q, want %q", result.ProjectID, "prj123")
	}
	if result.VersionID != "v2" {
		t.Errorf("result.VersionID = %q, want the newest compatible version %q", result.VersionID, "v2")
	}
	if result.Filename != "essentialsx-2.0.jar" {
		t.Errorf("result.Filename = %q, want %q", result.Filename, "essentialsx-2.0.jar")
	}
	if want := filepath.Join(pluginsDir, "essentialsx-2.0.jar"); result.Path != want {
		t.Errorf("result.Path = %q, want %q", result.Path, want)
	}
	if result.Bytes != int64(len(jarPayload)) {
		t.Errorf("result.Bytes = %d, want %d", result.Bytes, len(jarPayload))
	}

	written, err := os.ReadFile(result.Path)
	if err != nil {
		t.Fatalf("reading the installed jar: %v", err)
	}
	if !bytes.Equal(written, jarPayload) {
		t.Errorf("the installed jar is %d bytes, want the %d served bytes byte-for-byte", len(written), len(jarPayload))
	}

	// No temporary file may survive a successful install.
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		t.Fatalf("reading the plugins directory: %v", err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Errorf("plugins directory holds %v, want only the installed jar", names)
	}
}

// TestDownloadLatestReplacesExistingJar covers the upgrade path: installing over an
// older jar of the same name must replace it, never append or fail.
func TestDownloadLatestReplacesExistingJar(t *testing.T) {
	server, _ := newFakeModrinthDownload(t, "essentialsx", "prj123", jarPayload, func(jarURL string) string {
		return versionsArray(t,
			modrinthVersionObject{ID: "v2", GameVersions: []string{"1.21.4"}, Loaders: []string{"paper"}, FileURL: jarURL, Filename: "essentialsx.jar"},
		)
	})

	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatalf("creating the plugins directory: %v", err)
	}
	stalePath := filepath.Join(pluginsDir, "essentialsx.jar")
	stale := []byte("PK\x03\x04 an older and much longer stale jar body that must disappear entirely")
	if err := os.WriteFile(stalePath, stale, 0o644); err != nil {
		t.Fatalf("writing the stale jar: %v", err)
	}

	client := NewPluginClient(server.URL)
	if _, err := client.DownloadLatest(context.Background(), "essentialsx", "1.21.4", "paper", pluginsDir, 0, 0); err != nil {
		t.Fatalf("DownloadLatest() over an existing jar error: %v", err)
	}

	written, err := os.ReadFile(stalePath)
	if err != nil {
		t.Fatalf("reading the replaced jar: %v", err)
	}
	if !bytes.Equal(written, jarPayload) {
		t.Errorf("the jar was not replaced: got %d bytes, want the %d served bytes", len(written), len(jarPayload))
	}
}

// TestDownloadLatestSanitizesHostileFilename is the path-traversal guard: a mirror
// (or a compromised project) that names a file "../../evil.jar" must still land
// inside pluginsDir.
func TestDownloadLatestSanitizesHostileFilename(t *testing.T) {
	for _, hostileName := range []string{
		"../../evil.jar",
		"../../../evil.jar",
		`..\..\evil.jar`,
		"/etc/evil.jar",
		"subdir/evil.jar",
	} {
		t.Run(hostileName, func(t *testing.T) {
			server, _ := newFakeModrinthDownload(t, "evil", "prj123", jarPayload, func(jarURL string) string {
				return versionsArray(t,
					modrinthVersionObject{ID: "v1", GameVersions: []string{"1.21.4"}, Loaders: []string{"paper"}, FileURL: jarURL, Filename: hostileName},
				)
			})

			root := t.TempDir()
			pluginsDir := filepath.Join(root, "plugins")

			client := NewPluginClient(server.URL)
			result, err := client.DownloadLatest(context.Background(), "evil", "1.21.4", "paper", pluginsDir, 0, 0)
			if err != nil {
				t.Fatalf("DownloadLatest() with filename %q error: %v", hostileName, err)
			}

			// The sanitised name must be a bare file name.
			if result.Filename != "evil.jar" {
				t.Errorf("result.Filename = %q, want the sanitised %q", result.Filename, "evil.jar")
			}
			if strings.ContainsRune(result.Filename, '/') || strings.ContainsRune(result.Filename, '\\') {
				t.Errorf("result.Filename = %q still contains a path separator", result.Filename)
			}

			// The jar must be inside pluginsDir.
			inside := filepath.Join(pluginsDir, "evil.jar")
			if result.Path != inside {
				t.Errorf("result.Path = %q, want %q", result.Path, inside)
			}
			if _, statErr := os.Stat(inside); statErr != nil {
				t.Errorf("the jar was not written inside the plugins directory: %v", statErr)
			}

			// And nothing may have escaped it.
			for _, escaped := range []string{
				filepath.Join(root, "evil.jar"),
				filepath.Join(filepath.Dir(root), "evil.jar"),
				filepath.Join(pluginsDir, "subdir", "evil.jar"),
			} {
				if _, statErr := os.Stat(escaped); statErr == nil {
					t.Errorf("a file escaped to %s; the filename sanitisation failed", escaped)
				}
			}

			// Exactly one file, inside the plugins directory.
			var found []string
			err = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if !info.IsDir() {
					found = append(found, path)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("walking %s: %v", root, err)
			}
			if len(found) != 1 || found[0] != inside {
				t.Errorf("files under the temp root = %v, want only %q", found, inside)
			}
		})
	}
}

// TestDownloadLatestNoCompatibleVersion checks the actionable error when a plugin
// exists but publishes nothing for the requested version and loader.
func TestDownloadLatestNoCompatibleVersion(t *testing.T) {
	server, _ := newFakeModrinthDownload(t, "essentialsx", "prj123", jarPayload, func(jarURL string) string {
		return versionsArray(t,
			modrinthVersionObject{ID: "fabric-only", GameVersions: []string{"1.21.4"}, Loaders: []string{"fabric"}, FileURL: jarURL, Filename: "wrong-loader.jar"},
			modrinthVersionObject{ID: "old-paper", GameVersions: []string{"1.16.5"}, Loaders: []string{"paper"}, FileURL: jarURL, Filename: "too-old.jar"},
		)
	})

	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	client := NewPluginClient(server.URL)

	result, err := client.DownloadLatest(context.Background(), "essentialsx", "1.21.4", "paper", pluginsDir, 0, 0)
	if err == nil {
		t.Fatalf("DownloadLatest() with no compatible version = %+v, nil error; want a clear error", result)
	}
	message := err.Error()
	for _, want := range []string{"essentialsx", "1.21.4", "paper"} {
		if !strings.Contains(message, want) {
			t.Errorf("error %q does not name %q", message, want)
		}
	}
	if !strings.Contains(message, "no compatible version") {
		t.Errorf("error %q does not explain that no compatible version exists", message)
	}

	// Nothing may be written when the install fails.
	if _, statErr := os.Stat(pluginsDir); statErr == nil {
		entries, readErr := os.ReadDir(pluginsDir)
		if readErr == nil && len(entries) != 0 {
			t.Errorf("the plugins directory holds %d entries after a failed install, want none", len(entries))
		}
	}
}

// TestDownloadLatestRejectsHTMLPage is the classic dead-mirror failure: the URL
// answers 200 with a login or error page. Installing that as a jar would leave a
// server that crashes on start.
func TestDownloadLatestRejectsHTMLPage(t *testing.T) {
	const htmlPage = "<!DOCTYPE html><html><head><title>Mirror error</title></head><body>Not found</body></html>"

	for _, testCase := range []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "content-type text/html", contentType: "text/html; charset=utf-8", body: htmlPage},
		{name: "html body with a misleading content-type", contentType: "application/java-archive", body: htmlPage},
		{name: "xml error document", contentType: "application/xml", body: `<?xml version="1.0"?><Error><Code>NoSuchKey</Code></Error>`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var server *httptest.Server
			server = newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/project/essentialsx", "/project/prj123":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"prj123","slug":"essentialsx"}`)
				case "/project/prj123/version":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, versionsArray(t, modrinthVersionObject{
						ID: "v1", GameVersions: []string{"1.21.4"}, Loaders: []string{"paper"},
						FileURL: server.URL + "/files/plugin.jar", Filename: "essentialsx.jar",
					}))
				case "/files/plugin.jar":
					w.Header().Set("Content-Type", testCase.contentType)
					_, _ = io.WriteString(w, testCase.body)
				default:
					http.NotFound(w, r)
				}
			}))

			pluginsDir := filepath.Join(t.TempDir(), "plugins")
			client := NewPluginClient(server.URL)

			result, err := client.DownloadLatest(context.Background(), "essentialsx", "1.21.4", "paper", pluginsDir, 0, 0)
			if err == nil {
				t.Fatalf("DownloadLatest() against an HTML page = %+v, nil error; want an error", result)
			}
			message := err.Error()
			if !strings.Contains(message, "page") {
				t.Errorf("error %q does not mention that the mirror returned a page", message)
			}
			if !strings.Contains(message, "instead") {
				t.Errorf("error %q does not make clear that a page was returned instead of a jar", message)
			}

			// No bogus jar may be installed, and no temporary file may be left.
			if entries, readErr := os.ReadDir(pluginsDir); readErr == nil {
				for _, entry := range entries {
					t.Errorf("empty or bogus install left %q in the plugins directory", entry.Name())
				}
			}
		})
	}
}

// TestDownloadLatestRejectsEmptyResponse covers a 200 with no body: a zero-byte jar
// is worthless and must be reported rather than installed.
func TestDownloadLatestRejectsEmptyResponse(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		contentType string
	}{
		{name: "no content type", contentType: ""},
		{name: "jar content type", contentType: "application/java-archive"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var server *httptest.Server
			server = newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/project/essentialsx", "/project/prj123":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"prj123","slug":"essentialsx"}`)
				case "/project/prj123/version":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, versionsArray(t, modrinthVersionObject{
						ID: "v1", GameVersions: []string{"1.21.4"}, Loaders: []string{"paper"},
						FileURL: server.URL + "/files/plugin.jar", Filename: "essentialsx.jar",
					}))
				case "/files/plugin.jar":
					if testCase.contentType != "" {
						w.Header().Set("Content-Type", testCase.contentType)
					}
					w.Header().Set("Content-Length", "0")
				default:
					http.NotFound(w, r)
				}
			}))

			pluginsDir := filepath.Join(t.TempDir(), "plugins")
			client := NewPluginClient(server.URL)

			result, err := client.DownloadLatest(context.Background(), "essentialsx", "1.21.4", "paper", pluginsDir, 0, 0)
			if err == nil {
				t.Fatalf("DownloadLatest() against a 0-byte response = %+v, nil error; want an error", result)
			}
			if !strings.Contains(err.Error(), "empty") {
				t.Errorf("error %q does not mention that the file was empty", err)
			}
			if entries, readErr := os.ReadDir(pluginsDir); readErr == nil {
				for _, entry := range entries {
					t.Errorf("a 0-byte download left %q in the plugins directory", entry.Name())
				}
			}
		})
	}
}

// TestDownloadLatestPurpurAcceptsPaperLoader proves the loader tolerance on the
// download path: a purpur server installs plugins that only advertise paper.
func TestDownloadLatestPurpurAcceptsPaperLoader(t *testing.T) {
	server, _ := newFakeModrinthDownload(t, "essentialsx", "prj123", jarPayload, func(jarURL string) string {
		return versionsArray(t,
			modrinthVersionObject{ID: "v2", GameVersions: []string{"1.21.4"}, Loaders: []string{"paper"}, FileURL: jarURL, Filename: "essentialsx.jar"},
		)
	})

	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	client := NewPluginClient(server.URL)

	result, err := client.DownloadLatest(context.Background(), "essentialsx", "1.21.4", "purpur", pluginsDir, 0, 0)
	if err != nil {
		t.Fatalf("DownloadLatest() on a purpur core with a paper-only plugin error: %v", err)
	}
	if result.VersionID != "v2" {
		t.Errorf("result.VersionID = %q, want %q", result.VersionID, "v2")
	}
}

// TestDownloadLatestWithoutMCVersionSkipsVersionFiltering covers the documented
// "empty mcVersion means no version filter" rule.
func TestDownloadLatestWithoutMCVersionSkipsVersionFiltering(t *testing.T) {
	server, _ := newFakeModrinthDownload(t, "essentialsx", "prj123", jarPayload, func(jarURL string) string {
		return versionsArray(t,
			modrinthVersionObject{ID: "newest", GameVersions: []string{"26.3"}, Loaders: []string{"paper"}, FileURL: jarURL, Filename: "essentialsx.jar"},
		)
	})

	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	client := NewPluginClient(server.URL)

	result, err := client.DownloadLatest(context.Background(), "essentialsx", "", "paper", pluginsDir, 0, 0)
	if err != nil {
		t.Fatalf("DownloadLatest() with an empty mcVersion error: %v", err)
	}
	if result.VersionID != "newest" {
		t.Errorf("result.VersionID = %q, want %q", result.VersionID, "newest")
	}
}

// TestDownloadLatestRejectsUnsafeProjectRef keeps path traversal out of the project
// endpoint itself.
func TestDownloadLatestRejectsUnsafeProjectRef(t *testing.T) {
	client := NewPluginClient("http://127.0.0.1:1")
	for _, reference := range []string{"", "   ", "../../etc/passwd", "a/b", `a\b`, "slug?x=1"} {
		if _, err := client.DownloadLatest(context.Background(), reference, "1.21.4", "paper", t.TempDir(), 0, 0); err == nil {
			t.Errorf("DownloadLatest(project=%q) = nil error, want a rejection", reference)
		}
	}
}

// TestDownloadLatestReportsProjectResolveFailure checks that an unresolvable plugin
// produces an error naming it, instead of writing an empty file.
func TestDownloadLatestReportsProjectResolveFailure(t *testing.T) {
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
	}))

	client := NewPluginClient(server.URL)
	_, err := client.DownloadLatest(context.Background(), "does-not-exist", "1.21.4", "paper", filepath.Join(t.TempDir(), "plugins"), 0, 0)
	if err == nil {
		t.Fatal("DownloadLatest() for a missing project = nil error, want an error")
	}
	if !strings.Contains(err.Error(), "does-not-exist") {
		t.Errorf("error %q does not name the plugin", err)
	}
}

// -----------------------------------------------------------------------------
// Pure helpers
// -----------------------------------------------------------------------------

// TestPluginSafeFilename pins the sanitiser directly, including the Windows
// separator that filepath.Base would not catch on Linux.
func TestPluginSafeFilename(t *testing.T) {
	for _, testCase := range []struct {
		raw, fallback, want string
	}{
		{raw: "essentialsx-2.0.jar", want: "essentialsx-2.0.jar"},
		{raw: "../../evil.jar", want: "evil.jar"},
		{raw: `..\..\evil.jar`, want: "evil.jar"},
		{raw: "/absolute/evil.jar", want: "evil.jar"},
		{raw: "nested/dir/plugin.jar", want: "plugin.jar"},
		{raw: "plugin", want: "plugin.jar"},
		{raw: "  spaced.jar  ", want: "spaced.jar"},
		{raw: "", fallback: "fallback-name", want: "fallback-name.jar"},
		{raw: "..", fallback: "fallback-name", want: "fallback-name.jar"},
		{raw: "", fallback: "", want: "plugin.jar"},
	} {
		if got := pluginsSafeFilename(testCase.raw, testCase.fallback); got != testCase.want {
			t.Errorf("pluginsSafeFilename(%q, %q) = %q, want %q", testCase.raw, testCase.fallback, got, testCase.want)
		}
	}
}

// TestPluginConfineToDirectory pins the independent second guard.
func TestPluginConfineToDirectory(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "plugins")

	got, err := pluginsConfineToDirectory(directory, "plugin.jar")
	if err != nil {
		t.Fatalf("pluginsConfineToDirectory(plugin.jar) error: %v", err)
	}
	if want := filepath.Join(directory, "plugin.jar"); got != want {
		t.Errorf("path = %q, want %q", got, want)
	}

	for _, hostile := range []string{"../evil.jar", "..", "../../evil.jar"} {
		if _, err := pluginsConfineToDirectory(directory, hostile); err == nil {
			t.Errorf("pluginsConfineToDirectory(%q) = nil error, want a refusal", hostile)
		}
	}
}

// TestPaperCompareVersions pins the numeric ordering rules the version picker
// depends on.
func TestPaperCompareVersions(t *testing.T) {
	for _, testCase := range []struct {
		a, b       string
		wantSign   int
		comparison string
	}{
		{a: "1.21.11", b: "1.21.4", wantSign: 1, comparison: "numeric segments, not lexicographic"},
		{a: "1.21.4", b: "1.21.11", wantSign: -1, comparison: "numeric segments, reversed"},
		{a: "1.21", b: "1.20.6", wantSign: 1, comparison: "shorter version with a larger minor"},
		{a: "1.21.4", b: "1.21.4-rc1", wantSign: 1, comparison: "a final release beats its own rc"},
		{a: "1.21.4-rc1", b: "1.21.4", wantSign: -1, comparison: "an rc loses to its own final release"},
		{a: "26.3", b: "1.21.11", wantSign: 1, comparison: "the date-like scheme sorts above 1.21"},
		{a: "1.20", b: "1.20.0", wantSign: -1, comparison: "numerically equal, so the literal string breaks the tie deterministically"},
		{a: "1.21.4", b: "1.21.4", wantSign: 0, comparison: "identical versions"},
	} {
		if got := paperCompareVersions(testCase.a, testCase.b); sign(got) != testCase.wantSign {
			t.Errorf("paperCompareVersions(%q, %q) = %d, want sign %d (%s)", testCase.a, testCase.b, got, testCase.wantSign, testCase.comparison)
		}
	}
}

// sign reduces a comparison result to -1, 0 or 1.
func sign(value int) int {
	switch {
	case value > 0:
		return 1
	case value < 0:
		return -1
	default:
		return 0
	}
}

// TestPluginLooksLikeVersionString guards the noise filter that keeps URLs and
// display names out of the version list.
func TestPluginLooksLikeVersionString(t *testing.T) {
	for _, valid := range []string{"1.21.4", "1.21", "1.21.11-pre5", "26.3-rc-3", "24w14potato", "1.7.10"} {
		if !pluginsLooksLikeVersionString(valid) {
			t.Errorf("pluginsLooksLikeVersionString(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "https://fill.papermc.io/v3/projects/paper", "Paper", " 1.21", "1.21.4 <b>", "1;2;3"} {
		if pluginsLooksLikeVersionString(invalid) {
			t.Errorf("pluginsLooksLikeVersionString(%q) = true, want false", invalid)
		}
	}
}

// TestPluginsJoinURL covers the base-URL joining that makes mirror sub-paths work.
func TestPluginsJoinURL(t *testing.T) {
	for _, testCase := range []struct {
		base, path, want string
	}{
		{base: "https://api.modrinth.com/v2", path: "/search", want: "https://api.modrinth.com/v2/search"},
		{base: "https://api.modrinth.com/v2/", path: "/search", want: "https://api.modrinth.com/v2/search"},
		{base: "https://mirror.example.com/modrinth/v2", path: "/project/x", want: "https://mirror.example.com/modrinth/v2/project/x"},
		{base: "http://127.0.0.1:8080", path: "/search", want: "http://127.0.0.1:8080/search"},
	} {
		got, err := pluginsJoinURL(testCase.base, testCase.path)
		if err != nil {
			t.Fatalf("pluginsJoinURL(%q, %q) error: %v", testCase.base, testCase.path, err)
		}
		if got != testCase.want {
			t.Errorf("pluginsJoinURL(%q, %q) = %q, want %q", testCase.base, testCase.path, got, testCase.want)
		}
	}

	for _, invalid := range []string{"", "   ", "api.modrinth.com/v2", "/v2", "://missing-scheme"} {
		if got, err := pluginsJoinURL(invalid, "/search"); err == nil {
			t.Errorf("pluginsJoinURL(%q) = %q, nil error; want a rejection of the relative base", invalid, got)
		}
	}
}

// TestPluginsResolveDownloadURL covers absolute CDN URLs (used as-is) and relative
// mirror URLs (resolved against the base).
func TestPluginsResolveDownloadURL(t *testing.T) {
	absolute := "https://cdn.modrinth.com/data/x/versions/y/plugin.jar"
	if got, err := pluginsResolveDownloadURL("https://api.modrinth.com/v2", absolute); err != nil || got != absolute {
		t.Errorf("pluginsResolveDownloadURL(absolute) = %q, %v; want %q, nil", got, err, absolute)
	}

	got, err := pluginsResolveDownloadURL("https://mirror.example.com/modrinth/v2", "/files/plugin.jar")
	if err != nil {
		t.Fatalf("pluginsResolveDownloadURL(relative) error: %v", err)
	}
	if want := "https://mirror.example.com/files/plugin.jar"; got != want {
		t.Errorf("pluginsResolveDownloadURL(relative) = %q, want %q", got, want)
	}

	if _, err := pluginsResolveDownloadURL("https://api.modrinth.com/v2", "   "); err == nil {
		t.Error("pluginsResolveDownloadURL(\"   \") = nil error, want a rejection")
	}
}

// TestPluginsIsHTMLContentType covers the content-type half of the page guard.
func TestPluginsIsHTMLContentType(t *testing.T) {
	for _, html := range []string{"text/html", "text/html; charset=utf-8", "TEXT/HTML", "  text/html  ", "application/xhtml+xml"} {
		if !pluginsIsHTMLContentType(html) {
			t.Errorf("pluginsIsHTMLContentType(%q) = false, want true", html)
		}
	}
	for _, notHTML := range []string{"", "application/java-archive", "application/octet-stream", "application/json", "text/plain"} {
		if pluginsIsHTMLContentType(notHTML) {
			t.Errorf("pluginsIsHTMLContentType(%q) = true, want false", notHTML)
		}
	}
}

// TestPluginsPrimaryFile covers the primary-file selection rule.
func TestPluginsPrimaryFile(t *testing.T) {
	files := []modrinthFile{
		{URL: "https://example.com/extra.jar", Filename: "extra.jar"},
		{URL: "https://example.com/main.jar", Filename: "main.jar", Primary: true},
	}
	chosen, ok := pluginsPrimaryFile(files)
	if !ok {
		t.Fatal("pluginsPrimaryFile() found no file, want the primary one")
	}
	if chosen.Filename != "main.jar" {
		t.Errorf("pluginsPrimaryFile() = %q, want the primary %q", chosen.Filename, "main.jar")
	}

	// With no primary flag, the first file wins.
	chosen, ok = pluginsPrimaryFile([]modrinthFile{
		{URL: "https://example.com/first.jar", Filename: "first.jar"},
		{URL: "https://example.com/second.jar", Filename: "second.jar"},
	})
	if !ok || chosen.Filename != "first.jar" {
		t.Errorf("pluginsPrimaryFile() without a primary = %q, %v; want the first file", chosen.Filename, ok)
	}

	if _, ok := pluginsPrimaryFile(nil); ok {
		t.Error("pluginsPrimaryFile(nil) reported a file, want none")
	}
	if _, ok := pluginsPrimaryFile([]modrinthFile{{Filename: "no-url.jar"}}); ok {
		t.Error("pluginsPrimaryFile() accepted a file without a URL")
	}
}

// TestPluginsFlexInt64 covers the tolerant download counter.
func TestPluginsFlexInt64(t *testing.T) {
	for _, testCase := range []struct {
		payload string
		want    int64
	}{
		{payload: `950412`, want: 950412},
		{payload: `"950412"`, want: 950412},
		{payload: `null`, want: 0},
		{payload: `""`, want: 0},
		{payload: `0`, want: 0},
		{payload: `"not a number"`, want: 0},
		{payload: `1.5e6`, want: 1500000},
	} {
		var value pluginsFlexInt64
		if err := json.Unmarshal([]byte(testCase.payload), &value); err != nil {
			t.Errorf("pluginsFlexInt64.UnmarshalJSON(%s) error: %v", testCase.payload, err)
			continue
		}
		if int64(value) != testCase.want {
			t.Errorf("pluginsFlexInt64(%s) = %d, want %d", testCase.payload, int64(value), testCase.want)
		}
	}
}

// TestPluginsSearchLimitAndOffset pins the clamping helpers directly.
func TestPluginsSearchLimitAndOffset(t *testing.T) {
	for _, testCase := range []struct {
		in, want int
	}{{0, 10}, {-1, 10}, {1, 1}, {99, 99}, {100, 100}, {101, 100}, {1 << 20, 100}} {
		if got := pluginsSearchLimit(testCase.in); got != testCase.want {
			t.Errorf("pluginsSearchLimit(%d) = %d, want %d", testCase.in, got, testCase.want)
		}
	}
	for _, testCase := range []struct {
		in, want int
	}{{-1, 0}, {0, 0}, {25, 25}} {
		if got := pluginsSearchOffset(testCase.in); got != testCase.want {
			t.Errorf("pluginsSearchOffset(%d) = %d, want %d", testCase.in, got, testCase.want)
		}
	}
}

// TestPluginLoadersForCore pins the loader sets for both facets and downloads.
func TestPluginLoadersForCore(t *testing.T) {
	if got := pluginsSearchLoaders("paper"); len(got) != 1 || got[0] != "paper" {
		t.Errorf("pluginsSearchLoaders(paper) = %v, want [paper]", got)
	}
	if got := pluginsSearchLoaders("PURPUR"); len(got) != 2 || got[0] != "paper" || got[1] != "purpur" {
		t.Errorf("pluginsSearchLoaders(PURPUR) = %v, want [paper purpur]", got)
	}
	if got := pluginsSearchLoaders("vanilla"); got != nil {
		t.Errorf("pluginsSearchLoaders(vanilla) = %v, want nil (no loader restriction)", got)
	}
	if got := pluginsDownloadLoaders("paper"); len(got) != 1 || got[0] != "paper" {
		t.Errorf("pluginsDownloadLoaders(paper) = %v, want [paper]", got)
	}
	if got := pluginsDownloadLoaders("purpur"); !pluginsContainsFold(got, "paper") {
		t.Errorf("pluginsDownloadLoaders(purpur) = %v, want it to accept paper plugins", got)
	}
}

// TestPluginsErrorsAreWrapped keeps the actionable-hint rule honest: every error
// the clients return must carry a hint, not just a bare sentinel.
func TestPluginsErrorsAreWrapped(t *testing.T) {
	server := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))

	client := NewPluginClient(server.URL)
	_, err := client.Search(context.Background(), PluginSearchOptions{})
	if err == nil {
		t.Fatal("Search() against a 503 = nil error, want an error")
	}
	if !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "mirror") {
		t.Errorf("error %q should mention the status and the mirror hint", err)
	}
	// The wrapped error must still be unwrappable to a non-nil cause.
	if errors.Unwrap(err) == nil {
		t.Errorf("error %q is not wrapped; callers cannot inspect the cause", err)
	}
}

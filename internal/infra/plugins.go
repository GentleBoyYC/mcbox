package infra

// Modrinth and PaperMC API clients, used by the plugin browser and the version
// picker of the setup wizard.
//
// Two product rules shape everything in this file:
//
//  1. Nothing may hang. The wizard runs inside an interactive SSH session, so a
//     mirror that accepts a connection and then never answers would freeze the
//     user's terminal with no way out. Every request therefore goes through a
//     *http.Client that always ends up carrying a timeout (see pluginsHTTPClient),
//     and every call is additionally bound to the caller's context.
//  2. Nothing may fail closed when it does not have to. An unreachable Paper API
//     must not stop somebody from creating a server, so ListVersions degrades to
//     a built-in list and reports the failure next to it instead of aborting the
//     wizard.
//
// Both APIs are parsed defensively: their exact JSON shape is not under our
// control and has changed between revisions (see the doc comments of
// parsePaperVersions and PluginClient.Search).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// paperFillBaseURL is the PaperMC "Fill" v3 API root. CLAUDE.md 4.2 mandates
	// v3 and explicitly forbids the deprecated v2 download endpoints.
	paperFillBaseURL = "https://fill.papermc.io/v3"

	// paperFillProjectPath is appended to the Fill base URL to reach the Paper
	// project descriptor. The full request URL is therefore
	// https://fill.papermc.io/v3/projects/paper .
	paperFillProjectPath = "/projects/paper"

	// modrinthBaseURL is the official Modrinth v2 API root, used whenever no
	// mirror is configured.
	modrinthBaseURL = "https://api.modrinth.com/v2"

	// pluginsUserAgent identifies mcbox to both APIs. This is not cosmetic:
	// Paper's CDN rejects clients that do not identify themselves, and Modrinth's
	// terms ask every API consumer to send a descriptive User-Agent.
	pluginsUserAgent = "mcbox/0.1 (+https://github.com/GentleBoyYC/mcbox)"

	// pluginsDefaultTimeout bounds one whole request when the caller did not pick
	// a shorter deadline. Thirty seconds is generous enough for a multi-megabyte
	// plugin jar over a slow link and short enough that a dead mirror cannot
	// wedge an interactive session.
	pluginsDefaultTimeout = 30 * time.Second

	// pluginsMaxJSONBytes caps how much of an API response is read. A mirror
	// could otherwise stream for ever into memory.
	pluginsMaxJSONBytes = 8 << 20

	// pluginsMaxJarBytes caps a single plugin download, for the same reason.
	pluginsMaxJarBytes = 512 << 20

	// pluginSearchDefaultLimit and pluginSearchMaxLimit bound PluginSearchOptions
	// .Limit. Modrinth itself tops out at 100 results per page.
	pluginSearchDefaultLimit = 10
	pluginSearchMaxLimit     = 100
)

// -----------------------------------------------------------------------------
// PaperMC "Fill" v3
// -----------------------------------------------------------------------------

// PaperVersion is one Minecraft version for which Paper publishes a build.
type PaperVersion struct {
	// Version is the Minecraft version string, for example "1.21.4".
	Version string
	// Stable reports whether this is a final release rather than a snapshot,
	// pre-release or release candidate. Pre-releases are kept in the list because
	// the wizard may want to show them, but it should default to a stable one.
	Stable bool
}

// PaperVersionClient queries the PaperMC "Fill" v3 API for the Minecraft
// versions Paper supports.
//
// The zero value is usable: an empty BaseURL means the public API and a nil HTTP
// client means a client with pluginsDefaultTimeout. Set both to point the client
// at a mirror or to tighten the timeout.
type PaperVersionClient struct {
	// BaseURL is the Fill v3 API root, for example
	// https://fill.papermc.io/v3. Empty means paperFillBaseURL.
	BaseURL string
	// HTTP performs every request. A nil client is replaced by one with a
	// default timeout, and a client with a non-positive Timeout is copied and
	// given that default, so no request can hang for ever.
	HTTP *http.Client
}

// NewPaperVersionClient returns a client for the public PaperMC Fill v3 API.
func NewPaperVersionClient() *PaperVersionClient {
	return &PaperVersionClient{
		BaseURL: paperFillBaseURL,
		HTTP:    &http.Client{Timeout: pluginsDefaultTimeout},
	}
}

// ListVersions returns the Minecraft versions Paper publishes builds for, newest
// first.
//
// It issues a single GET against BaseURL + "/projects/paper", i.e.
// https://fill.papermc.io/v3/projects/paper by default.
//
// Error contract, which the wizard relies on:
//
//   - err == nil means the list came from the API and is non-empty.
//   - err != nil means the API could not be used; the returned slice is then
//     always FallbackVersions(), a non-empty built-in list, so the wizard can
//     continue offline. The error carries the reason and is safe to show as a
//     warning.
//
// It never returns an empty slice together with a nil error.
func (c *PaperVersionClient) ListVersions(ctx context.Context) ([]PaperVersion, error) {
	versions, err := c.fetchVersions(ctx)
	if err != nil {
		return FallbackVersions(), fmt.Errorf("%w (falling back to the built-in list of %d known releases, so setup can continue offline)", err, len(fallbackPaperVersions))
	}
	if len(versions) == 0 {
		// Defensive: fetchVersions already rejects this, but the contract is loud
		// enough that it is worth guaranteeing it in one place only.
		return FallbackVersions(), errors.New("the PaperMC Fill v3 API returned no usable Minecraft versions (falling back to the built-in list)")
	}
	return versions, nil
}

// FallbackVersions returns the embedded static list of Minecraft releases,
// newest first. It never fails and never returns an empty slice, so it is safe to
// call even when the network is unusable.
//
// Every entry is a final Minecraft release, so every entry is marked stable; the
// first entry is therefore also the wizard's default choice. The list is a frozen
// snapshot of long-established releases on purpose: a stale but real list is
// better than a guessed one, and ListVersions supplies the live data whenever the
// network works.
func FallbackVersions() []PaperVersion {
	versions := make([]PaperVersion, len(fallbackPaperVersions))
	copy(versions, fallbackPaperVersions)
	return versions
}

// fallbackPaperVersions is the embedded list served by FallbackVersions. It is
// ordered newest first and must stay that way; a comment cannot enforce ordering,
// so the test asserts it.
var fallbackPaperVersions = []PaperVersion{
	{Version: "1.21.4", Stable: true},
	{Version: "1.21.3", Stable: true},
	{Version: "1.21.1", Stable: true},
	{Version: "1.21", Stable: true},
	{Version: "1.20.6", Stable: true},
	{Version: "1.20.4", Stable: true},
	{Version: "1.20.1", Stable: true},
	{Version: "1.20", Stable: true},
	{Version: "1.19.4", Stable: true},
	{Version: "1.19.2", Stable: true},
	{Version: "1.18.2", Stable: true},
	{Version: "1.16.5", Stable: true},
	{Version: "1.12.2", Stable: true},
}

// fetchVersions performs the Fill request and parses it. Every failure mode is an
// error; ListVersions is what turns that into the fallback contract.
func (c *PaperVersionClient) fetchVersions(ctx context.Context) ([]PaperVersion, error) {
	base, client := paperFillBaseURL, pluginsHTTPClient(nil)
	if c != nil {
		if trimmed := strings.TrimSpace(c.BaseURL); trimmed != "" {
			base = trimmed
		}
		client = pluginsHTTPClient(c.HTTP)
	}

	requestURL, err := pluginsJoinURL(base, paperFillProjectPath)
	if err != nil {
		return nil, fmt.Errorf("building the PaperMC Fill v3 request: %w", err)
	}

	var payload json.RawMessage
	if err := pluginsGetJSON(ctx, client, requestURL, "application/json", &payload); err != nil {
		return nil, fmt.Errorf("querying the PaperMC Fill v3 API: %w", err)
	}

	versions, err := parsePaperVersions(payload)
	if err != nil {
		return nil, fmt.Errorf("interpreting the PaperMC Fill v3 response from %s: %w", requestURL, err)
	}
	if len(versions) == 0 {
		return nil, fmt.Errorf("the PaperMC Fill v3 response from %s contains no Minecraft versions", requestURL)
	}
	return versions, nil
}

// parsePaperVersions extracts Minecraft versions from a Fill v3 payload.
//
// The shape is parsed defensively instead of as a fixed struct, because it is not
// documented as stable and has to survive a revision:
//
//   - The live document is {"project":{"id":"paper","name":"Paper"},
//     "versions":{"1.21":["1.21.11","1.21.4"],"1.20":["1.20.6"]}}, i.e. version
//     groups keyed by minor line, each holding the concrete versions.
//   - A "versions" key is therefore looked for at any depth, so a response that
//     nests the project object (or wraps it one level deeper) still works, and
//     the value is accepted as an object, an array, or a plain string.
//   - Version objects ({"version":"1.21.4","stable":true}) are understood too, and
//     an explicit stability flag is honoured when present.
//   - Every harvested string is validated with pluginsLooksLikeVersionString, so a
//     future API that inlines a URL or a display name under "versions" cannot
//     pollute the list.
//
// The result is de-duplicated and sorted newest first. A payload that yields no
// versions is reported as an error rather than as an empty list.
func parsePaperVersions(payload []byte) ([]PaperVersion, error) {
	if len(payload) == 0 {
		return nil, errors.New("the response body is empty")
	}
	var document any
	if err := json.Unmarshal(payload, &document); err != nil {
		return nil, fmt.Errorf("the response is not valid JSON: %w", err)
	}
	collector := newPaperVersionCollector()
	collector.harvest(document, false, 0)
	return collector.versions(), nil
}

// paperVersionEntry is one version as harvested, before de-duplication is
// resolved and before missing stability flags are derived.
type paperVersionEntry struct {
	version  string
	stable   bool
	explicit bool // an explicit stability flag was present in the payload
}

// paperVersionCollector accumulates versions while the payload is walked.
type paperVersionCollector struct {
	entries []paperVersionEntry
	index   map[string]int
}

// newPaperVersionCollector returns an empty collector.
func newPaperVersionCollector() *paperVersionCollector {
	return &paperVersionCollector{index: make(map[string]int)}
}

// harvest walks an already decoded JSON value and records every version it can
// recognise. The walk is bounded in depth so that a pathologically nested payload
// cannot exhaust the stack.
//
// inVersions is true once the walk has entered a "versions" collection; until
// then only "versions" keys are followed, which is what keeps unrelated strings
// (project names, URLs) out of the result.
func (c *paperVersionCollector) harvest(node any, inVersions bool, depth int) {
	const maxDepth = 32
	if depth > maxDepth {
		return
	}

	switch value := node.(type) {
	case map[string]any:
		// Objects are inspected everywhere, not only inside a "versions"
		// collection: that is what lets a bare top-level array of version
		// objects (or one wrapped in an unexpected key) still be understood.
		// False positives are impossible because addObject requires both a
		// version-like key AND a value that passes the version-string check.
		c.addObject(value)
		for key, child := range value {
			lowerKey := strings.ToLower(strings.TrimSpace(key))
			switch {
			case lowerKey == "versions" || lowerKey == "version_groups" || lowerKey == "versiongroups":
				c.harvest(child, true, depth+1)
			case inVersions:
				// Inside a version collection the document may be a map of groups
				// keyed by version line; recurse so their arrays are reached.
				c.harvest(child, true, depth+1)
			default:
				// Outside it only containers are interesting: this is what finds
				// the collection when the response nests it under "project" or
				// another wrapper object.
				c.harvest(child, false, depth+1)
			}
		}

	case []any:
		for _, child := range value {
			c.harvest(child, inVersions, depth+1)
		}

	case string:
		if inVersions {
			c.add(value, false, false)
		}

	case float64:
		// Some APIs emit versions as bare numbers, which makes them 1.21 rather
		// than "1.21".
		if inVersions {
			c.add(strconv.FormatFloat(value, 'f', -1, 64), false, false)
		}
	}
}

// addObject records the version described by a decoded JSON object, if it looks
// like one. Group maps ({"1.21": [...]}) deliberately do not qualify: their keys
// are version lines such as "1.7", which are not releases themselves.
func (c *paperVersionCollector) addObject(object map[string]any) {
	versionKeys := []string{"version", "version_string", "version_string_id", "id", "key", "name"}
	stableKeys := []string{"stable", "is_stable", "isstable", "stable_release", "isrelease"}

	var version string
	for _, key := range versionKeys {
		raw, ok := object[key]
		if !ok {
			continue
		}
		text, ok := raw.(string)
		if !ok || !pluginsLooksLikeVersionString(text) {
			continue
		}
		version = text
		break
	}
	if version == "" {
		return
	}

	stable, explicit := false, false
	for _, key := range stableKeys {
		raw, ok := object[key]
		if !ok {
			continue
		}
		if flag, ok := raw.(bool); ok {
			stable, explicit = flag, true
			break
		}
	}
	c.add(version, stable, explicit)
}

// add records one candidate version, merging duplicate sightings.
func (c *paperVersionCollector) add(version string, stable, explicit bool) {
	version = strings.TrimSpace(version)
	if !pluginsLooksLikeVersionString(version) {
		return
	}
	if index, ok := c.index[version]; ok {
		// An explicit flag from one sighting beats a guess from another.
		if explicit {
			c.entries[index].stable = stable
			c.entries[index].explicit = true
		}
		return
	}
	c.index[version] = len(c.entries)
	c.entries = append(c.entries, paperVersionEntry{version: version, stable: stable, explicit: explicit})
}

// versions resolves the collected entries into the public shape: stability is
// derived for versions without an explicit flag, the list is sorted newest first,
// and the newest entry is marked stable when nothing else was.
func (c *paperVersionCollector) versions() []PaperVersion {
	result := make([]PaperVersion, 0, len(c.entries))
	for _, entry := range c.entries {
		stable := entry.stable
		if !entry.explicit {
			stable = !paperVersionIsPrerelease(entry.version)
		}
		result = append(result, PaperVersion{Version: entry.version, Stable: stable})
	}

	sort.Slice(result, func(i, j int) bool {
		return paperCompareVersions(result[i].Version, result[j].Version) > 0
	})

	anyStable := false
	for _, version := range result {
		if version.Stable {
			anyStable = true
			break
		}
	}
	if len(result) > 0 && !anyStable {
		// The wizard needs a preselection; the newest version is the only
		// defensible default when every entry is a pre-release.
		result[0].Stable = true
	}
	return result
}

// pluginsLooksLikeVersionString reports whether value can be a Minecraft version
// rather than, say, a URL or a display name. The check is deliberately narrow: a
// version starts with a digit and contains only digits, letters and the
// punctuation real versions use ("1.21.11-pre5", "26.3-rc-3", "24w14potato").
func pluginsLooksLikeVersionString(value string) bool {
	if value == "" || len(value) > 40 {
		return false
	}
	if value[0] < '0' || value[0] > '9' {
		return false
	}
	for _, character := range value {
		switch {
		case character >= '0' && character <= '9':
		case character >= 'a' && character <= 'z':
		case character >= 'A' && character <= 'Z':
		case character == '.' || character == '-' || character == '_' || character == '+':
		default:
			return false
		}
	}
	return true
}

// paperVersionIsPrerelease reports whether version is a snapshot, pre-release or
// release candidate, recognised by the suffix after the first dash.
func paperVersionIsPrerelease(version string) bool {
	_, suffix, found := strings.Cut(version, "-")
	if !found {
		return false
	}
	suffix = strings.ToLower(suffix)
	for _, marker := range []string{"pre", "rc", "snapshot", "alpha", "beta", "dev", "experimental"} {
		if strings.HasPrefix(suffix, marker) {
			return true
		}
	}
	return false
}

// paperCompareVersions orders two version strings chronologically, returning a
// positive number when a is newer than b, a negative number when it is older and
// zero when they are the same version.
//
// Comparison is numeric per dot-separated segment, so "1.21" > "1.20.6" and
// "1.21.11" > "1.21.4" (a plain string comparison would put "1.21.4" first). That
// numeric reading also handles Paper's newer date-like scheme correctly, where
// "26.3" follows "1.21.11". A final release sorts ahead of its own pre-releases
// ("1.21.4" before "1.21.4-rc1").
//
// Versions that are numerically identical but written differently, such as
// "1.20" and "1.20.0", are finally ordered by their literal strings. That keeps
// the ordering total, so sorting a list is deterministic instead of depending on
// the order the API happened to return.
func paperCompareVersions(a, b string) int {
	if compared := pluginsCompareNumericSegments(paperReleaseBase(a), paperReleaseBase(b)); compared != 0 {
		return compared
	}

	aPre, bPre := paperPrereleaseSuffix(a), paperPrereleaseSuffix(b)
	switch {
	case aPre == bPre:
		// Same release line and same kind; fall through to the raw comparison.
	case aPre == "":
		return 1
	case bPre == "":
		return -1
	default:
		if compared := strings.Compare(aPre, bPre); compared != 0 {
			return compared
		}
	}
	return strings.Compare(a, b)
}

// paperReleaseBase returns the part of a version before its first dash, which is
// the portion compared numerically.
func paperReleaseBase(version string) string {
	base, _, _ := strings.Cut(version, "-")
	return base
}

// paperPrereleaseSuffix returns the part of a version after its first dash, or an
// empty string for a final release.
func paperPrereleaseSuffix(version string) string {
	_, suffix, found := strings.Cut(version, "-")
	if !found {
		return ""
	}
	return suffix
}

// pluginsCompareNumericSegments compares two dot-separated numeric version bases
// segment by segment, treating a missing segment as zero so "1.21" and "1.21.0"
// compare equal.
func pluginsCompareNumericSegments(a, b string) int {
	aSegments, bSegments := strings.Split(a, "."), strings.Split(b, ".")
	segments := len(aSegments)
	if len(bSegments) > segments {
		segments = len(bSegments)
	}
	for index := 0; index < segments; index++ {
		var aValue, bValue int
		if index < len(aSegments) {
			aValue = pluginsLeadingInt(aSegments[index])
		}
		if index < len(bSegments) {
			bValue = pluginsLeadingInt(bSegments[index])
		}
		switch {
		case aValue > bValue:
			return 1
		case aValue < bValue:
			return -1
		}
	}
	return 0
}

// pluginsLeadingInt converts the leading run of digits in value into an integer,
// returning zero when there is none. It is used instead of strconv.Atoi because
// version segments are allowed to carry a trailing letter.
func pluginsLeadingInt(value string) int {
	end := 0
	for end < len(value) && value[end] >= '0' && value[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	parsed, err := strconv.Atoi(value[:end])
	if err != nil {
		return 0
	}
	return parsed
}

// -----------------------------------------------------------------------------
// Modrinth v2
// -----------------------------------------------------------------------------

// PluginHit is one search result from Modrinth.
type PluginHit struct {
	ProjectID   string   // canonical Modrinth id, stable across renames
	Slug        string   // human-friendly id, usable in place of ProjectID
	Title       string   // display name
	Description string   // one-line summary
	Author      string   // primary author's username
	Downloads   int64    // lifetime download count, for sorting the browser
	IconURL     string   // icon, empty when the project has none
	Categories  []string // Modrinth category tags, e.g. "paper", "utility"
}

// PluginSearchOptions narrows a plugin search.
type PluginSearchOptions struct {
	// Query is free text; empty lists the most downloaded plugins.
	Query string
	// MCVersion restricts results to plugins published for this Minecraft
	// version, for example "1.21.4". Empty means no version restriction.
	MCVersion string
	// CoreType is the server core, "paper" or "purpur". For "purpur" both the
	// paper and purpur loader tags are accepted, because Purpur runs Paper
	// plugins. Any other value leaves results unrestricted by loader.
	CoreType string
	// Limit is the page size. Zero means the default of 10; values above 100 are
	// clamped to 100.
	Limit int
	// Offset skips that many results, for paging. Negative values are treated as
	// zero.
	Offset int
}

// PluginClient searches and installs plugins from Modrinth.
//
// The zero value is usable: an empty BaseURL means the official API and a nil
// HTTP client means a client with pluginsDefaultTimeout.
type PluginClient struct {
	// BaseURL is the Modrinth API root, for example https://api.modrinth.com/v2.
	// A mirror URL replaces the official host for every request. Empty means
	// modrinthBaseURL.
	BaseURL string
	// HTTP performs every request; see PaperVersionClient.HTTP for the timeout
	// guarantees.
	HTTP *http.Client
}

// NewPluginClient returns a client for the given Modrinth API base URL.
//
// An empty or whitespace-only mirrorURL selects the official API. A trailing
// slash is dropped so that path joining cannot produce "//search", and the
// resolved base is stored in BaseURL so the struct always describes where the
// client will actually send requests.
func NewPluginClient(mirrorURL string) *PluginClient {
	base := strings.TrimSpace(mirrorURL)
	base = strings.TrimRight(base, "/")
	if base == "" {
		base = modrinthBaseURL
	}
	return &PluginClient{
		BaseURL: base,
		HTTP:    &http.Client{Timeout: pluginsDefaultTimeout},
	}
}

// NewPluginClientWithBase builds a client for an explicit API base, falling back
// to the official host when the base is blank.
//
// It exists so the UI layer can pass a mirror base (including a mainland-China
// one) without this package importing core: infra takes plain strings, and the
// policy about *which* base to use stays in core. That is the one-way dependency
// rule applied to configuration.
func NewPluginClientWithBase(baseURL string) *PluginClient {
	return NewPluginClient(baseURL)
}

// NewPaperVersionClientWithBase builds a Fill v3 client for an explicit API base,
// falling back to the official host when the base is blank.
func NewPaperVersionClientWithBase(baseURL string) *PaperVersionClient {
	c := NewPaperVersionClient()
	if trimmed := strings.TrimSpace(baseURL); trimmed != "" {
		c.BaseURL = strings.TrimRight(trimmed, "/")
	}
	return c
}

// Search queries Modrinth for plugins.
//
// It GETs BaseURL + "/search" with the query, a JSON facets filter, a limit and
// an offset, and maps the hits into PluginHit values. The facets are the
// documented Modrinth mechanism and are sent as
//
//	[["project_type:plugin"],["versions:1.21.4"],["categories:paper"]]
//
// where each inner array is ANDed with the others and the elements of one inner
// array are ORed; that is what makes "paper OR purpur" a single group. The JSON is
// encoded with encoding/json and then passed through url.Values, so the brackets,
// quotes and colons are percent-encoded rather than sent raw.
//
// Missing optional fields (icon, downloads, categories) are tolerated and left at
// their zero values, so an unusual but valid hit does not fail the whole search.
func (c *PluginClient) Search(ctx context.Context, opts PluginSearchOptions) ([]PluginHit, error) {
	base, client := c.endpointBase(), pluginsHTTPClient(nil)
	if c != nil {
		client = pluginsHTTPClient(c.HTTP)
	}

	requestURL, err := pluginsJoinURL(base, "/search")
	if err != nil {
		return nil, fmt.Errorf("building the Modrinth search request: %w", err)
	}
	facets, err := pluginsBuildFacets(opts)
	if err != nil {
		return nil, fmt.Errorf("building the Modrinth search facets: %w", err)
	}

	// url.Values.Encode percent-encodes the facet JSON ("[" -> "%5B") and sorts
	// the keys, which is exactly what Modrinth expects.
	params := url.Values{}
	params.Set("query", strings.TrimSpace(opts.Query))
	params.Set("facets", facets)
	params.Set("limit", strconv.Itoa(pluginsSearchLimit(opts.Limit)))
	params.Set("offset", strconv.Itoa(pluginsSearchOffset(opts.Offset)))
	requestURL += "?" + params.Encode()

	var payload modrinthSearchResponse
	if err := pluginsGetJSON(ctx, client, requestURL, "application/json", &payload); err != nil {
		return nil, fmt.Errorf("searching Modrinth for plugins: %w (if you configured a mirror URL, check that it serves the Modrinth v2 API)", err)
	}

	hits := make([]PluginHit, 0, len(payload.Hits))
	for _, hit := range payload.Hits {
		hits = append(hits, PluginHit{
			ProjectID:   strings.TrimSpace(hit.ProjectID),
			Slug:        strings.TrimSpace(hit.Slug),
			Title:       strings.TrimSpace(hit.Title),
			Description: strings.TrimSpace(hit.Description),
			Author:      strings.TrimSpace(hit.Author),
			Downloads:   int64(hit.Downloads),
			IconURL:     strings.TrimSpace(hit.IconURL),
			Categories:  hit.Categories,
		})
	}
	return hits, nil
}

// DownloadResult describes an installed plugin jar.
type DownloadResult struct {
	Path      string // absolute or caller-relative path of the installed jar
	Bytes     int64  // size of the written file
	ProjectID string // canonical Modrinth project id
	VersionID string // Modrinth version id that was installed
	Filename  string // final file name inside the plugins directory
}

// DownloadLatest installs the newest compatible version of a plugin.
//
// The four network steps are: resolve the project to its canonical id, list its
// versions, pick the first version that matches mcVersion and the paper/purpur
// loader (Modrinth returns versions newest first, so "first" is "newest"), and
// download that version's primary file.
//
// The write is crash-safe and confined: the jar is streamed into a temporary file
// inside pluginsDir and renamed into place only once it is complete, so an
// interrupted download can never leave a truncated jar that the server would try
// to load and crash on. The file name is sanitised and the final path is checked
// to still be inside pluginsDir, so a hostile or misconfigured mirror cannot
// escape the directory. A response that turns out to be a web page, or an empty
// file, is an error rather than an installed plugin.
//
// When uid > 0 the plugins directory is handed to that uid/gid afterwards, because
// the itzg/minecraft-server container runs as 1000:1000 and would otherwise be
// unable to read or replace what mcbox wrote.
func (c *PluginClient) DownloadLatest(ctx context.Context, projectIDOrSlug, mcVersion, coreType, pluginsDir string, uid, gid int) (DownloadResult, error) {
	reference := strings.TrimSpace(projectIDOrSlug)
	if err := pluginsValidateProjectRef(reference); err != nil {
		return DownloadResult{}, err
	}
	directory := strings.TrimSpace(pluginsDir)
	if directory == "" {
		return DownloadResult{}, errors.New("installing a plugin: the plugins directory is empty")
	}

	base := c.endpointBase()
	client := pluginsHTTPClient(nil)
	if c != nil {
		client = pluginsHTTPClient(c.HTTP)
	}

	// Step 1: canonical project id. A mirror may answer with either field, so the
	// caller's reference is the last resort.
	projectID, err := c.resolveProjectID(ctx, client, base, reference)
	if err != nil {
		return DownloadResult{}, err
	}

	// Step 2: the newest compatible version.
	version, err := c.pickVersion(ctx, client, base, projectID, reference, mcVersion, coreType)
	if err != nil {
		return DownloadResult{}, err
	}

	// Step 3: the primary file.
	file, ok := pluginsPrimaryFile(version.Files)
	if !ok {
		return DownloadResult{}, fmt.Errorf("installing plugin %q: version %s lists no downloadable files (the project may have been archived)", reference, pluginsVersionLabel(version))
	}
	downloadURL, err := pluginsResolveDownloadURL(base, file.URL)
	if err != nil {
		return DownloadResult{}, fmt.Errorf("installing plugin %q: %w", reference, err)
	}

	// Step 4: write it into the plugins directory.
	fallbackName := pluginsSafeFilename(projectID+"-"+version.ID, "plugin")
	filename := pluginsSafeFilename(file.Filename, fallbackName)
	if _, err := EnsureDir(directory, 0o755); err != nil {
		return DownloadResult{}, fmt.Errorf("preparing the plugins directory: %w", err)
	}
	targetPath, err := pluginsConfineToDirectory(directory, filename)
	if err != nil {
		return DownloadResult{}, fmt.Errorf("installing plugin %q: %w", reference, err)
	}

	written, err := downloadPluginFile(ctx, client, downloadURL, directory, filename)
	if err != nil {
		return DownloadResult{}, fmt.Errorf("installing plugin %q: %w", reference, err)
	}

	if uid > 0 {
		if err := AlignOwnership(directory, uid, gid); err != nil {
			return DownloadResult{}, fmt.Errorf("plugin %q was installed at %s but its ownership could not be aligned to %d:%d, "+
				"so the server may be unable to load it: %w", reference, targetPath, uid, gid, err)
		}
	}

	return DownloadResult{
		Path:      targetPath,
		Bytes:     written,
		ProjectID: projectID,
		VersionID: version.ID,
		Filename:  filename,
	}, nil
}

// endpointBase returns the API root this client will talk to, falling back to the
// official API for a nil receiver or an empty BaseURL.
func (c *PluginClient) endpointBase() string {
	if c == nil {
		return modrinthBaseURL
	}
	if trimmed := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"); trimmed != "" {
		return trimmed
	}
	return modrinthBaseURL
}

// resolveProjectID turns a project id or slug into the canonical id.
func (c *PluginClient) resolveProjectID(ctx context.Context, client *http.Client, base, reference string) (string, error) {
	projectURL, err := pluginsJoinURL(base, "/project/"+reference)
	if err != nil {
		return "", fmt.Errorf("building the Modrinth project request: %w", err)
	}

	var payload struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	if err := pluginsGetJSON(ctx, client, projectURL, "application/json", &payload); err != nil {
		return "", fmt.Errorf("resolving plugin %q: %w", reference, err)
	}

	// A mirror that omits "id" is still usable: the reference we were given works
	// as an identifier in the next request either way.
	if id := strings.TrimSpace(payload.ID); id != "" {
		return id, nil
	}
	if slug := strings.TrimSpace(payload.Slug); slug != "" {
		return slug, nil
	}
	return reference, nil
}

// pickVersion lists a project's versions and returns the newest one compatible
// with mcVersion and the core type.
func (c *PluginClient) pickVersion(ctx context.Context, client *http.Client, base, projectID, reference, mcVersion, coreType string) (modrinthVersion, error) {
	versionsURL, err := pluginsJoinURL(base, "/project/"+projectID+"/version")
	if err != nil {
		return modrinthVersion{}, fmt.Errorf("building the Modrinth version request: %w", err)
	}

	var versions []modrinthVersion
	if err := pluginsGetJSON(ctx, client, versionsURL, "application/json", &versions); err != nil {
		return modrinthVersion{}, fmt.Errorf("listing the versions of plugin %q: %w", reference, err)
	}
	if len(versions) == 0 {
		return modrinthVersion{}, fmt.Errorf("plugin %q lists no published versions on Modrinth", reference)
	}

	wantedVersion := strings.TrimSpace(mcVersion)
	allowedLoaders := pluginsDownloadLoaders(coreType)
	// Modrinth documents its version list as newest first, so the first match is
	// the newest compatible version.
	for _, candidate := range versions {
		if wantedVersion != "" && !pluginsContainsFold(candidate.GameVersions, wantedVersion) {
			continue
		}
		if !pluginsMatchesAnyLoader(candidate.Loaders, allowedLoaders) {
			continue
		}
		return candidate, nil
	}

	versionHint := "any Minecraft version"
	if wantedVersion != "" {
		versionHint = "Minecraft " + wantedVersion
	}
	return modrinthVersion{}, fmt.Errorf("no compatible version of plugin %q found for %s on the %s loader: it publishes %d version(s), but none declares that combination "+
		"(choose a different Minecraft version, or install this plugin manually)", reference, versionHint, pluginsCoreDisplayName(coreType), len(versions))
}

// pluginsBuildFacets renders the Modrinth "facets" query value.
//
// The outer array ANDs its groups and each inner array ORs its members, so the
// loader group holding both "categories:paper" and "categories:purpur" means
// "paper or purpur" rather than "paper and purpur".
func pluginsBuildFacets(opts PluginSearchOptions) (string, error) {
	facets := make([][]string, 0, 3)
	facets = append(facets, []string{"project_type:plugin"})

	if version := strings.TrimSpace(opts.MCVersion); version != "" {
		facets = append(facets, []string{"versions:" + version})
	}
	if loaders := pluginsSearchLoaders(opts.CoreType); len(loaders) > 0 {
		group := make([]string, 0, len(loaders))
		for _, loader := range loaders {
			group = append(group, "categories:"+loader)
		}
		facets = append(facets, group)
	}

	encoded, err := json.Marshal(facets)
	if err != nil {
		return "", fmt.Errorf("encoding the facet list %v: %w", facets, err)
	}
	return string(encoded), nil
}

// pluginsSearchLoaders returns the Modrinth loader tags a search should restrict
// to, or nil for no restriction.
//
// Only the two supported cores narrow a search. "purpur" asks for paper and purpur
// together because Purpur is a Paper fork and runs Paper plugins; anything else
// (an unknown or a non-plugin core) leaves the loader open so the browser still
// shows results instead of an empty list.
func pluginsSearchLoaders(coreType string) []string {
	switch strings.ToLower(strings.TrimSpace(coreType)) {
	case "paper":
		return []string{"paper"}
	case "purpur":
		return []string{"paper", "purpur"}
	default:
		return nil
	}
}

// pluginsDownloadLoaders returns the loader tags a version must carry to be
// installable on the given core.
func pluginsDownloadLoaders(coreType string) []string {
	switch strings.ToLower(strings.TrimSpace(coreType)) {
	case "paper":
		return []string{"paper"}
	case "purpur", "":
		// Empty means "paper-compatible by default"; purpur also runs paper
		// plugins, so both tags are acceptable.
		return []string{"paper", "purpur"}
	default:
		// Another Paper fork (folia and friends) still loads paper plugins.
		return []string{"paper"}
	}
}

// pluginsCoreDisplayName names the core for error messages.
func pluginsCoreDisplayName(coreType string) string {
	if trimmed := strings.ToLower(strings.TrimSpace(coreType)); trimmed != "" {
		return trimmed
	}
	return "paper"
}

// pluginsSearchLimit applies the documented default and clamp.
func pluginsSearchLimit(limit int) int {
	if limit <= 0 {
		return pluginSearchDefaultLimit
	}
	if limit > pluginSearchMaxLimit {
		return pluginSearchMaxLimit
	}
	return limit
}

// pluginsSearchOffset keeps paging arithmetic from going negative.
func pluginsSearchOffset(offset int) int {
	if offset < 0 {
		return 0
	}
	return offset
}

// pluginsValidateProjectRef rejects references that are not a Modrinth id or slug.
// Blocks path traversal in the project endpoint before the reference is ever put
// into a URL.
func pluginsValidateProjectRef(reference string) error {
	if reference == "" {
		return errors.New("installing a plugin: the project id or slug is empty")
	}
	if len(reference) > 128 {
		return fmt.Errorf("installing a plugin: the project id or slug %q is implausibly long", reference)
	}
	if strings.ContainsAny(reference, `/\?#`) {
		return fmt.Errorf("installing a plugin: %q is not a Modrinth project id or slug (it must not contain path separators, '?' or '#')", reference)
	}
	if strings.Contains(reference, "..") {
		return fmt.Errorf("installing a plugin: %q is not a Modrinth project id or slug (it must not contain '..')", reference)
	}
	if strings.ContainsAny(reference, " \t\r\n") {
		return fmt.Errorf("installing a plugin: %q is not a Modrinth project id or slug (it must not contain whitespace)", reference)
	}
	return nil
}

// modrinthSearchResponse is the documented Modrinth /search envelope. Only the
// fields mcbox uses are declared; unknown ones are ignored.
type modrinthSearchResponse struct {
	Hits []modrinthSearchHit `json:"hits"`
}

// modrinthSearchHit is one entry of the "hits" array.
type modrinthSearchHit struct {
	ProjectID   string           `json:"project_id"`
	Slug        string           `json:"slug"`
	Title       string           `json:"title"`
	Description string           `json:"description"`
	Author      string           `json:"author"`
	Downloads   pluginsFlexInt64 `json:"downloads"`
	IconURL     string           `json:"icon_url"`
	Categories  []string         `json:"categories"`
}

// modrinthVersion is one entry of a project's version list.
type modrinthVersion struct {
	ID            string         `json:"id"`
	ProjectID     string         `json:"project_id"`
	Name          string         `json:"name"`
	VersionNumber string         `json:"version_number"`
	GameVersions  []string       `json:"game_versions"`
	Loaders       []string       `json:"loaders"`
	Files         []modrinthFile `json:"files"`
}

// modrinthFile is one downloadable artefact of a version.
type modrinthFile struct {
	URL      string `json:"url"`
	Filename string `json:"filename"`
	Primary  bool   `json:"primary"`
	Size     int64  `json:"size"`
}

// pluginsPrimaryFile returns the version's primary file, or its first file when no
// file is flagged primary.
func pluginsPrimaryFile(files []modrinthFile) (modrinthFile, bool) {
	for _, file := range files {
		if file.Primary && strings.TrimSpace(file.URL) != "" {
			return file, true
		}
	}
	for _, file := range files {
		if strings.TrimSpace(file.URL) != "" {
			return file, true
		}
	}
	return modrinthFile{}, false
}

// pluginsVersionLabel names a version for error messages, preferring the
// human-readable version number.
func pluginsVersionLabel(version modrinthVersion) string {
	if number := strings.TrimSpace(version.VersionNumber); number != "" {
		return number
	}
	if name := strings.TrimSpace(version.Name); name != "" {
		return name
	}
	if id := strings.TrimSpace(version.ID); id != "" {
		return id
	}
	return "(unnamed)"
}

// pluginsFlexInt64 decodes a JSON count that may arrive as a number or as a
// quoted string.
//
// A malformed count is deliberately not an error: the download tally is cosmetic
// in the plugin browser, and failing an entire search because one mirror formatted
// one integer differently would be a worse trade. It decodes as zero instead.
type pluginsFlexInt64 int64

// UnmarshalJSON implements json.Unmarshaler.
func (count *pluginsFlexInt64) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*count = 0
		return nil
	}
	trimmed = strings.Trim(trimmed, `"`)
	if trimmed == "" {
		*count = 0
		return nil
	}
	if parsed, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		*count = pluginsFlexInt64(parsed)
		return nil
	}
	if parsed, err := strconv.ParseFloat(trimmed, 64); err == nil {
		*count = pluginsFlexInt64(int64(parsed))
		return nil
	}
	*count = 0
	return nil
}

// -----------------------------------------------------------------------------
// Downloading a jar
// -----------------------------------------------------------------------------

// downloadPluginFile streams rawURL into directory under filename, replacing any
// existing file of that name.
//
// The file is written to a temporary name in the same directory and renamed into
// place only after a complete, non-empty, non-HTML body was received, so an
// interrupted download never leaves a half jar that the server would try to load.
func downloadPluginFile(ctx context.Context, client *http.Client, rawURL, directory, filename string) (int64, error) {
	response, err := pluginsDo(ctx, client, rawURL, "")
	if err != nil {
		return 0, err
	}
	defer func() {
		// The body has been fully consumed or abandoned at this point; a close
		// error cannot change the outcome.
		_ = response.Body.Close()
	}()

	if response.StatusCode < 200 || response.StatusCode > 299 {
		snippet, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		return 0, fmt.Errorf("downloading the plugin from %s returned HTTP %d %s: %s (the mirror may be broken or require credentials)", rawURL, response.StatusCode, http.StatusText(response.StatusCode), pluginsBodySnippet(snippet))
	}

	// A CDN or mirror answering with a page is the classic quiet failure: it must
	// not be installed as a jar.
	if contentType := response.Header.Get("Content-Type"); pluginsIsHTMLContentType(contentType) {
		return 0, fmt.Errorf("the mirror returned a web page instead of the plugin jar: %s answered with Content-Type %q (check the mirror URL, it is probably an error or login page)", rawURL, contentType)
	}
	if response.ContentLength == 0 {
		return 0, fmt.Errorf("the mirror returned an empty file (0 bytes) for %s instead of a plugin jar", rawURL)
	}

	prefix, err := pluginsPeek(response.Body)
	if err != nil {
		return 0, fmt.Errorf("reading the download from %s: %w", rawURL, err)
	}
	if len(prefix) == 0 {
		return 0, fmt.Errorf("the mirror returned an empty file (0 bytes) for %s instead of a plugin jar", rawURL)
	}
	if pluginsLooksLikeHTML(prefix) {
		return 0, fmt.Errorf("the mirror returned a web page instead of the plugin jar: %s starts with %q (check the mirror URL)", rawURL, pluginsBodySnippet(prefix))
	}

	return pluginsWriteStream(directory, filename, rawURL, prefix, response.Body)
}

// pluginsWriteStream writes prefix plus everything left in rest into
// directory/filename via a temporary file and an atomic rename.
//
// It returns the number of bytes written and removes the temporary file on every
// failure path, so a failed install leaves the plugins directory as it found it.
func pluginsWriteStream(directory, filename, sourceURL string, prefix []byte, rest io.Reader) (int64, error) {
	temporary, err := os.CreateTemp(directory, ".mcbox-plugin-*.tmp")
	if err != nil {
		return 0, fmt.Errorf("creating a temporary file in %s: %w (check that the directory is writable)", directory, err)
	}
	temporaryPath := temporary.Name()
	keepTemp := true
	defer func() {
		if keepTemp {
			_ = temporary.Close()
			_ = os.Remove(temporaryPath)
		}
	}()

	written, err := temporary.Write(prefix)
	if err != nil {
		return 0, fmt.Errorf("writing the download from %s: %w", sourceURL, err)
	}
	total := int64(written)

	copied, err := io.Copy(temporary, io.LimitReader(rest, pluginsMaxJarBytes+1))
	if err != nil {
		return 0, fmt.Errorf("writing the download from %s: %w", sourceURL, err)
	}
	total += copied
	if total > pluginsMaxJarBytes {
		return 0, fmt.Errorf("the download from %s exceeds the %d byte limit for a plugin jar", sourceURL, int64(pluginsMaxJarBytes))
	}
	if total == 0 {
		return 0, fmt.Errorf("the mirror returned an empty file (0 bytes) for %s instead of a plugin jar", sourceURL)
	}

	// Flush before the rename: a power cut between rename and writeback would
	// otherwise leave an installed but empty file.
	if err := temporary.Sync(); err != nil {
		return 0, fmt.Errorf("flushing the download to %s: %w", temporaryPath, err)
	}
	if err := temporary.Close(); err != nil {
		return 0, fmt.Errorf("closing the download at %s: %w", temporaryPath, err)
	}

	targetPath := filepath.Join(directory, filename)
	if err := os.Rename(temporaryPath, targetPath); err != nil {
		return 0, fmt.Errorf("moving the download into place at %s: %w", targetPath, err)
	}
	keepTemp = false
	return total, nil
}

// pluginsPeek reads up to 512 leading bytes without consuming them from the
// caller's point of view: the bytes come back so they can be written first.
func pluginsPeek(reader io.Reader) ([]byte, error) {
	buffer := make([]byte, 512)
	n, err := io.ReadFull(reader, buffer)
	switch {
	case err == nil:
		return buffer[:n], nil
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		// A short body is fine here; the caller checks the length.
		return buffer[:n], nil
	default:
		return nil, err
	}
}

// pluginsLooksLikeHTML reports whether the first bytes of a download are an HTML
// or XML document. A jar is a zip archive and always begins with "PK", so any
// document start marker means the server answered with a page.
func pluginsLooksLikeHTML(prefix []byte) bool {
	sample := strings.ToLower(strings.TrimSpace(string(prefix)))
	for _, marker := range []string{"<!doctype html", "<html", "<head", "<body", "<?xml", "<error"} {
		if strings.HasPrefix(sample, marker) {
			return true
		}
	}
	return false
}

// pluginsIsHTMLContentType reports whether a Content-Type header announces a web
// page. The media type is compared without its parameters.
func pluginsIsHTMLContentType(contentType string) bool {
	mediaType := strings.ToLower(strings.TrimSpace(contentType))
	if index := strings.Index(mediaType, ";"); index >= 0 {
		mediaType = strings.TrimSpace(mediaType[:index])
	}
	switch mediaType {
	case "text/html", "application/xhtml+xml":
		return true
	default:
		return false
	}
}

// pluginsSafeFilename reduces a name supplied by an API or mirror to a single safe
// path component.
//
// Path separators and any ".." sequence are removed, so "../../evil.jar" becomes
// "evil.jar" and a Windows-style "..\\..\\evil.jar" is treated identically on every
// platform. An empty result falls back to fallbackName, and a ".jar" suffix is
// added when missing so that the server actually loads what it was given.
func pluginsSafeFilename(rawName, fallbackName string) string {
	name := strings.TrimSpace(rawName)
	// Normalise Windows separators first: filepath.Base would not treat "a\b" as
	// a path on Linux, so a mirror could smuggle a separator through there.
	name = strings.ReplaceAll(name, `\`, "/")
	if index := strings.LastIndex(name, "/"); index >= 0 {
		name = name[index+1:]
	}
	name = strings.ReplaceAll(name, "..", "")
	name = strings.TrimSpace(name)
	name = strings.TrimLeft(name, ".")
	name = strings.TrimSpace(name)

	if name == "" {
		name = strings.TrimSpace(fallbackName)
		if name == "" {
			name = "plugin"
		}
	}
	if !strings.HasSuffix(strings.ToLower(name), ".jar") {
		name += ".jar"
	}
	return name
}

// pluginsConfineToDirectory joins filename onto directory and proves the result is
// still inside it.
//
// pluginsSafeFilename already strips the traversal attempts; this is the second,
// independent guard that turns a mistake in that function into an error instead of
// a write outside the plugins directory.
func pluginsConfineToDirectory(directory, filename string) (string, error) {
	targetPath := filepath.Join(directory, filename)
	relative, err := filepath.Rel(filepath.Clean(directory), filepath.Clean(targetPath))
	if err != nil {
		return "", fmt.Errorf("computing the destination of %q inside %s: %w", filename, directory, err)
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", fmt.Errorf("refusing to write %q outside the plugins directory %s", filename, directory)
	}
	return targetPath, nil
}

// pluginsResolveDownloadURL turns a version file URL into an absolute URL.
//
// Modrinth returns absolute CDN URLs, which are used unchanged so that the CDN is
// contacted directly rather than through the API host. A mirror that returns a
// relative path ("/files/x.jar") is resolved against the configured base, which
// keeps self-hosted mirrors working.
func pluginsResolveDownloadURL(base, fileURL string) (string, error) {
	trimmed := strings.TrimSpace(fileURL)
	if trimmed == "" {
		return "", errors.New("the version does not reference a downloadable file")
	}
	reference, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parsing the download URL %q: %w", trimmed, err)
	}
	if reference.IsAbs() && reference.Host != "" {
		return reference.String(), nil
	}

	baseURL, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parsing the API base URL %q: %w", base, err)
	}
	return baseURL.ResolveReference(reference).String(), nil
}

// -----------------------------------------------------------------------------
// Shared HTTP helpers
// -----------------------------------------------------------------------------

// pluginsHTTPClient returns a client that is guaranteed to time out.
//
// A nil client is replaced by one with pluginsDefaultTimeout, and a client whose
// Timeout is zero or negative is copied and given that default. This is the single
// place that enforces "no request can hang for ever", so a caller cannot
// accidentally reintroduce an unbounded wizard by passing a bare &http.Client{}.
func pluginsHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		return &http.Client{Timeout: pluginsDefaultTimeout}
	}
	if client.Timeout <= 0 {
		clone := *client
		clone.Timeout = pluginsDefaultTimeout
		return &clone
	}
	return client
}

// pluginsDo issues one GET with the mcbox User-Agent.
//
// accept may be empty to leave the Accept header unset, which is what a jar
// download wants.
func pluginsDo(ctx context.Context, client *http.Client, rawURL, accept string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("building a request for %s: %w", rawURL, err)
	}
	request.Header.Set("User-Agent", pluginsUserAgent)
	if accept != "" {
		request.Header.Set("Accept", accept)
	}

	response, err := pluginsHTTPClient(client).Do(request)
	if err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, fmt.Errorf("requesting %s: %w", rawURL, contextErr)
		}
		return nil, fmt.Errorf("requesting %s: %w (check the network connection, or point mcbox at a mirror)", rawURL, err)
	}
	return response, nil
}

// pluginsGetJSON performs a GET and decodes the JSON body into destination.
//
// Every failure names the endpoint and quotes the start of the body, because "the
// mirror is misconfigured" is only actionable if the user can see what came back.
// The body size is capped so that a misbehaving host cannot exhaust memory.
func pluginsGetJSON(ctx context.Context, client *http.Client, rawURL, accept string, destination any) error {
	response, err := pluginsDo(ctx, client, rawURL, accept)
	if err != nil {
		return err
	}
	defer func() {
		_ = response.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(response.Body, pluginsMaxJSONBytes+1))
	if err != nil {
		return fmt.Errorf("reading the response from %s: %w", rawURL, err)
	}
	if int64(len(body)) > pluginsMaxJSONBytes {
		return fmt.Errorf("the response from %s exceeds the %d byte limit for a JSON API response", rawURL, int64(pluginsMaxJSONBytes))
	}

	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("requesting %s returned HTTP %d %s: %s (the API may be down or rate limiting; retry later or configure a mirror)",
			rawURL, response.StatusCode, http.StatusText(response.StatusCode), pluginsBodySnippet(body))
	}
	if err := json.Unmarshal(body, destination); err != nil {
		return fmt.Errorf("decoding the JSON response from %s: %w (got: %s)", rawURL, err, pluginsBodySnippet(body))
	}
	return nil
}

// pluginsJoinURL appends an absolute path to an API base URL.
//
// The base is required to be absolute so that a mistyped mirror fails immediately
// with a clear message instead of producing a relative request. Only the path is
// appended: a base with a sub-path (https://mirror.example.com/modrinth/v2) keeps
// it, which is what makes mirror proxies work.
func pluginsJoinURL(base, path string) (string, error) {
	trimmed := strings.TrimSpace(base)
	if trimmed == "" {
		return "", errors.New("the API base URL is empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parsing the API base URL %q: %w", trimmed, err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("the API base URL %q must be absolute (start with http:// or https://)", trimmed)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + path
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

// pluginsContainsFold reports whether list contains want, ignoring case.
func pluginsContainsFold(list []string, want string) bool {
	for _, value := range list {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}

// pluginsMatchesAnyLoader reports whether a version declares any acceptable
// loader.
func pluginsMatchesAnyLoader(loaders, allowed []string) bool {
	for _, allowedLoader := range allowed {
		if pluginsContainsFold(loaders, allowedLoader) {
			return true
		}
	}
	return false
}

// pluginsBodySnippet renders the start of a response body for an error message.
func pluginsBodySnippet(body []byte) string {
	text := strings.Join(strings.Fields(string(body)), " ")
	if text == "" {
		return "(empty body)"
	}
	const limit = 160
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "..."
}

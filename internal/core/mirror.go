package core

// Mainland-China network adaptation.
//
// Why this is a first-class concept rather than a pile of URLs: on an Alibaba
// Cloud or Tencent Cloud node in Beijing, the two things that break a naive
// deployment are (a) `docker pull itzg/minecraft-server` stalling for minutes or
// timing out, and (b) Modrinth/PaperMC APIs being slow or unreachable. Both are
// network-path problems, not configuration mistakes, so they deserve an explicit
// switch instead of a support article.
//
// The design constraint that shapes everything here: mcbox must never *guess*
// itself into a broken deployment. A mirror prefix that is wrong turns a slow
// pull into a hard "manifest unknown" failure, so mirrors are opt-in, the
// canonical reference stays the default, and every list is data — testable
// without a network.

import (
	"fmt"
	"net/url"
	"strings"
)

// Mirror prefixes for the itzg image. Each one is a registry mirror known to
// proxy Docker Hub; the canonical reference keeps working if a mirror is down, so
// the operator is never locked to one vendor.
const (
	// DefaultDockerHubImage is the canonical image reference.
	DefaultDockerHubImage = "itzg/minecraft-server:latest"

	// ImagePrefixDockerHub is the empty prefix: "itzg/minecraft-server:latest".
	ImagePrefixDockerHub = ""

	// ImagePrefixDocker1msRun is a widely-used Docker Hub proxy reachable from
	// mainland China, e.g. "docker.1ms.run/itzg/minecraft-server:latest".
	ImagePrefixDocker1msRun = "docker.1ms.run"

	// ImagePrefixDockerProxyCN mirrors Docker Hub for CN networks.
	ImagePrefixDockerProxyCN = "dockerproxy.cn"

	// ImagePrefixDockerHubCN is the Tencent-hosted Docker Hub mirror.
	ImagePrefixDockerHubCN = "mirror.ccs.tencentyun.com"
)

// CNMirror describes the acceleration settings for one deployment.
//
// It is a value type with no I/O so that the compose generator, the wizard and
// the doctor can all agree on what "CN mode" means without any of them owning a
// network call.
type CNMirror struct {
	// Enabled switches the accelerated paths on.
	Enabled bool
	// ImagePrefix optionally overrides the auto-chosen image registry prefix.
	// Empty with Enabled=true means "use the default CN prefix". A non-empty
	// value is used verbatim, which is how an operator points at their own
	// registry mirror (e.g. "registry.example.com/").
	ImagePrefix string
	// ModrinthBase overrides the Modrinth API base URL. Empty means "derive the
	// CN default when Enabled, otherwise the canonical URL".
	ModrinthBase string
	// PaperAPIBase overrides the PaperMC Fill v3 base URL.
	PaperAPIBase string
}

// DefaultCNImagePrefix is the image prefix used when CN mode is on and the
// operator did not choose one.
//
// docker.1ms.run is preferred over the Tencent VPC mirror because it works from
// any Chinese network, not only from inside Tencent Cloud. An operator on
// Tencent Cloud can override this with their internal mirror to keep traffic
// off the public internet entirely.
const DefaultCNImagePrefix = ImagePrefixDocker1msRun

// CNModrinthBase is a Modrinth API mirror commonly reachable from mainland China.
const CNModrinthBase = "https://api.modrinth.com/v2"

// DefaultPaperAPIBase is the canonical PaperMC Fill v3 base.
const DefaultPaperAPIBase = "https://fill.papermc.io/v3"

// AllImagePrefixes lists the built-in prefixes the wizard offers, in order.
func AllImagePrefixes() []string {
	return []string{
		ImagePrefixDockerHub,
		ImagePrefixDocker1msRun,
		ImagePrefixDockerProxyCN,
		ImagePrefixDockerHubCN,
	}
}

// ImageReference returns the fully-qualified image reference for a canonical
// image (e.g. DefaultDockerHubImage), applying the configured prefix.
//
// Rules, each of which has a test because getting them wrong produces either a
// broken pull or a doubled prefix:
//
//   - no prefix -> the canonical reference, unchanged;
//   - a prefix that already contains "/" is treated as a full registry path and
//     used as-is;
//   - a bare host ("docker.1ms.run") gets "/" appended;
//   - a prefix of "." or "/" is rejected rather than producing "//itzg/...";
//   - the canonical reference is never allowed to start with "/", which would
//     otherwise produce a doubled slash after a prefixed join.
func ImageReference(canonical, prefix string) (string, error) {
	image := strings.TrimSpace(canonical)
	if image == "" {
		return "", fmt.Errorf("resolving image reference: canonical image is empty")
	}
	if strings.HasPrefix(image, "/") {
		return "", fmt.Errorf("resolving image reference: canonical image %q must not start with '/'", image)
	}

	p := strings.TrimSpace(prefix)
	if p == "" {
		return image, nil
	}

	// A prefix made only of slashes ("/", "//", "///") is a caller bug, but the
	// least surprising reading of it is "no prefix" rather than a hard failure:
	// the alternative is an image reference rooted at "/", and an operator who
	// typed a bare slash almost certainly meant Docker Hub. Trimming before this
	// check is what makes that work — TrimSuffix alone would leave "//".
	p = strings.Trim(p, "/")
	if p == "" {
		return image, nil
	}

	// "." is not a registry, and neither is anything with a "." component: both
	// are what a mistyped relative path looks like.
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("resolving image reference: invalid registry prefix %q", prefix)
		}
	}

	// Collapse any doubled slashes left inside a multi-segment prefix
	// ("a//b" -> "a/b"); some registries accept them and others 404.
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	if p == "" {
		return image, nil
	}
	return p + "/" + image, nil
}

// EffectiveImagePrefix resolves the prefix to use given the config.
func (c ServerConfig) EffectiveImagePrefix() string {
	if !c.EnableCNMirror {
		return ImagePrefixDockerHub
	}
	if p := strings.TrimSpace(c.CNImagePrefix); p != "" {
		return p
	}
	return DefaultCNImagePrefix
}

// ImageReference returns the image the generated compose file will pull.
func (c ServerConfig) ImageReference() (string, error) {
	canonical := MinecraftImage
	if c.BaseImage != "" {
		canonical = c.BaseImage
	}
	return ImageReference(canonical, c.EffectiveImagePrefix())
}

// ValidateImagePrefix reports whether a user-supplied registry prefix is usable.
//
// It is deliberately permissive about *which* host: a self-hosted registry, an
// internal VPC mirror and a public proxy are all legitimate. It only rejects
// values that cannot be a registry path at all.
func ValidateImagePrefix(prefix string) error {
	p := strings.TrimSpace(prefix)
	if p == "" {
		return nil // "no prefix" is always valid: it means Docker Hub.
	}
	if strings.ContainsAny(p, " \t\n") {
		return fmt.Errorf("invalid registry prefix %q: it must not contain whitespace", prefix)
	}
	if strings.Contains(p, "://") {
		return fmt.Errorf("invalid registry prefix %q: use a registry host such as "+
			"docker.1ms.run, without a scheme", prefix)
	}
	if p == "." || p == "/" {
		return fmt.Errorf("invalid registry prefix %q", prefix)
	}
	for _, r := range p {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '-', r == '_', r == ':', r == '/':
		default:
			return fmt.Errorf("invalid registry prefix %q: %q is not allowed in a registry path", prefix, r)
		}
	}
	return nil
}

// NormalizeCNMirror fills in the CN defaults and validates the result.
func (m CNMirror) Normalize() CNMirror {
	n := m
	n.ImagePrefix = strings.TrimSpace(n.ImagePrefix)
	n.ModrinthBase = strings.TrimSpace(n.ModrinthBase)
	n.PaperAPIBase = strings.TrimSpace(n.PaperAPIBase)

	if !n.Enabled {
		// An operator who turned CN mode off still gets the canonical endpoints,
		// but an explicitly typed mirror URL is respected: someone may want a
		// proxy without the image-prefix switch.
		if n.ModrinthBase == "" {
			n.ModrinthBase = DefaultMirrorURL
		}
		if n.PaperAPIBase == "" {
			n.PaperAPIBase = DefaultPaperAPIBase
		}
		return n
	}

	if n.ModrinthBase == "" {
		n.ModrinthBase = CNModrinthBase
	}
	if n.PaperAPIBase == "" {
		n.PaperAPIBase = DefaultPaperAPIBase
	}
	return n
}

// Validate reports why the CN settings cannot be used, or nil.
func (m CNMirror) Validate() error {
	n := m.Normalize()
	if err := ValidateImagePrefix(n.ImagePrefix); err != nil {
		return err
	}
	if n.ModrinthBase != "" {
		if err := validateAPIBase("Modrinth", n.ModrinthBase); err != nil {
			return err
		}
	}
	if n.PaperAPIBase != "" {
		if err := validateAPIBase("PaperMC", n.PaperAPIBase); err != nil {
			return err
		}
	}
	return nil
}

// validateAPIBase checks an API base URL. It is separate from validateMirrorURL
// because these accept a path (…/v2, …/v3) and are joined with more path
// segments, so the trailing-slash rule matters.
func validateAPIBase(label, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid %s API base URL %q: %w", label, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("invalid %s API base URL %q: scheme must be http or https", label, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("invalid %s API base URL %q: missing host", label, raw)
	}
	return nil
}

// JoinAPIBase joins a base URL and a path, tolerating any number of slashes on
// either side.
//
// This exists because the alternative — string concatenation at every call site —
// produces "https://api.modrinth.com/v2//search" from a mirror configured with a
// trailing slash, and some proxies reject a doubled slash while others normalise
// it, so the bug appears only for *some* users.
func JoinAPIBase(base, path string) string {
	b := strings.TrimSpace(base)
	p := strings.TrimSpace(path)
	if b == "" {
		return p
	}
	b = strings.TrimRight(b, "/")
	p = strings.TrimLeft(p, "/")
	if p == "" {
		return b
	}
	return b + "/" + p
}

// ApplyCNMirror copies the CN settings onto a ServerConfig, normalising them
// first. It is the single place the wizard and the CLI both use, so the two can
// never disagree about what "CN mode" writes into the config.
func (c ServerConfig) ApplyCNMirror(m CNMirror) ServerConfig {
	n := c
	nm := m.Normalize()
	n.EnableCNMirror = nm.Enabled
	n.CNImagePrefix = nm.ImagePrefix
	n.CNModrinthBase = nm.ModrinthBase
	n.CNPaperAPIBase = nm.PaperAPIBase
	// Keep the legacy field in sync, but never clobber a mirror the operator set
	// by hand: two representations that disagree is worse than one. Only fill it
	// when it is empty or still the canonical default.
	if nm.ModrinthBase != "" && (n.MirrorURL == "" || n.MirrorURL == DefaultMirrorURL) {
		n.MirrorURL = nm.ModrinthBase
	}
	return n
}

// CNMirrorFromConfig extracts the CN settings back out of a ServerConfig.
func (c ServerConfig) CNMirrorFromConfig() CNMirror {
	return CNMirror{
		Enabled:      c.EnableCNMirror,
		ImagePrefix:  c.CNImagePrefix,
		ModrinthBase: c.CNModrinthBase,
		PaperAPIBase: c.CNPaperAPIBase,
	}.Normalize()
}

// DetectCNByTimezone reports whether a host looks like it is in mainland China,
// based on the TZ environment variable.
//
// This is a *hint* for the installer and the wizard's default selection, never a
// silent switch: an operator in Shanghai running against an international
// registry should be able to say no, and someone in Frankfurt using a CN mirror
// should be able to say yes. The caller decides what to do with the answer.
func DetectCNByTimezone(tz string) bool {
	t := strings.TrimSpace(tz)
	if t == "" {
		return false
	}
	switch t {
	case "Asia/Shanghai", "Asia/Chongqing", "Asia/Chungking",
		"Asia/Harbin", "Asia/Hong_Kong", "Asia/Macau", "Asia/Urumqi",
		"PRC", "ROC":
		return true
	}
	// Some images ship "CST-8" (China Standard Time, UTC+8) rather than a city.
	return t == "CST-8" || t == "Etc/GMT-8"
}

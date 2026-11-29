package core

import (
	"strings"
	"testing"
)

// TestImageReference covers the join rules. Each case is a way the naive
// string concatenation produces a broken image reference that docker reports as
// "manifest unknown" rather than as a configuration error.
func TestImageReference(t *testing.T) {
	tests := []struct {
		name      string
		canonical string
		prefix    string
		want      string
		wantErr   bool
	}{
		{"no prefix keeps canonical", "itzg/minecraft-server:latest", "", "itzg/minecraft-server:latest", false},
		{"bare host gets a slash", "itzg/minecraft-server:latest", "docker.1ms.run", "docker.1ms.run/itzg/minecraft-server:latest", false},
		{"prefix with trailing slash", "itzg/minecraft-server:latest", "docker.1ms.run/", "docker.1ms.run/itzg/minecraft-server:latest", false},
		{"prefix with a path is kept", "itzg/minecraft-server:latest", "registry.example.com/mirror/", "registry.example.com/mirror/itzg/minecraft-server:latest", false},
		{"prefix with a port", "itzg/minecraft-server:latest", "registry.example.com:5000", "registry.example.com:5000/itzg/minecraft-server:latest", false},
		{"whitespace is trimmed", "itzg/minecraft-server:latest", "  docker.1ms.run  ", "docker.1ms.run/itzg/minecraft-server:latest", false},
		{"empty canonical", "", "docker.1ms.run", "", true},
		{"canonical with leading slash", "/itzg/minecraft-server:latest", "docker.1ms.run", "", true},
		{"dot prefix", "itzg/minecraft-server:latest", ".", "", true},
		{"bare slash prefix is treated as no prefix", "itzg/minecraft-server:latest", "/", "itzg/minecraft-server:latest", false},
		{"only slashes is treated as no prefix", "itzg/minecraft-server:latest", "///", "itzg/minecraft-server:latest", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ImageReference(tc.canonical, tc.prefix)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ImageReference(%q, %q) = %q, want an error", tc.canonical, tc.prefix, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ImageReference(%q, %q) error: %v", tc.canonical, tc.prefix, err)
			}
			if got != tc.want {
				t.Errorf("ImageReference(%q, %q) = %q, want %q", tc.canonical, tc.prefix, got, tc.want)
			}
		})
	}
}

// TestImageReferenceNoDoubleSlash is the property the join must never break: a
// doubled slash produces a reference that some registries normalise and others
// reject, so the same config works for one user and fails for another.
func TestImageReferenceNoDoubleSlash(t *testing.T) {
	canonical := "itzg/minecraft-server:latest"
	cases := []string{
		"", "/", "//", "///", ".", "docker.1ms.run", "docker.1ms.run/",
		"docker.1ms.run//", "  docker.1ms.run/  ", "a/b/c",
	}
	for _, prefix := range cases {
		got, err := ImageReference(canonical, prefix)
		if err != nil {
			continue // rejected outright, which is also acceptable
		}
		if strings.Contains(got, "//") {
			t.Errorf("ImageReference(%q) = %q contains a doubled slash", prefix, got)
		}
		if !strings.HasSuffix(got, canonical) {
			t.Errorf("ImageReference(%q) = %q does not end with the canonical reference", prefix, got)
		}
	}
}

// TestEffectiveImagePrefix covers the toggle semantics.
func TestEffectiveImagePrefix(t *testing.T) {
	tests := []struct {
		name string
		cfg  ServerConfig
		want string
	}{
		{"CN off uses Docker Hub", ServerConfig{}, ImagePrefixDockerHub},
		{"CN on uses the default CN prefix", ServerConfig{EnableCNMirror: true}, DefaultCNImagePrefix},
		{"explicit prefix wins when CN is on", ServerConfig{EnableCNMirror: true, CNImagePrefix: "my.registry"}, "my.registry"},
		{"explicit prefix is ignored when CN is off", ServerConfig{CNImagePrefix: "my.registry"}, ImagePrefixDockerHub},
		{"blank prefix falls back to the CN default", ServerConfig{EnableCNMirror: true, CNImagePrefix: "   "}, DefaultCNImagePrefix},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.EffectiveImagePrefix(); got != tc.want {
				t.Errorf("EffectiveImagePrefix() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestValidateImagePrefix separates "a value that cannot be a registry path"
// from "a registry I do not recognise", which must be allowed.
func TestValidateImagePrefix(t *testing.T) {
	valid := []string{
		"", "docker.1ms.run", "dockerproxy.cn", "mirror.ccs.tencentyun.com",
		"registry.example.com:5000", "registry.example.com/team", "my_registry-1.io",
	}
	for _, p := range valid {
		if err := ValidateImagePrefix(p); err != nil {
			t.Errorf("ValidateImagePrefix(%q) = %v, want nil", p, err)
		}
	}

	invalid := []string{
		".", "/", "docker.1ms.run extra", "https://docker.1ms.run", "docker 1ms.run", "dock$er.io",
	}
	for _, p := range invalid {
		if err := ValidateImagePrefix(p); err == nil {
			t.Errorf("ValidateImagePrefix(%q) = nil, want an error", p)
		}
	}
}

// TestJoinAPIBase pins the URL join that would otherwise emit a doubled slash
// for exactly the users who configured a trailing slash.
func TestJoinAPIBase(t *testing.T) {
	tests := []struct {
		base, path, want string
	}{
		{"https://api.modrinth.com/v2", "search", "https://api.modrinth.com/v2/search"},
		{"https://api.modrinth.com/v2/", "search", "https://api.modrinth.com/v2/search"},
		{"https://api.modrinth.com/v2", "/search", "https://api.modrinth.com/v2/search"},
		{"https://api.modrinth.com/v2/", "/search", "https://api.modrinth.com/v2/search"},
		{"https://api.modrinth.com/v2", "", "https://api.modrinth.com/v2"},
		{"https://api.modrinth.com/v2/", "", "https://api.modrinth.com/v2"},
		{"", "search", "search"},
		{"  https://api.modrinth.com/v2  ", "  search  ", "https://api.modrinth.com/v2/search"},
		{"https://m.example.com/modrinth/v2", "project/abc/version", "https://m.example.com/modrinth/v2/project/abc/version"},
	}
	for _, tc := range tests {
		if got := JoinAPIBase(tc.base, tc.path); got != tc.want {
			t.Errorf("JoinAPIBase(%q, %q) = %q, want %q", tc.base, tc.path, got, tc.want)
		}
	}
}

// TestJoinAPIBaseNeverDoublesSlash is the property form, since every call site
// builds a different path.
func TestJoinAPIBaseNeverDoublesSlash(t *testing.T) {
	bases := []string{"https://a.example/v2", "https://a.example/v2/", "https://a.example/v2///"}
	paths := []string{"search", "/search", "//search", "project/x/version"}
	for _, b := range bases {
		for _, p := range paths {
			got := JoinAPIBase(b, p)
			if strings.Contains(got, "://") {
				rest := got[strings.Index(got, "://")+3:]
				if strings.Contains(rest, "//") {
					t.Errorf("JoinAPIBase(%q, %q) = %q doubles a slash in the path", b, p, got)
				}
			}
		}
	}
}

// TestDetectCNByTimezone is a hint, so it must be precise but never surprising.
func TestDetectCNByTimezone(t *testing.T) {
	cn := []string{"Asia/Shanghai", "PRC", "Asia/Chongqing", "CST-8", "Asia/Urumqi", "Etc/GMT-8"}
	for _, tz := range cn {
		if !DetectCNByTimezone(tz) {
			t.Errorf("DetectCNByTimezone(%q) = false, want true", tz)
		}
	}
	notCN := []string{"", "  ", "UTC", "America/New_York", "Europe/Berlin", "Asia/Tokyo", "Asia/Singapore"}
	for _, tz := range notCN {
		if DetectCNByTimezone(tz) {
			t.Errorf("DetectCNByTimezone(%q) = true, want false", tz)
		}
	}
}

// TestApplyCNMirrorRoundTrip keeps the two representations in sync. Two sources
// of truth that disagree is how "CN mode is on but nothing changed" bugs happen.
func TestApplyCNMirrorRoundTrip(t *testing.T) {
	cfg := DefaultServerConfig()

	got := cfg.ApplyCNMirror(CNMirror{Enabled: true})
	if !got.EnableCNMirror {
		t.Error("EnableCNMirror was not set")
	}
	if got.EffectiveImagePrefix() != DefaultCNImagePrefix {
		t.Errorf("EffectiveImagePrefix() = %q, want %q", got.EffectiveImagePrefix(), DefaultCNImagePrefix)
	}
	if got.MirrorURL != CNModrinthBase {
		t.Errorf("MirrorURL = %q, want the CN base %q", got.MirrorURL, CNModrinthBase)
	}

	back := got.CNMirrorFromConfig()
	if !back.Enabled {
		t.Error("CNMirrorFromConfig lost Enabled")
	}
	if back.ModrinthBase != CNModrinthBase {
		t.Errorf("CNMirrorFromConfig().ModrinthBase = %q, want %q", back.ModrinthBase, CNModrinthBase)
	}

	// And turning it back off restores the canonical image with no residue.
	off := got.ApplyCNMirror(CNMirror{Enabled: false})
	if off.EffectiveImagePrefix() != ImagePrefixDockerHub {
		t.Errorf("after disabling, prefix = %q, want empty", off.EffectiveImagePrefix())
	}
	image, err := off.ImageReference()
	if err != nil {
		t.Fatalf("ImageReference() after disabling: %v", err)
	}
	if image != MinecraftImage {
		t.Errorf("after disabling, image = %q, want %q", image, MinecraftImage)
	}
}

// TestApplyCNMirrorKeepsCustomMirrorURL makes sure switching CN on does not
// clobber a mirror the operator typed in by hand.
func TestApplyCNMirrorKeepsCustomMirrorURL(t *testing.T) {
	cfg := DefaultServerConfig()
	cfg.MirrorURL = "https://my.custom/modrinth/v2"

	got := cfg.ApplyCNMirror(CNMirror{Enabled: true})
	if got.MirrorURL != "https://my.custom/modrinth/v2" {
		t.Errorf("MirrorURL = %q, want the operator's custom value preserved", got.MirrorURL)
	}
}

// TestComposeUsesCNImage is the end-to-end assertion: toggling CN mode must
// change the generated compose file, or the feature does nothing.
func TestComposeUsesCNImage(t *testing.T) {
	base := func() ServerConfig {
		cfg, err := DefaultServerConfig().WithSafeMemory(8192)
		if err != nil {
			t.Fatalf("WithSafeMemory: %v", err)
		}
		return cfg
	}

	// CN off: canonical image.
	doc, err := BuildComposeDocument(base())
	if err != nil {
		t.Fatalf("BuildComposeDocument: %v", err)
	}
	if doc.Image != MinecraftImage {
		t.Errorf("CN off: Image = %q, want %q", doc.Image, MinecraftImage)
	}

	// CN on: prefixed image.
	cn := base().ApplyCNMirror(CNMirror{Enabled: true})
	doc, err = BuildComposeDocument(cn)
	if err != nil {
		t.Fatalf("BuildComposeDocument (CN): %v", err)
	}
	want := DefaultCNImagePrefix + "/" + MinecraftImage
	if doc.Image != want {
		t.Errorf("CN on: Image = %q, want %q", doc.Image, want)
	}
	if !strings.Contains(doc.YAML(), want) {
		t.Errorf("generated compose does not contain the CN image %q", want)
	}

	// Custom prefix.
	custom := base().ApplyCNMirror(CNMirror{Enabled: true, ImagePrefix: "registry.example.com:5000"})
	doc, err = BuildComposeDocument(custom)
	if err != nil {
		t.Fatalf("BuildComposeDocument (custom): %v", err)
	}
	if wantCustom := "registry.example.com:5000/" + MinecraftImage; doc.Image != wantCustom {
		t.Errorf("custom prefix: Image = %q, want %q", doc.Image, wantCustom)
	}

	// A custom base image is prefixed too, which is how an operator pins a digest.
	pinned := base()
	pinned.BaseImage = "itzg/minecraft-server@sha256:" + strings.Repeat("a", 64)
	doc, err = BuildComposeDocument(pinned)
	if err != nil {
		t.Fatalf("BuildComposeDocument (pinned): %v", err)
	}
	if doc.Image != pinned.BaseImage {
		t.Errorf("pinned image without CN: Image = %q, want %q", doc.Image, pinned.BaseImage)
	}
}

// TestComposeRejectsBadCNPrefix keeps an unusable prefix from reaching a file.
func TestComposeRejectsBadCNPrefix(t *testing.T) {
	cfg, err := DefaultServerConfig().WithSafeMemory(8192)
	if err != nil {
		t.Fatalf("WithSafeMemory: %v", err)
	}
	cfg.EnableCNMirror = true
	cfg.CNImagePrefix = "bad prefix with spaces"

	out, err := GenerateCompose(cfg)
	if err == nil {
		t.Fatalf("GenerateCompose() = nil error for an invalid prefix\n%s", out)
	}
	if out != "" {
		t.Errorf("GenerateCompose returned content alongside an error")
	}
	if !strings.Contains(err.Error(), "registry prefix") {
		t.Errorf("error = %q, want it to name the registry prefix", err)
	}
}

// TestValidateCNMirrorURLs checks the API base validation.
func TestValidateCNMirrorURLs(t *testing.T) {
	good := CNMirror{Enabled: true}
	if err := good.Validate(); err != nil {
		t.Errorf("default CN mirror does not validate: %v", err)
	}

	bad := CNMirror{Enabled: true, ModrinthBase: "ftp://example.com"}
	if err := bad.Validate(); err == nil {
		t.Error("ftp Modrinth base validated, want an error")
	}

	bad = CNMirror{Enabled: true, PaperAPIBase: "https://"}
	if err := bad.Validate(); err == nil {
		t.Error("hostless Paper base validated, want an error")
	}

	// Empty means "use the default", which is valid.
	if err := (CNMirror{Enabled: false}).Validate(); err != nil {
		t.Errorf("disabled CN mirror with empty fields: %v", err)
	}
}

package webtools

import (
	"strings"
	"testing"
)

func TestNewChromeFingerprint_FullVersion(t *testing.T) {
	fp := newChromeFingerprint("131.0.6778.86")
	if fp.major != "131" {
		t.Errorf("major = %q, want %q", fp.major, "131")
	}
	if !strings.Contains(fp.userAgent, "131.0.6778.86") {
		t.Errorf("userAgent should contain version, got: %q", fp.userAgent)
	}
	if len(fp.brands) != 3 {
		t.Errorf("brands count = %d, want 3", len(fp.brands))
	}
}

func TestNewChromeFingerprint_MajorOnly(t *testing.T) {
	fp := newChromeFingerprint("131")
	if fp.major != "131" {
		t.Errorf("major = %q, want %q", fp.major, "131")
	}
	if fp.version != "131" {
		t.Errorf("version = %q, want %q", fp.version, "131")
	}
}

func TestNewChromeFingerprint_Brands(t *testing.T) {
	fp := newChromeFingerprint("131.0.6778.86")

	// Check brands use major version
	for _, b := range fp.brands {
		if b.Brand == "Chromium" && b.Version != "131" {
			t.Errorf("brands Chromium version = %q, want %q", b.Version, "131")
		}
	}

	// Check fullBrands use full version
	for _, b := range fp.fullBrands {
		if b.Brand == "Chromium" && b.Version != "131.0.6778.86" {
			t.Errorf("fullBrands Chromium version = %q, want %q", b.Version, "131.0.6778.86")
		}
	}
}

func TestStealthJS_NonEmpty(t *testing.T) {
	fp := NewSessionFingerprint("test", "131.0.6778.86")
	js := stealthJSFor(fp)
	if js == "" {
		t.Error("stealthJSFor returned empty string")
	}
	// navigator.webdriver is Chrome's own (false with AutomationControlled
	// off); wrapping navigator to fake it is detectable.
	if strings.Contains(js, "'webdriver'") {
		t.Error("stealthJSFor must not override navigator.webdriver")
	}
}

func TestStealthJS_Content(t *testing.T) {
	fp := NewSessionFingerprint("test", "131.0.6778.86")
	js := stealthJSFor(fp)
	if !strings.Contains(js, "outerWidth") {
		t.Error("stealthJSFor should contain 'outerWidth'")
	}
	if strings.Contains(js, "new Proxy(") || strings.Contains(js, "'plugins'") || strings.Contains(js, "'mimeTypes'") {
		t.Error("stealthJSFor must not replace navigator, navigator.plugins or navigator.mimeTypes (plain arrays and proxies are detectable)")
	}
}

func TestStealthJS_AudioContextNoise(t *testing.T) {
	fp := NewSessionFingerprint("test", "131.0.6778.86")
	js := stealthJSFor(fp)
	if !strings.Contains(js, "getChannelData") {
		t.Error("stealthJSFor should patch AudioBuffer.getChannelData")
	}
	if !strings.Contains(js, "getFloatFrequencyData") {
		t.Error("stealthJSFor should patch AnalyserNode.getFloatFrequencyData")
	}
}

func TestStealthJS_WebRTCSuppression(t *testing.T) {
	fp := NewSessionFingerprint("test", "131.0.6778.86")
	js := stealthJSFor(fp)
	if !strings.Contains(js, "RTCPeerConnection") {
		t.Error("stealthJSFor should patch RTCPeerConnection")
	}
	if !strings.Contains(js, "createOffer") {
		t.Error("stealthJSFor should override createOffer to strip ICE candidates")
	}
}

func TestOverlayRemovalJS_IsFunction(t *testing.T) {
	js := overlayRemovalJS()
	if !strings.HasPrefix(js, "function") {
		t.Errorf("overlayRemovalJS should start with 'function', got prefix: %q", js[:20])
	}
}

func TestOverlayRemovalJS_Content(t *testing.T) {
	js := overlayRemovalJS()
	if !strings.Contains(js, "cookie") {
		t.Error("overlayRemovalJS should contain 'cookie'")
	}
	if strings.Contains(js, ".click(") {
		t.Error("overlayRemovalJS clicks a button (an accept may reload the page or give consent)")
	}
	if !strings.Contains(js, "overflow") {
		t.Error("overlayRemovalJS should contain 'overflow'")
	}
}

func TestBrowserPoolSize(t *testing.T) {
	bp := &BrowserPool{
		cfg: crawlCfg{BrowserPoolSize: 7},
	}
	if bp.Size() != 7 {
		t.Errorf("Size() = %d, want 7", bp.Size())
	}
}

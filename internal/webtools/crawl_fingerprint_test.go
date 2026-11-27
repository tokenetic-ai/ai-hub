package webtools

import (
	"github.com/go-rod/rod/lib/proto"
	"strings"
	"testing"
)

func TestNewSessionFingerprint_DeterministicForSameSeed(t *testing.T) {
	a := NewSessionFingerprint("seed-a", "131.0.6778.86")
	b := NewSessionFingerprint("seed-a", "131.0.6778.86")
	if a.UserAgent != b.UserAgent {
		t.Errorf("UA differs across calls: %q vs %q", a.UserAgent, b.UserAgent)
	}
	if a.Viewport != b.Viewport {
		t.Errorf("viewport differs: %+v vs %+v", a.Viewport, b.Viewport)
	}
	if a.AcceptLanguage != b.AcceptLanguage {
		t.Errorf("accept-language differs: %q vs %q", a.AcceptLanguage, b.AcceptLanguage)
	}
}

func TestNewSessionFingerprint_DiffersAcrossSeeds(t *testing.T) {
	uas := map[string]bool{}
	for _, s := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"} {
		fp := NewSessionFingerprint(s, "131.0.6778.86")
		uas[fp.UserAgent] = true
	}
	if len(uas) < 3 {
		t.Errorf("rotation too narrow — got %d distinct UAs across 10 seeds", len(uas))
	}
}

func TestNewSessionFingerprint_EmbedsChromeVersion(t *testing.T) {
	fp := NewSessionFingerprint("xyz", "144.0.0.0")
	if !strings.Contains(fp.UserAgent, "Chrome/144.0.0.0") {
		t.Errorf("UA missing Chrome version: %q", fp.UserAgent)
	}
	// The brand order follows Chromium's GREASE permutation for the version,
	// so find the Chromium entry instead of assuming its position.
	for _, list := range []struct {
		name  string
		want  string
		items []string
	}{
		{"brands", "144", brandsOf(fp.Brands, "Chromium")},
		{"full brands", "144.0.0.0", brandsOf(fp.FullBrands, "Chromium")},
	} {
		if len(list.items) != 1 || list.items[0] != list.want {
			t.Errorf("%s: Chromium version %v, want %s", list.name, list.items, list.want)
		}
	}
}

func TestNewSessionFingerprint_RandomWhenSeedEmpty(t *testing.T) {
	a := NewSessionFingerprint("", "131.0.6778.86")
	b := NewSessionFingerprint("", "131.0.6778.86")
	if a.UserAgent == b.UserAgent && a.Viewport == b.Viewport && a.AcceptLanguage == b.AcceptLanguage {
		t.Errorf("empty seed should yield random fingerprint, got identical: %+v", a)
	}
}

func TestFingerprint_WithUserAgent_OverridesUA(t *testing.T) {
	fp := NewSessionFingerprint("seed", "131.0.6778.86")
	custom := "Mozilla/5.0 (custom)"
	fp2 := fp.WithUserAgent(custom)
	if fp2.UserAgent != custom {
		t.Errorf("UA not overridden: %q", fp2.UserAgent)
	}
	if fp2.Viewport != fp.Viewport {
		t.Errorf("viewport changed unexpectedly")
	}
}

func TestFingerprint_WithUserAgent_EmptyKeepsOriginal(t *testing.T) {
	fp := NewSessionFingerprint("seed", "131.0.6778.86")
	fp2 := fp.WithUserAgent("")
	if fp2.UserAgent != fp.UserAgent {
		t.Errorf("empty UA should not override")
	}
}

func TestFingerprint_ViewportInPool(t *testing.T) {
	fp := NewSessionFingerprint("seed", "131.0.6778.86")
	found := false
	for _, vp := range fingerprintViewports {
		if fp.Viewport == vp {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("viewport %+v not in pool", fp.Viewport)
	}
}

func brandsOf(list []*proto.EmulationUserAgentBrandVersion, brand string) []string {
	var out []string
	for _, b := range list {
		if b.Brand == brand {
			out = append(out, b.Version)
		}
	}
	return out
}

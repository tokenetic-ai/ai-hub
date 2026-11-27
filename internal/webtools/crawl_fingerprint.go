package webtools

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"

	"github.com/go-rod/rod/lib/proto"
)

type Size struct {
	W int
	H int
}

type Fingerprint struct {
	UserAgent       string
	Platform        string
	PlatformOS      string
	PlatformVersion string
	Architecture    string
	Bitness         string
	Viewport        Size
	AcceptLanguage  string
	Seed            uint64
	Brands          []*proto.EmulationUserAgentBrandVersion
	FullBrands      []*proto.EmulationUserAgentBrandVersion
}

type fingerprintTemplate struct {
	uaFmt           string
	platform        string
	platformOS      string
	platformVersion string
	architecture    string
	bitness         string
	acceptLanguage  string
}

var fingerprintViewports = []Size{
	{1920, 1080},
	{1536, 864},
	{1440, 900},
	{1366, 768},
	{1280, 800},
}

// fingerprintAcceptLanguages are plain language lists: Chrome adds the
// q-values to the Accept-Language header itself ("en-US,en" becomes
// "en-US,en;q=0.9"); a list that already has them is sent malformed.
var fingerprintAcceptLanguages = []string{
	"en-US,en",
	"en-GB,en",
	"en-CA,en",
}

func defaultFingerprintPool() []fingerprintTemplate {
	return []fingerprintTemplate{
		{
			uaFmt:           "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
			platform:        "MacIntel",
			platformOS:      "macOS",
			platformVersion: "15.2.0",
			architecture:    "x86",
			bitness:         "64",
		},
		{
			uaFmt:           "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
			platform:        "MacIntel",
			platformOS:      "macOS",
			platformVersion: "14.6.1",
			architecture:    "arm",
			bitness:         "64",
		},
		{
			uaFmt:           "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
			platform:        "Linux x86_64",
			platformOS:      "Linux",
			platformVersion: "6.5.0",
			architecture:    "x86",
			bitness:         "64",
		},
		{
			uaFmt:           "Mozilla/5.0 (X11; Ubuntu; Linux x86_64; rv:120.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
			platform:        "Linux x86_64",
			platformOS:      "Linux",
			platformVersion: "6.2.0",
			architecture:    "x86",
			bitness:         "64",
		},
		{
			uaFmt:           "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
			platform:        "Win32",
			platformOS:      "Windows",
			platformVersion: "15.0.0",
			architecture:    "x86",
			bitness:         "64",
		},
		{
			uaFmt:           "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
			platform:        "Win32",
			platformOS:      "Windows",
			platformVersion: "10.0.0",
			architecture:    "x86",
			bitness:         "64",
		},
	}
}

func NewSessionFingerprint(seed, chromeVersion string) Fingerprint {
	pool := defaultFingerprintPool()
	hash := fingerprintSeed(seed)

	tpl := pool[hash%uint64(len(pool))]
	viewport := fingerprintViewports[(hash>>8)%uint64(len(fingerprintViewports))]
	lang := fingerprintAcceptLanguages[(hash>>16)%uint64(len(fingerprintAcceptLanguages))]

	major := chromeVersion
	if i := strings.IndexByte(chromeVersion, '.'); i > 0 {
		major = chromeVersion[:i]
	}
	majorN, _ := strconv.Atoi(major)

	return Fingerprint{
		UserAgent:       fmt.Sprintf(tpl.uaFmt, chromeVersion),
		Platform:        tpl.platform,
		PlatformOS:      tpl.platformOS,
		PlatformVersion: tpl.platformVersion,
		Architecture:    tpl.architecture,
		Bitness:         tpl.bitness,
		Viewport:        viewport,
		AcceptLanguage:  lang,
		Seed:            hash,
		Brands:          protoBrands(greasedBrands(majorN, "Google Chrome", major)),
		FullBrands:      protoBrands(greasedBrands(majorN, "Google Chrome", chromeVersion)),
	}
}

func (fp Fingerprint) WithUserAgent(ua string) Fingerprint {
	if ua == "" {
		return fp
	}
	fp.UserAgent = ua
	return fp
}

func fingerprintSeed(seed string) uint64 {
	if seed == "" {
		var b [8]byte
		if _, err := rand.Read(b[:]); err == nil {
			return binary.LittleEndian.Uint64(b[:])
		}
	}
	h := fnv.New64a()
	h.Write([]byte(seed))
	return h.Sum64()
}

// brandVersion is one entry of the User-Agent Client Hints brand list.
type brandVersion struct{ Brand, Version string }

// greasedBrands builds the brand list the way Chromium does for a given major
// version (components/embedder_support/user_agent_utils.cc,
// GenerateBrandVersionList with the updated GREASE algorithm): a "Not A Brand"
// entry whose punctuation, version and position follow from the major version,
// "Chromium", and the browser brand when there is one ("Google Chrome"; none
// for Chromium builds). version is the major version for Sec-CH-UA or the full
// version for Sec-CH-UA-Full-Version-List (the GREASE entry then gets ".0.0.0").
func greasedBrands(major int, brand, version string) []brandVersion {
	if major < 0 {
		major = 0
	}
	chars := []string{" ", "(", ":", "-", ".", "/", ")", ";", "=", "?", "_"}
	versions := []string{"8", "99", "24"}
	grease := brandVersion{
		Brand:   "Not" + chars[major%len(chars)] + "A" + chars[(major+1)%len(chars)] + "Brand",
		Version: versions[major%len(versions)],
	}
	if strings.Contains(version, ".") {
		grease.Version += ".0.0.0"
	}
	chromium := brandVersion{Brand: "Chromium", Version: version}
	if brand == "" {
		list := make([]brandVersion, 2)
		list[major%2] = grease
		list[(major+1)%2] = chromium
		return list
	}
	orders := [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	order := orders[major%len(orders)]
	list := make([]brandVersion, 3)
	list[order[0]] = grease
	list[order[1]] = chromium
	list[order[2]] = brandVersion{Brand: brand, Version: version}
	return list
}

func protoBrands(list []brandVersion) []*proto.EmulationUserAgentBrandVersion {
	out := make([]*proto.EmulationUserAgentBrandVersion, len(list))
	for i, b := range list {
		out[i] = &proto.EmulationUserAgentBrandVersion{Brand: b.Brand, Version: b.Version}
	}
	return out
}

// honestFingerprint describes the browser that really runs: Chromium on Linux,
// its real version, the reduced User-Agent string Chrome sends on Linux
// (platform frozen to "X11; Linux x86_64", version frozen to major.0.0.0).
func honestFingerprint(version, goarch string) Fingerprint {
	major := version
	if i := strings.IndexByte(version, '.'); i > 0 {
		major = version[:i]
	}
	majorN, _ := strconv.Atoi(major)
	platform, arch := "Linux x86_64", "x86"
	if goarch == "arm64" {
		platform, arch = "Linux aarch64", "arm"
	}
	return Fingerprint{
		UserAgent:       "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + major + ".0.0.0 Safari/537.36",
		Platform:        platform,
		PlatformOS:      "Linux",
		PlatformVersion: "",
		Architecture:    arch,
		Bitness:         "64",
		Viewport:        Size{1920, 1080},
		AcceptLanguage:  "en-US,en",
		Brands:          protoBrands(greasedBrands(majorN, "", major)),
		FullBrands:      protoBrands(greasedBrands(majorN, "", version)),
	}
}

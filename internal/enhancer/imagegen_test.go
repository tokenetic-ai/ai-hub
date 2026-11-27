package enhancer

import (
	"testing"
)

func TestParseImageSize(t *testing.T) {
	for in, want := range map[string][2]int{
		"768x512": {768, 512}, " 1344X768 ": {1344, 768}, "": {1024, 1024}, "1000x1000": {1024, 1024},
		"128x128": {1024, 1024}, "4096x4096": {1024, 1024}, "big": {1024, 1024}, "512x": {1024, 1024},
	} {
		if w, h := ParseImageSize(in, 16); w != want[0] || h != want[1] {
			t.Errorf("%q: %dx%d, want %v", in, w, h, want)
		}
	}
}

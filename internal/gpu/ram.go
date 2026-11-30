package gpu

import (
	"bufio"
	"bytes"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// MeminfoPath is Linux's memory report; tests point it at a fake.
var MeminfoPath = "/proc/meminfo"

// SystemRAMMB is this machine's memory in MiB: MemTotal on Linux, hw.memsize
// on macOS; 0 when it can't be read. The model catalog picks by it on Macs
// (whose graphics share it) and on machines without a graphics card.
func SystemRAMMB() int64 { return systemRAMMB(runtime.GOOS) }

func systemRAMMB(goos string) int64 {
	if goos == "darwin" {
		return unifiedMemoryMB()
	}
	b, err := os.ReadFile(MeminfoPath)
	if err != nil {
		return 0
	}
	return parseMemTotal(b)
}

// parseMemTotal reads "MemTotal:  16302512 kB".
func parseMemTotal(b []byte) int64 {
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "MemTotal:")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			return 0
		}
		kb, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			return 0
		}
		return kb / 1024
	}
	return 0
}

package webtools

// Finding and starting Chrome. AI Hub doesn't let rod's launcher do it,
// which downloads a Chromium when none is found: it starts the program the
// admin picked, or the one it finds, itself:
//   - in its own process group, so no Chrome outlives AI Hub (on Linux it
//     dies with AI Hub);
//   - with its profile under AI Hub's data folder, removed when it stops;
//   - with every request through the guarded proxy (crawl_proxy.go);
//   - controlled through two pipes (--remote-debugging-pipe), not a
//     DevTools port: no other program on this machine can drive it (a port,
//     even on loopback, would let any local user open file:// pages in it);
//   - with only the environment it needs (none of AI Hub's secrets);
//   - never with a download behind the admin's back.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/procgroup"
)

// chromeStartTimeout bounds Chrome's start, until it answers on its pipe.
const chromeStartTimeout = 30 * time.Second

// ErrNoChrome is a browser that can't run: no Chrome on this machine.
var ErrNoChrome = errors.New("no Chrome or Chromium found on this machine: install Google Chrome, or set its path in Settings, Web tools, Browser")

// findChrome is the browser program: the configured path, else the one
// found in the usual places.
func findChrome(path string) string {
	if path != "" {
		return path
	}
	return config.DetectProgram("chrome")
}

// commonChromeFlags are on in both modes: no first-run screens, no
// background traffic, no crash reports, no keychain prompts on a Mac, no
// GPU (the GPUs are the models'), and WebRTC only through the proxy.
var commonChromeFlags = []string{
	"--no-first-run",
	"--no-default-browser-check",
	"--disable-sync",
	"--disable-background-networking",
	"--disable-component-update",
	"--disable-domain-reliability",
	"--disable-client-side-phishing-detection",
	"--safebrowsing-disable-auto-update",
	"--disable-breakpad",
	"--disable-crash-reporter",
	"--metrics-recording-only",
	"--password-store=basic",
	"--use-mock-keychain",
	"--disable-dev-shm-usage",
	"--disable-gpu",
	"--mute-audio",
	"--hide-scrollbars",
	"--force-color-profile=srgb",
	"--disable-quic",
	"--disable-extensions",
	"--disable-default-apps",
	"--no-pings",
	"--webrtc-ip-handling-policy=disable_non_proxied_udp",
	"--force-webrtc-ip-handling-policy",
	"--lang=en-US",
	"--window-size=1920,1080",
}

// stealthFlags are the flags that hide automation, for the
// "regular browser" setting only.
var stealthFlags = map[string]string{
	"disable-blink-features":                             "AutomationControlled",
	"no-pings":                                           "",
	"disable-infobars":                                   "",
	"no-service-autorun":                                 "",
	"homepage":                                           "about:blank",
	"disable-hang-monitor":                               "",
	"disable-session-crashed-bubble":                     "",
	"disable-search-engine-choice-screen":                "",
	"test-type":                                          "",
	"disable-logging":                                    "",
	"enable-async-dns":                                   "",
	"accept-lang":                                        "en-US",
	"disable-translate":                                  "",
	"disable-voice-input":                                "",
	"window-position":                                    "0,0",
	"disable-wake-on-wifi":                               "",
	"ignore-gpu-blocklist":                               "",
	"enable-tcp-fast-open":                               "",
	"disable-cloud-import":                               "",
	"disable-print-preview":                              "",
	"disable-partial-raster":                             "",
	"disable-gesture-typing":                             "",
	"disable-checker-imaging":                            "",
	"disable-prompt-on-repost":                           "",
	"font-render-hinting":                                "none",
	"aggressive-cache-discard":                           "",
	"disable-threaded-animation":                         "",
	"disable-threaded-scrolling":                         "",
	"enable-simple-cache-backend":                        "",
	"enable-surface-synchronization":                     "",
	"disable-image-animation-resync":                     "",
	"disable-renderer-backgrounding":                     "",
	"disable-ipc-flooding-protection":                    "",
	"prerender-from-omnibox":                             "disabled",
	"disable-background-timer-throttling":                "",
	"disable-new-content-rendering-timeout":              "",
	"run-all-compositor-stages-before-draw":              "",
	"disable-backgrounding-occluded-windows":             "",
	"autoplay-policy":                                    "user-gesture-required",
	"disable-component-extensions-with-background-pages": "",
	"blink-settings":                                     "primaryHoverType=2,availableHoverTypes=2,primaryPointerType=4,availablePointerTypes=4",
}

// chromeArgs is Chrome's command line.
func chromeArgs(cfg crawlCfg, proxyAddr, profile string) []string {
	args := []string{
		"--headless=new",
		"--remote-debugging-pipe",
		"--user-data-dir=" + profile,
		// Everything through the guarded proxy, loopback too.
		"--proxy-server=http://" + proxyAddr,
		"--proxy-bypass-list=<-loopback>",
	}
	args = append(args, commonChromeFlags...)
	// One --disable-features list (Chrome keeps only the last one given):
	// no calls home (translation, hints, media routing, certificate lists,
	// sign-in, autofill), plus those for the regular browser.
	off := []string{"Translate", "OptimizationHints", "MediaRouter", "DialMediaRouteProvider", "AutofillServerCommunication",
		"CertificateTransparencyComponentUpdater", "InterestFeedContentSuggestions", "PrivacySandboxSettings4", "AccountConsistency"}
	if cfg.Stealth {
		off = append(off, "AutomationControlled", "AudioServiceOutOfProcess", "TranslateUI", "BlinkGenPropertyTrees")
	}
	args = append(args, "--disable-features="+strings.Join(off, ","))
	if cfg.Stealth {
		keys := make([]string, 0, len(stealthFlags))
		for k := range stealthFlags {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if v := stealthFlags[k]; v != "" {
				args = append(args, "--"+k+"="+v)
			} else {
				args = append(args, "--"+k)
			}
		}
	} else {
		// Says it's automated (navigator.webdriver), as it is.
		args = append(args, "--enable-automation")
	}
	if !cfg.ChromeSandbox {
		args = append(args, "--no-sandbox")
	}
	if cfg.IgnoreTLSErrors {
		args = append(args, "--ignore-certificate-errors")
	}
	if cfg.HideCanvas {
		args = append(args, "--fingerprinting-canvas-image-data-noise")
	}
	if cfg.UserAgent != "" {
		args = append(args, "--user-agent="+cfg.UserAgent)
	}
	return append(args, "about:blank")
}

// chromeProc is a running Chrome.
type chromeProc struct {
	cmd     *exec.Cmd
	profile string
	done    chan struct{} // closed when the process has exited
	once    sync.Once
	conn    *pipeConn
	tail    *tailLines // its last lines on stderr, for errors
}

// pipeConn is the DevTools protocol over Chrome's pipes: commands go to its
// fd 3, answers and events come from its fd 4, each message ended by a NUL.
// It is rod's transport (cdp.WebSocketable).
type pipeConn struct {
	mu     sync.Mutex
	w      *os.File
	rf     *os.File
	r      *bufio.Reader
	closed chan struct{}
	once   sync.Once
}

func (c *pipeConn) Send(data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.w.Write(append(append(make([]byte, 0, len(data)+1), data...), 0))
	return err
}

// Read returns the next message. At the end of the pipe it waits until the
// connection is closed (Chrome has exited), so rod fails every call then
// waiting, none left hanging.
func (c *pipeConn) Read() ([]byte, error) {
	b, err := c.r.ReadBytes(0)
	if err != nil {
		<-c.closed
		return nil, err
	}
	return b[:len(b)-1], nil
}

func (c *pipeConn) Close() {
	c.once.Do(func() {
		close(c.closed)
		c.w.Close()
		c.rf.Close()
	})
}

// chromeEnv is all Chrome gets of AI Hub's environment: what it needs to
// run, not AI Hub's secrets.
func chromeEnv() []string {
	env := []string{"GOOGLE_API_KEY=no", "GOOGLE_DEFAULT_CLIENT_ID=no", "GOOGLE_DEFAULT_CLIENT_SECRET=no"}
	for _, k := range []string{"HOME", "PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "TZ",
		"XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "SNAP", "SNAP_USER_DATA", "SNAP_USER_COMMON"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func (p *chromeProc) PID() int {
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// Kill stops Chrome and its helpers (its whole process group).
func (p *chromeProc) Kill() {
	p.once.Do(func() {
		if p.conn != nil {
			defer p.conn.Close()
		}
		if p.cmd.Process != nil {
			procgroup.TerminateGroup(p.cmd.Process)
			select {
			case <-p.done:
			case <-time.After(3 * time.Second):
				procgroup.KillGroup(p.cmd.Process)
				select {
				case <-p.done:
				case <-time.After(3 * time.Second):
				}
			}
		}
	})
}

// Cleanup removes the profile folder.
func (p *chromeProc) Cleanup() {
	if p.profile != "" {
		os.RemoveAll(p.profile)
	}
}

// startChrome starts bin and returns it with the DevTools connection on its
// pipes.
func startChrome(ctx context.Context, bin string, cfg crawlCfg, proxyAddr string) (*chromeProc, *pipeConn, error) {
	if bin == "" {
		return nil, nil, ErrNoChrome
	}
	dir := cfg.ProfileDir
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	profile, err := os.MkdirTemp(dir, "chrome-")
	if err != nil {
		return nil, nil, err
	}
	// toChrome: we write, Chrome reads it as fd 3; fromChrome: Chrome
	// writes fd 4, we read.
	toChromeR, toChromeW, err := os.Pipe()
	if err != nil {
		os.RemoveAll(profile)
		return nil, nil, err
	}
	fromChromeR, fromChromeW, err := os.Pipe()
	if err != nil {
		toChromeR.Close()
		toChromeW.Close()
		os.RemoveAll(profile)
		return nil, nil, err
	}
	cmd := exec.Command(bin, chromeArgs(cfg, proxyAddr, profile)...)
	cmd.Env = chromeEnv()
	cmd.ExtraFiles = []*os.File{toChromeR, fromChromeW}
	procgroup.SetProcAttrs(cmd)
	tail := &tailLines{}
	stderr, err := cmd.StderrPipe()
	if err == nil {
		cmd.Stdout = io.Discard
		err = cmd.Start()
	}
	toChromeR.Close()
	fromChromeW.Close()
	if err != nil {
		toChromeW.Close()
		fromChromeR.Close()
		os.RemoveAll(profile)
		return nil, nil, fmt.Errorf("starting %s: %w", bin, err)
	}
	conn := &pipeConn{w: toChromeW, rf: fromChromeR, r: bufio.NewReaderSize(fromChromeR, 1<<20), closed: make(chan struct{})}
	p := &chromeProc{cmd: cmd, profile: profile, done: make(chan struct{}), conn: conn, tail: tail}
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			tail.add(sc.Text())
		}
	}()
	go func() {
		cmd.Wait() //nolint:errcheck
		close(p.done)
		conn.Close()
	}()
	return p, conn, nil
}

// tailLines keeps the last lines Chrome printed, for an error message.
type tailLines struct {
	mu    sync.Mutex
	lines []string
}

func (t *tailLines) add(s string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s = strings.TrimSpace(s); s == "" {
		return
	}
	t.lines = append(t.lines, s)
	if len(t.lines) > 4 {
		t.lines = t.lines[1:]
	}
}

func (t *tailLines) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.lines) == 0 {
		return "no output"
	}
	return strings.Join(t.lines, " | ")
}

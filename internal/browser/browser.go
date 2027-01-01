//go:build !nobrowser

// Package browser gives the agent a real browser via the Chrome DevTools
// Protocol (chromedp): it attaches to the user's running Chrome/Chromium/
// Brave when a DevTools port is open, otherwise launches a managed instance
// — visible by default, so the user can watch the agent work. When the
// machine has no Chromium-family browser at all, one is provisioned on the
// spot (see install.go): `factor init` does it up front, and a session that
// finds none does it rather than reporting the suite unavailable. Build with
// -tags nobrowser to strip the whole suite from the binary.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Session lazily owns one browser connection shared by all browser tools.
//
// The connection and the tabs on it are deliberately separate lifetimes.
// browserCtx is a bare connection that never owns a tab, so releasing it
// closes nothing; every tab hangs off it as its own context. That split is
// what lets the agent move between the user's tabs at all: chromedp closes a
// tab when its context is cancelled, so a session that kept one tab context
// and re-made it on every switch would close the user's tabs as it went.
type Session struct {
	cfg       config.BrowserConfig
	workspace string
	guard     *tools.PathGuard

	mu          sync.Mutex
	allocCtx    context.Context
	allocCancel context.CancelFunc
	browserCtx  context.Context
	browserStop context.CancelFunc
	attached    bool // driving the user's own browser rather than one Factor launched
	tabs        map[target.ID]*tabHandle
	cur         *tabHandle
	tabRefs     map[int]target.ID    // tab number from the last listing -> target
	refs        map[string]refTarget // eN -> the element the last read handed it to
	refsURL     string               // fragment-stripped URL of the page those refs were read from
	refSeq      int                  // refs already handed out; the next read numbers from here

	// cam is the headless engine, and chosen says whether this session
	// drives it: decided once, on the first call, so a browser attached
	// later does not pull a conversation out of the engine it started in.
	cam    *camofox
	chosen bool
	useCam bool
}

func NewSession(cfg config.BrowserConfig, workspace string, guard *tools.PathGuard) *Session {
	return &Session{
		cfg:       cfg,
		workspace: workspace,
		guard:     guard,
		cam:       newCamofox(cfg, config.Home(), workspace, guard),
		tabs:      map[target.ID]*tabHandle{},
		tabRefs:   map[int]target.ID{},
		refs:      map[string]refTarget{},
	}
}

var chromeCandidates = []string{"helium", "chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "brave-browser", "microsoft-edge", "chrome"}

// FindBrowserBinary locates a Chromium-family binary: first on PATH, then in
// the fixed locations PATH never covers — where macOS and Windows keep their
// browsers, and where Factor installs the one it provisions itself.
func FindBrowserBinary(configured string) (string, error) {
	if configured != "" {
		return exec.LookPath(configured)
	}
	for _, c := range chromeCandidates {
		if path, err := exec.LookPath(c); err == nil {
			return path, nil
		}
	}
	for _, path := range wellKnownBrowsers() {
		if executable(path) {
			return path, nil
		}
	}
	return "", fmt.Errorf("no Chromium-family browser found (looked for %s)", strings.Join(chromeCandidates, ", "))
}

// frugalFlags cut what a browser does when nobody is looking at it. Factor
// drives one tab on machines with a couple of slow cores and a few gigabytes
// of RAM, so background networking, component updates, sync and the media
// router are pure overhead. --disable-dev-shm-usage matters most of all on
// the small distributions: their /dev/shm is tiny, and a renderer that fills
// it dies mid-page. Nothing the browser records leaves the machine either:
// metrics are kept rather than uploaded, and crash dumps and Domain
// Reliability reports are never made.
var frugalFlags = []chromedp.ExecAllocatorOption{
	chromedp.Flag("disable-background-networking", true),
	chromedp.Flag("disable-component-update", true),
	chromedp.Flag("disable-default-apps", true),
	chromedp.Flag("disable-sync", true),
	chromedp.Flag("disable-dev-shm-usage", true),
	chromedp.Flag("metrics-recording-only", true),
	chromedp.Flag("disable-breakpad", true),
	chromedp.Flag("disable-domain-reliability", true),
	chromedp.Flag("no-pings", true),
	chromedp.Flag("disable-features", "Translate,MediaRouter,OptimizationHints,InterestFeedContentSuggestions"),
	chromedp.Flag("renderer-process-limit", "2"),
}

// stealthJS runs before any page script and removes the tells that mark a
// browser as driven: navigator.webdriver, the empty plugin list a headless
// profile reports, the missing window.chrome object, and a Notification
// permission that answers "prompt" while the page is not focused.
//
// This is the client-side half of staying unremarkable. The other half — that
// attaching a CDP client calls Runtime.enable, which detectors watch for — is
// not fixable from here without patching chromedp itself.
const stealthJS = `
delete Object.getPrototypeOf(navigator).webdriver;
if (!window.chrome) { window.chrome = { runtime: {} }; }
if (navigator.plugins.length === 0) {
  Object.defineProperty(navigator, 'plugins', {
    get: () => [1, 2, 3].map(i => ({ name: 'Chromium PDF Plugin ' + i })),
  });
}
const query = navigator.permissions.query.bind(navigator.permissions);
navigator.permissions.query = (p) =>
  p && p.name === 'notifications'
    ? Promise.resolve({ state: Notification.permission, name: p.name, onchange: null })
    : query(p);
`

// logThroughSlog routes chromedp's own chatter into the log everything else
// in Factor writes to. Left alone it goes to log.Printf, which lands in the
// gateway log as a bare "ERROR:" line naming nothing — indistinguishable from
// something Factor got wrong, and alarming for what is usually version skew.
var logThroughSlog = []chromedp.ContextOption{
	chromedp.WithLogf(func(format string, args ...any) {
		slog.Debug("browser: " + fmt.Sprintf(format, args...))
	}),
	chromedp.WithErrorf(func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		slog.Log(context.Background(), browserLogLevel(msg), "browser: "+msg)
	}),
}

// browserLogLevel grades one line of chromedp's error output. "unhandled node
// event" is chromedp meeting a DOM event a newer Chrome has added — every
// dialog and popover on a page emits one, the page is read correctly anyway,
// and nothing about it is the user's problem.
func browserLogLevel(msg string) slog.Level {
	if strings.HasPrefix(msg, "unhandled node event") {
		return slog.LevelDebug
	}
	return slog.LevelWarn
}

// displayAvailable reports whether this process could open a window at all.
// A visible browser is the default — watching the agent work is half the
// point — but a gateway started from an ssh shell or a service manager has no
// display to open one on, and a headful Chrome there does not degrade
// gracefully: it refuses to start. Deciding this at launch rather than at
// setup also means `factor init` over ssh does not condemn a desktop machine
// to headless browsing forever.
func displayAvailable() bool {
	if runtime.GOOS != "linux" {
		return true
	}
	return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}

// devtoolsProbe is where a browser the user is already running is expected to
// be listening. It is a variable so the live tests can point it at a dead
// port: a test that attached to the developer's own browser would open and
// close tabs in it, which is neither a fixture nor a fair test.
var devtoolsProbe = "http://127.0.0.1:9222"

// provisionEngine is EnsureEngine behind a seam, so a test can exercise the
// provisioning path — and a CI box without a browser can be stopped from
// downloading one — without reaching the network.
var provisionEngine = EnsureEngine

func devtoolsAlive(url string) bool {
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get(url + "/json/version")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

// ensureBrowser returns a live browser connection, attaching or launching on
// first use, without claiming a tab. Asking the browser what it has open must
// not add a tab to the answer: the tools that only need the connection —
// listing, switching, waiting for a close — used to open one of Factor's own
// as a side effect, so closing that stray tab re-created it on the very next
// listing and the user watched a blank tab come back however often they shut
// it.
//
// Deciding what to launch happens outside the lock because it can mean
// downloading a browser, and a session that held its mutex through a hundred
// megabytes would stall its own shutdown behind the download.
func (s *Session) ensureBrowser(ctx context.Context) (context.Context, error) {
	s.mu.Lock()
	if s.browserCtx != nil && s.browserCtx.Err() == nil {
		defer s.mu.Unlock()
		return s.browserCtx, nil
	}
	s.mu.Unlock()

	attach := s.cfg.AttachURL
	var binary string
	if attach == "" && devtoolsAlive(devtoolsProbe) {
		attach = devtoolsProbe
	}
	if attach == "" {
		var err error
		if binary, err = s.ensureBinary(ctx); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Another caller may have connected while the lock was open.
	if s.browserCtx == nil || s.browserCtx.Err() != nil {
		if err := s.connectLocked(attach, binary); err != nil {
			return nil, err
		}
	}
	return s.browserCtx, nil
}

// ensure returns a live tab context, connecting and claiming a tab on first
// use. This is the entry point for everything that acts on a page; anything
// that only asks the browser a question wants ensureBrowser instead.
func (s *Session) ensure(ctx context.Context) (context.Context, error) {
	s.mu.Lock()
	if s.cur != nil && s.cur.ctx.Err() == nil {
		defer s.mu.Unlock()
		return s.cur.ctx, nil
	}
	s.mu.Unlock()

	if _, err := s.ensureBrowser(ctx); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil && s.cur.ctx.Err() == nil {
		return s.cur.ctx, nil
	}
	h, err := s.openTabLocked()
	if err != nil {
		return nil, err
	}
	s.cur = h
	return h.ctx, nil
}

// ensureBinary resolves the browser to launch, provisioning one when the
// machine has none. Handing the user a command to run instead is not an
// option: on the boxes that most need this — a stripped distribution with no
// package manager Factor could call anyway — that answer never becomes a
// working browser, and the suite would stay dead for the life of the install.
func (s *Session) ensureBinary(ctx context.Context) (string, error) {
	path, err := FindBrowserBinary(s.cfg.Command)
	if err == nil {
		return path, nil
	}
	if s.cfg.Command != "" {
		// A configured browser that is not there is a mistake to report, not
		// something to quietly substitute a different browser for.
		return "", fmt.Errorf("the configured browser %q was not found (%w) — correct browser.command, or set browser.attach_url to an existing browser's DevTools port", s.cfg.Command, err)
	}
	slog.Info("browser: no browser on this machine, provisioning one")
	installCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	path, installed, err := provisionEngine(installCtx, config.Home(), func(format string, args ...any) {
		slog.Info("browser: " + fmt.Sprintf(format, args...))
	})
	if err != nil {
		return "", fmt.Errorf("no browser is installed and provisioning one failed: %w", err)
	}
	if installed {
		slog.Info("browser: provisioned", "binary", path)
	}
	return path, nil
}

// connectLocked opens the browser connection without claiming a tab on it.
// Materializing through Targets rather than an ordinary action is the point:
// a chromedp context that has never run a page action owns no target, so
// releasing this one later closes nothing the user was looking at.
func (s *Session) connectLocked(attach, binary string) error {
	s.teardownLocked()

	base := context.Background()
	s.attached = attach != ""

	var allocCtx context.Context
	if attach != "" {
		// The browser the user is already logged into is the one that sees
		// the web the way they do: their cookies, their sessions, and a
		// profile with history behind it, which the sites that turn away
		// automation are far likelier to serve.
		slog.Info("browser: attached to the browser already running here", "devtools", attach)
		allocCtx, s.allocCancel = chromedp.NewRemoteAllocator(base, attach)
	} else {
		if binary == "" {
			return fmt.Errorf("no browser to launch and none could be provisioned")
		}
		opts := []chromedp.ExecAllocatorOption{
			chromedp.ExecPath(binary),
			chromedp.NoFirstRun,
			chromedp.NoDefaultBrowserCheck,
			chromedp.Flag("disable-blink-features", "AutomationControlled"),
		}
		opts = append(opts, frugalFlags...)
		if s.cfg.UserDataDir != "" {
			if err := os.MkdirAll(s.cfg.UserDataDir, 0o755); err == nil {
				opts = append(opts, chromedp.UserDataDir(s.cfg.UserDataDir))
			}
		}
		if s.cfg.Headless || !displayAvailable() {
			opts = append(opts, chromedp.Headless, chromedp.Flag("disable-gpu", true))
		}
		// Chrome refuses to start as root, and distros that restrict
		// unprivileged user namespaces (Ubuntu 23.10+, most CI images,
		// containers) leave it with "No usable sandbox!". Dropping the
		// sandbox is the documented workaround, so it is offered as an
		// explicit opt-in rather than silently on.
		if s.cfg.NoSandbox {
			opts = append(opts, chromedp.NoSandbox)
		}
		// chromedp gives Chrome 20s to print its DevTools socket, which a
		// cold start on a loaded CI runner — or on the low-resource desktops
		// Factor targets — can miss. The outer 45s guard below still bounds
		// the whole start.
		opts = append(opts, chromedp.WSURLReadTimeout(40*time.Second))
		slog.Warn("browser: launching a profile of its own, which is logged in nowhere and which sites that block automation are likelier to refuse — "+
			"start your own browser with --remote-debugging-port=9222, or point browser.attach_url at one, to browse as yourself",
			"binary", binary)
		allocCtx, s.allocCancel = chromedp.NewExecAllocator(base, opts...)
	}

	s.allocCtx = allocCtx
	ctxOpts := logThroughSlog
	if attach == "" {
		// Printing the socket is not the same as answering on it: a browser
		// started on a machine that is swapping writes DevToolsActivePort
		// and then takes longer than chromedp's 10s default to accept the
		// websocket, which is how a 3.5 GB box with the memory engine bloated
		// reported "could not dial" on every navigate while the browser was
		// still coming up. The dial gets the same patience as the socket.
		ctxOpts = append(append([]chromedp.ContextOption{}, logThroughSlog...),
			chromedp.WithBrowserOption(chromedp.WithDialTimeout(40*time.Second)))
	}
	s.browserCtx, s.browserStop = chromedp.NewContext(allocCtx, ctxOpts...)
	// Materialize the browser now so failures surface here, not mid-action.
	// The first call must receive the browser context itself: the browser's
	// lifetime binds to the context of that first call, so a timeout wrapper
	// here would kill the browser the moment it fired/cancelled.
	done := make(chan error, 1)
	go func() {
		_, err := chromedp.Targets(s.browserCtx)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			s.teardownLocked()
			if attach != "" {
				return fmt.Errorf("browser start failed: %w", err)
			}
			return startFailure(binary, err)
		}
	case <-time.After(45 * time.Second):
		s.teardownLocked()
		if attach != "" {
			return fmt.Errorf("browser start timed out")
		}
		return startFailure(binary, errors.New("browser start timed out"))
	}
	s.watchClosedTabsLocked()
	return nil
}

// startFailure explains a launch that did not come up, naming the engine.
//
// This line is all the model learns about the browser when it fails, and
// told only that a websocket could not be dialled it went looking for the
// browser itself: `which chromium` found nothing, because the engine lives
// under ~/.factor/engine, so it concluded no browser was installed and put
// a second one on the machine through pip. A failure therefore says that a
// browser is installed and where, and that the recovery is to try again.
func startFailure(binary string, err error) error {
	why := "did not come up"
	if strings.Contains(err.Error(), "could not dial") || strings.Contains(err.Error(), "timed out") {
		why = "started but did not answer on its DevTools port in time, which on a machine short of memory means it was still loading"
	}
	return fmt.Errorf("browser start failed: Factor's own browser at %s %s — nothing needs installing; retry once the machine has settled: %w", binary, why, err)
}

// watchClosedTabsLocked asks the browser to announce tabs coming and going.
//
// A tab the user closes in their own browser is the ordinary case, and
// chromedp survives it badly: it drops the closed page from its routing table
// and cancels nothing, so this session keeps a handle whose every command
// waits for an answer that will never arrive. That is a full timeout per call
// — 45 seconds of silence on a navigate — for the rest of the process's life,
// which is what "the browser is hanging again" has meant every time. Hearing
// the close is what lets the next call open a fresh tab instead.
//
// Losing the announcement costs the recovery, not the browser, so a refusal
// here is a warning rather than a failed connection. The caller holds s.mu.
func (s *Session) watchClosedTabsLocked() {
	c := chromedp.FromContext(s.browserCtx)
	if c == nil || c.Browser == nil {
		return
	}
	pagesOnly := target.Filter{{Type: "page"}}
	if err := target.SetDiscoverTargets(true).WithFilter(pagesOnly).
		Do(cdp.WithExecutor(s.browserCtx, c.Browser)); err != nil {
		slog.Warn("browser: cannot watch for closed tabs; a tab closed by hand will time out once before it is replaced", "error", err)
		return
	}
	chromedp.ListenBrowser(s.browserCtx, func(ev any) {
		gone, ok := ev.(*target.EventTargetDestroyed)
		if !ok {
			return
		}
		// On a goroutine, and never touching s.mu on this one: the browser
		// runs its listeners inline on the connection's read loop, and this
		// session holds that mutex across round trips of its own.
		go s.forgetTab(gone.TargetID)
	})
}

// forgetTab lets go of a tab that is gone, so the next call claims a live one.
func (s *Session) forgetTab(id target.ID) {
	s.mu.Lock()
	h, held := s.tabs[id]
	if held {
		delete(s.tabs, id)
		if s.cur == h {
			s.cur = nil
		}
	}
	s.mu.Unlock()
	if held {
		h.cancel()
	}
}

// openTabLocked puts a tab of Factor's own on the connection. On the user's
// own browser this is always a fresh tab: adopting whatever they happened to
// be reading would mean typing into it. On a browser Factor launched, the
// blank tab it came up with is adopted instead, so the window does not end up
// with a stray empty tab beside the one being driven.
func (s *Session) openTabLocked() (*tabHandle, error) {
	if !s.attached && len(s.tabs) == 0 {
		// A launched browser's first blank tab can lag the connection on a
		// slow cold start, and racing it costs more than tidiness: a session
		// that opens its own tab beside the one still materializing strands a
		// blank tab that inflates every tab count from then on — including
		// the guard that refuses to close the only open tab, which then lets
		// the only real tab be closed. Wait for the tab rather than race it.
		deadline := time.Now().Add(3 * time.Second)
		for {
			if infos, err := chromedp.Targets(s.browserCtx); err == nil {
				var pages []*target.Info
				for _, t := range infos {
					if interesting(t) {
						pages = append(pages, t)
					}
				}
				if len(pages) == 1 {
					return s.attachLocked(pages[0].TargetID, true)
				}
				if len(pages) > 1 {
					break // a browser already carrying tabs: open one of our own
				}
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	id, err := s.createTabLocked()
	if err != nil {
		return nil, err
	}
	return s.attachLocked(id, true)
}

// createTabLocked opens a tab on the connection and returns its target.
//
// chromedp creates every target of its own with newWindow: true, which on the
// browser the user is already working in means each tab Factor opens is a
// separate window landing on top of theirs — the whole point of attaching to
// their browser is to be somewhere they already are. The target is created
// here with the flag left off, so it opens as a tab in the window they are
// looking at, and the tab context is bound to it afterwards by id.
func (s *Session) createTabLocked() (target.ID, error) {
	c := chromedp.FromContext(s.browserCtx)
	if c == nil || c.Browser == nil {
		return "", fmt.Errorf("no browser connection")
	}
	ctx, cancel := context.WithTimeout(s.browserCtx, 45*time.Second)
	defer cancel()
	ex := cdp.WithExecutor(ctx, c.Browser)
	id, err := target.CreateTarget("about:blank").Do(ex)
	if err == nil {
		return id, nil
	}
	// A browser whose last tab was just closed has no window to put a tab in
	// and says so, and then a window is the only thing left to open.
	return target.CreateTarget("about:blank").WithNewWindow(true).Do(ex)
}

// attachLocked binds a tab that already exists. owned says whether closing it
// later is Factor's business: a tab it opened may be closed with its context,
// one it merely borrowed may not.
func (s *Session) attachLocked(id target.ID, owned bool) (*tabHandle, error) {
	parent := s.browserCtx
	if !owned {
		// Severed from the connection on purpose: cancelling a chromedp
		// context closes its tab, and this tab is the user's. Shutting this
		// session down must not take their tab with it.
		parent = context.WithoutCancel(s.browserCtx)
	}
	tabCtx, cancel := chromedp.NewContext(parent, chromedp.WithTargetID(id))
	h := &tabHandle{ctx: tabCtx, cancel: cancel, id: id, owned: owned}
	if err := s.materialize(h); err != nil {
		cancel()
		return nil, err
	}
	return h, nil
}

// materialize attaches the tab and installs the stealth script on it, then
// records which target it landed on.
func (s *Session) materialize(h *tabHandle) error {
	done := make(chan error, 1)
	go func() {
		done <- chromedp.Run(h.ctx, chromedp.ActionFunc(func(ctx context.Context) error {
			_, err := page.AddScriptToEvaluateOnNewDocument(stealthJS).Do(ctx)
			return err
		}))
	}()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("attaching to the tab failed: %w", err)
		}
	case <-time.After(45 * time.Second):
		return fmt.Errorf("attaching to the tab timed out")
	}
	if c := chromedp.FromContext(h.ctx); c != nil && c.Target != nil {
		h.id = c.Target.TargetID
	}
	if h.id != "" {
		s.tabs[h.id] = h
	}
	return nil
}

// openTab opens a fresh tab and makes it current. A session that has no tab
// yet gets its first one here rather than a second one beside it: on a
// browser Factor launched, that means adopting the blank tab it came up with.
func (s *Session) openTab(ctx context.Context) error {
	if _, err := s.ensureBrowser(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h, err := s.openTabLocked()
	if err != nil {
		return err
	}
	s.cur = h
	s.refs = map[string]refTarget{}
	s.refsURL = ""
	return nil
}

// teardownLocked releases the current browser handles exactly once. Calling
// chromedp's cancel funcs twice on a half-started browser blocks forever, so
// every field is cleared as it is released. The caller holds s.mu.
func (s *Session) teardownLocked() {
	// Only tabs Factor opened are cancelled: cancelling an adopted one would
	// close a tab of the user's, so those are released by letting go of them
	// and leaving the tab exactly as it was found.
	for id, h := range s.tabs {
		if h.owned {
			h.cancel()
		}
		delete(s.tabs, id)
	}
	s.cur = nil
	if s.browserStop != nil {
		s.browserStop()
		s.browserStop = nil
	}
	if s.allocCancel != nil {
		s.allocCancel()
		s.allocCancel = nil
	}
	s.browserCtx, s.allocCtx = nil, nil
}

// Close shuts the managed browser down.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.teardownLocked()
	s.cam.Close()
}

// engine returns the headless engine when this session drives it, and nil
// when the Chromium path answers. Under browser.engine "auto" a browser the
// user already has open wins, since it is logged in where a managed profile
// is not; otherwise a machine with nowhere to open a window runs Camofox,
// and one with a display gets a visible Chromium, because watching the
// agent work is half the point of a desktop.
//
// Under "auto" an engine that cannot be brought up — no Node, no network to
// install it over — hands the session to a headless Chromium rather than to
// nothing, and says so once; forced by name, the failure is reported as it
// is.
func (s *Session) engine(ctx context.Context) *camofox {
	s.mu.Lock()
	if !s.chosen {
		s.chosen = true
		switch s.cfg.Engine {
		case "camofox":
			s.useCam = true
		case "chromium":
			s.useCam = false
		default:
			if s.cfg.Engine != "" && s.cfg.Engine != "auto" {
				slog.Warn("browser: unknown browser.engine, treating it as auto", "engine", s.cfg.Engine)
			}
			attached := s.cfg.AttachURL != "" || devtoolsAlive(devtoolsProbe)
			s.useCam = !attached && (s.cfg.Headless || !displayAvailable())
		}
		if s.useCam {
			slog.Info("browser: driving Camofox, the headless engine")
		}
	}
	useCam := s.useCam
	s.mu.Unlock()
	if !useCam {
		return nil
	}
	if err := s.cam.ensure(ctx); err != nil && s.cfg.Engine != "camofox" {
		slog.Warn("browser: Camofox is not available, browsing headless on the Chromium engine instead", "error", err)
		s.mu.Lock()
		s.useCam = false
		s.mu.Unlock()
		return nil
	}
	return s.cam
}

// run executes chromedp actions with a per-call timeout.
func (s *Session) run(ctx context.Context, timeout time.Duration, actions ...chromedp.Action) error {
	tab, err := s.ensure(ctx)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithTimeout(tab, timeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- chromedp.Run(runCtx, actions...) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		cancel()
		return ctx.Err()
	}
}

// selectorFor resolves a ref (e3) or raw CSS selector.
func (s *Session) selectorFor(refOrSelector string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ref, ok := s.refs[refOrSelector]; ok {
		return ref.selector
	}
	return refOrSelector
}

// elementHelpers are the page-side functions that describe one element.
//
// A field is named by what a person reads beside it — its label, its
// placeholder, its accessible name — and not by what it happens to hold,
// which travels separately as value: a field labelled by its own contents
// reads as "Zurich" and says nothing about what it is for. An editable div is
// a field like any other; its value is the text in it, and it reports its
// type as "editable" so a reader knows it can be typed into.
//
// A key is what a ref is checked against when it is used: the tag and the
// name. A path names a position, and a list that re-sorts as messages arrive
// puts a different chat at that position — so a ref whose element no longer
// carries the name it was read with is refused, rather than clicked or typed
// into on somebody else's behalf.
const elementHelpers = `
  const isField = (el) => el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.tagName === 'SELECT' || el.isContentEditable;
  const fieldName = (el) => {
    const lbl = el.labels && el.labels[0] ? el.labels[0].innerText : '';
    return el.getAttribute('aria-label') || el.placeholder || el.getAttribute('aria-placeholder') ||
      lbl || el.title || el.name || '';
  };
  const labelOf = (el) => {
    const raw = isField(el)
      ? (fieldName(el) || (el.isContentEditable ? el.innerText : el.value) || '')
      : (el.innerText || el.value || el.placeholder || el.getAttribute('aria-label') || el.href || '');
    return raw.trim().replace(/\s+/g, ' ').slice(0, 80);
  };
  // What a field currently holds, so a form can be read as filled or not
  // without a second call — and never a password, which is the one value a
  // page holds that must not travel anywhere.
  const valueOf = (el) => {
    const tag = el.tagName;
    if (!isField(el)) return '';
    if (el.isContentEditable) return (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 80);
    if (el.type === 'password') return '';
    if (tag === 'SELECT') { const o = el.options[el.selectedIndex]; return (o ? o.text : '').trim().slice(0, 80); }
    if (el.type === 'checkbox' || el.type === 'radio') return el.checked ? 'checked' : '';
    return (el.value || '').trim().replace(/\s+/g, ' ').slice(0, 80);
  };
  const typeOf = (el) => el.isContentEditable ? 'editable' : (el.type || el.getAttribute('role') || '');
  const keyOf = (el) => el.tagName + '|' + typeOf(el) + '|' + (isField(el) ? fieldName(el) : labelOf(el));
`

// readTemplate renders the page for the model. The filter and limit are
// spliced in as JSON literals by readPage.
//
// Two things here are the difference between a page the agent can work and a
// page it can only describe. Elements inside the main content region come
// first, because a listing page puts its skip links, shortcuts menu and
// navigation first in the DOM — taking the first N in document order returns
// the furniture and none of the results. And the text is read from that same
// region when there is one, for the same reason.
//
// The helpers are shared with refCheckScript, which recomputes an element's
// key at the moment a ref is acted on.
//
// What counts as a control is what a person can operate, not only what HTML
// names a control: an application built from divs marks its controls with an
// ARIA role, makes them focusable, or makes them editable. A WhatsApp Web chat
// row is a focusable gridcell and its message box an editable div, and with
// neither listed the chat could only be reached through a script.
//
// A ref's selector is the element's whole path from the root, or from the
// nearest id, because a path cut short is a pattern rather than an address:
// in a deep DOM built from identical divs it matches some other element first.
const readTemplate = `(() => {` + elementHelpers + `
  const FILTER = %s, LIMIT = %s, MAX_TEXT = %s, START = %s;
  const sel = 'a[href], button, input, select, textarea, [onclick], [contenteditable=""], [contenteditable=true], ' +
    '[tabindex]:not([tabindex="-1"]), [role=button], [role=link], [role=checkbox], [role=radio], [role=switch], ' +
    '[role=tab], [role=menuitem], [role=menuitemcheckbox], [role=menuitemradio], [role=option], [role=treeitem], ' +
    '[role=combobox], [role=searchbox], [role=slider], [role=spinbutton]';
  const main = document.querySelector('main, [role=main]');
  const cssPath = (el) => {
    const parts = [];
    while (el && el.nodeType === 1) {
      let part = el.tagName.toLowerCase();
      if (el.id) { parts.unshift(part + '#' + CSS.escape(el.id)); break; }
      const parent = el.parentNode;
      if (parent) {
        const idx = Array.prototype.indexOf.call(parent.children, el) + 1;
        part += ':nth-child(' + idx + ')';
      }
      parts.unshift(part);
      el = el.parentNode;
    }
    return parts.join(' > ');
  };

  const visible = [];
  for (const el of document.querySelectorAll(sel)) {
    const rect = el.getBoundingClientRect();
    if (rect.width === 0 && rect.height === 0) continue;
    visible.push(el);
  }
  // Three tiers, content first: what the page is about, then the controls it
  // offers over that content, then the site furniture wrapped around it. On a
  // listing this is the difference between the first hundred refs being skip
  // links and being results.
  const CHROME = 'nav, aside, header, footer, [role=navigation], [role=complementary], [role=banner], [role=contentinfo], [role=search]';
  const rank = (el) => {
    const inMain = main ? main.contains(el) : true;
    if (inMain && !el.closest(CHROME)) return 0;
    return inMain ? 1 : 2;
  };
  // A content link also says where it goes (its origin stripped when it is
  // the page's own), because a model that cannot see a result's URL invents
  // one — and a marketplace resolves an invented product id to a different
  // product, not to an error. Furniture links stay label-only: there are
  // hundreds of them and nothing navigates to site furniture by URL.
  const hrefOf = (el) => {
    if (el.tagName !== 'A') return '';
    try {
      const u = new URL(el.href);
      if (u.protocol !== 'http:' && u.protocol !== 'https:') return '';
      const out = (u.origin === location.origin ? '' : u.origin) + u.pathname;
      if (out === '' || out === location.pathname) return '';
      return out.slice(0, 120);
    } catch { return ''; }
  };

  const ordered = [];
  for (const tier of [0, 1, 2]) { for (const el of visible) { if (rank(el) === tier) ordered.push({el, tier}); } }

  const needle = FILTER.toLowerCase();
  const matched = needle
    ? ordered.filter(({el}) => (labelOf(el) + ' ' + (el.getAttribute('href') || '')).toLowerCase().includes(needle))
    : ordered;

  // Numbered from where the previous read stopped, never from e1: a page
  // changes underneath remembered refs, and if two reads both hand out an
  // e49, the model's memory of the first is a live pointer into the second —
  // which is how a remembered product link clicked through to a category
  // menu. A number used once is never reused, so a ref from an earlier read
  // can only be refused, not misread.
  const items = matched.slice(0, LIMIT).map(({el, tier}, i) => ({
    ref: 'e' + (START + i + 1), tag: el.tagName.toLowerCase(), type: typeOf(el),
    label: labelOf(el), value: valueOf(el), href: tier === 0 ? hrefOf(el) : '', selector: cssPath(el),
    key: keyOf(el),
  }));

  const region = main || document.body;
  const text = (region ? region.innerText : '').replace(/\n{3,}/g, '\n\n');
  return {
    title: document.title,
    url: location.href,
    text: text.slice(0, MAX_TEXT),
    textTotal: text.length,
    fromMain: !!main,
    elements: items,
    elementTotal: ordered.length,
    matchTotal: matched.length,
  };
})()`

// maxTextChars is how much page text one read returns. pageRead.TextTotal
// carries the length before the cut, which is what lets formatRead say a page
// was truncated rather than leaving the model to assume it was short.
const maxTextChars = 8000

// Element budget for one read. The default is generous because the failure it
// replaces was silent: a page with 560 controls handing back 60 of them, with
// nothing in the output to say the other 500 existed.
const (
	defaultElementLimit = 100
	maxElementLimit     = 300
)

type pageRead struct {
	// OtherTabs is filled in after the page itself is read, from the browser
	// rather than the page. It is the difference between an agent that knows
	// the user already has the right account open in the next tab and one
	// that can only find out by looking at the screen.
	OtherTabs    []string
	Title        string        `json:"title"`
	URL          string        `json:"url"`
	Text         string        `json:"text"`
	TextTotal    int           `json:"textTotal"`
	FromMain     bool          `json:"fromMain"`
	ElementTotal int           `json:"elementTotal"`
	MatchTotal   int           `json:"matchTotal"`
	Elements     []pageElement `json:"elements"`
}

type pageElement struct {
	Ref   string `json:"ref"`
	Tag   string `json:"tag"`
	Type  string `json:"type"`
	Label string `json:"label"`
	// Value is what a field currently holds — a form read as filled or
	// empty without a second call. Blank for anything that is not a field,
	// and always blank for a password.
	Value    string `json:"value"`
	Href     string `json:"href"`
	Selector string `json:"selector"`
	// Key is what the element was when it was read, checked again when its
	// ref is used (keyOf in elementHelpers).
	Key string `json:"key"`
}

// refTarget is what a ref resolves to: where the element was, what it was,
// and the label to name it by when it is refused.
type refTarget struct {
	selector, key, label string
}

// read returns the whole page at the default budget, which is what every
// tool that ends by showing the user where it landed wants.
func (s *Session) read(ctx context.Context) (*pageRead, error) {
	return s.readPage(ctx, "", defaultElementLimit)
}

// elementLimit keeps a caller's budget inside what one read can usefully
// carry: an absent or nonsense limit falls back to the default, and no limit
// buys more than the page-sized ceiling.
func elementLimit(limit int) int {
	if limit <= 0 {
		return defaultElementLimit
	}
	return min(limit, maxElementLimit)
}

func (s *Session) readPage(ctx context.Context, filter string, limit int) (*pageRead, error) {
	filterJSON, _ := json.Marshal(filter)
	limitJSON, _ := json.Marshal(elementLimit(limit))
	s.mu.Lock()
	start := s.refSeq
	s.mu.Unlock()

	var result pageRead
	script := fmt.Sprintf(readTemplate, filterJSON, limitJSON, strconv.Itoa(maxTextChars), strconv.Itoa(start))
	if err := s.run(ctx, 20*time.Second, chromedp.Evaluate(script, &result)); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.refs = map[string]refTarget{}
	for _, el := range result.Elements {
		s.refs[el.Ref] = refTarget{selector: el.Selector, key: el.Key, label: el.Label}
	}
	s.refsURL = stripFragment(result.URL)
	s.refSeq = start + len(result.Elements)
	s.mu.Unlock()
	result.OtherTabs = s.otherTabs(ctx)
	return &result, nil
}

// isRef reports whether a click or fill target is a ref handed out by a read
// (e12) rather than a CSS selector.
func isRef(target string) bool {
	if len(target) < 2 || target[0] != 'e' {
		return false
	}
	for _, c := range target[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func stripFragment(url string) string {
	if i := strings.IndexByte(url, '#'); i >= 0 {
		return url[:i]
	}
	return url
}

// staleRef says why a ref must not be resolved right now, or "" when it may
// proceed. A ref from an earlier read is no longer in the table — numbers are
// never reused, so it can only be refused, never misread. A ref from the
// latest read is still checked against where the browser is now: a page that
// redirected itself after the read leaves the table pointing into a document
// that no longer exists. A fragment change is not a navigation. And the
// element at the ref's path must still be the one that was read (keyOf),
// because a page can move its contents without going anywhere.
func (s *Session) staleRef(ctx context.Context, target string) string {
	if !isRef(target) {
		return ""
	}
	s.mu.Lock()
	ref, known := s.refs[target]
	last := s.refsURL
	seq := s.refSeq
	s.mu.Unlock()
	if last == "" {
		return "" // nothing was ever read; let the action report the missing element
	}
	if !known {
		if n, err := strconv.Atoi(target[1:]); err != nil || n > seq {
			return "" // never handed out; the action reports the missing element
		}
		return fmt.Sprintf("%s is from an earlier read and the page has been read again since — browser_read for fresh refs", target)
	}
	selJSON, _ := json.Marshal(ref.selector)
	var now struct {
		URL string  `json:"url"`
		Key *string `json:"key"`
	}
	if err := s.run(ctx, 10*time.Second, chromedp.Evaluate(fmt.Sprintf(refCheckScript, selJSON), &now)); err != nil {
		return "" // the action itself will surface whatever is wrong here
	}
	if url := stripFragment(now.URL); url != last {
		return fmt.Sprintf("%s is a ref from a read of %s, but the page is now %s — browser_read for fresh refs", target, last, url)
	}
	switch {
	case now.Key == nil:
		return fmt.Sprintf("%s (%q) is no longer on the page — browser_read for fresh refs", target, ref.label)
	case *now.Key != ref.key:
		return fmt.Sprintf("%s was %q when it was read, and something else now stands where it was — the page moved; browser_read for fresh refs", target, ref.label)
	}
	return ""
}

// refCheckScript reports where the page is and the key of whatever now
// stands at a ref's path, or null when nothing does.
const refCheckScript = `(() => {` + elementHelpers + `
  const el = document.querySelector(%s);
  return {url: location.href, key: el ? keyOf(el) : null};
})()`

// readSettleWait bounds how long a read that follows a navigation or click
// keeps waiting for a page that fired its load event around an empty shell.
// A site that renders its listing client-side is empty at the load event and
// full moments later; reading at the event handed the model a page with no
// results while the user was looking at them. A var so tests can shrink it.
var readSettleWait = 5 * time.Second

const readSettlePoll = 250 * time.Millisecond

// hollow reports a read that carries nothing the model could act on: a main
// region with no text in it, or a page with no text and no elements at all.
// about: pages are genuinely empty rather than still rendering.
func hollow(r *pageRead) bool {
	if r.Text != "" || strings.HasPrefix(r.URL, "about:") {
		return false
	}
	return r.FromMain || r.ElementTotal == 0
}

// readSettled reads the page, and keeps reading while the read comes back
// hollow. It settles the moment content appears, so a page that was already
// rendered costs one read; a page that stays hollow past the wait is returned
// as it is, and formatRead says out loud that it may still be rendering.
func (s *Session) readSettled(ctx context.Context) (*pageRead, error) {
	deadline := time.Now().Add(readSettleWait)
	for {
		r, err := s.read(ctx)
		if err != nil || !hollow(r) || time.Now().After(deadline) {
			return r, err
		}
		select {
		case <-ctx.Done():
			return r, nil
		case <-time.After(readSettlePoll):
		}
	}
}

// formatRead renders a read for the model, and says out loud what it left
// out. A truncated page the model cannot tell is truncated is the difference
// between "there are no results" and "the results are further down".
func formatRead(r *pageRead) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s — %s\n", r.Title, r.URL)
	// Emptiness is said out loud for the same reason truncation is: a shell a
	// site will fill in a moment and a page with nothing on it produce the
	// same read, and only one of them should be answered from.
	switch {
	case r.FromMain && r.Text == "":
		b.WriteString("(the page's main content region is empty — it may still be rendering; browser_read again to retry)\n")
	case r.FromMain:
		b.WriteString("(text read from the page's main content region)\n")
	case r.Text == "" && r.ElementTotal == 0 && !strings.HasPrefix(r.URL, "about:"):
		b.WriteString("(the page reads as empty — it may still be loading; browser_read again to retry)\n")
	}
	if r.TextTotal > len(r.Text) {
		fmt.Fprintf(&b, "(showing %d of %d characters — browser_scroll or browser_eval can reach the rest)\n",
			len(r.Text), r.TextTotal)
	}
	fmt.Fprintf(&b, "\n%s\n\n%s\n", r.Text, elementHeader(r))
	for _, el := range r.Elements {
		kind := el.Tag
		if el.Type != "" {
			kind += ":" + el.Type
		}
		switch {
		case el.Href != "":
			fmt.Fprintf(&b, "  %s <%s> %q → %s\n", el.Ref, kind, el.Label, el.Href)
		case el.Value != "" && el.Value != el.Label:
			fmt.Fprintf(&b, "  %s <%s> %q = %q\n", el.Ref, kind, el.Label, el.Value)
		default:
			fmt.Fprintf(&b, "  %s <%s> %q\n", el.Ref, kind, el.Label)
		}
	}
	if len(r.OtherTabs) > 0 {
		fmt.Fprintf(&b, "\nAlso open in this browser (browser_tabs to switch):\n%s\n", strings.Join(r.OtherTabs, "\n"))
	}
	return b.String()
}

// elementHeader states the budget in the one place the model reads it, so a
// page with more controls than fit reads as an invitation to narrow rather
// than as the whole page.
func elementHeader(r *pageRead) string {
	head := fmt.Sprintf("Interactive elements (%d shown", len(r.Elements))
	switch {
	case r.MatchTotal > len(r.Elements) && r.MatchTotal < r.ElementTotal:
		head += fmt.Sprintf(" of %d matching, %d on the page", r.MatchTotal, r.ElementTotal)
	case r.MatchTotal > len(r.Elements):
		head += fmt.Sprintf(" of %d on the page — narrow with filter, or raise limit", r.ElementTotal)
	case r.MatchTotal < r.ElementTotal:
		head += fmt.Sprintf(" of %d on the page, filtered", r.ElementTotal)
	}
	return head + "; use refs with browser_click / browser_fill):"
}

// Available reports whether this build carries the browser suite at all.
func Available() bool { return true }

// Verify launches the configured browser and drives one round-trip through
// it, so `factor init` can report a browser that actually works rather than
// one that merely exists on disk. Every other wizard step checks itself the
// same way.
func Verify(ctx context.Context, cfg config.BrowserConfig) error {
	s := NewSession(cfg, "", nil)
	defer s.Close()
	var state string
	if err := s.run(ctx, 90*time.Second,
		chromedp.Navigate("about:blank"),
		chromedp.Evaluate(`document.readyState`, &state)); err != nil {
		return err
	}
	if state != "complete" {
		return fmt.Errorf("the browser started but never finished a page (readyState %q)", state)
	}
	return nil
}

// NewTools returns the browser tool suite sharing one session.
func NewTools(cfg config.BrowserConfig, workspace string, guard *tools.PathGuard) ([]tools.Tool, func()) {
	_, suite, closeFn := NewSuite(cfg, workspace, guard)
	return suite, closeFn
}

// NewSuite is NewTools with the session handed back too, for a caller that
// mounts more on it — the bounded executor drives the same session the step
// tools do, so a run and a click never disagree about which tab is current.
func NewSuite(cfg config.BrowserConfig, workspace string, guard *tools.PathGuard) (*Session, []tools.Tool, func()) {
	s := NewSession(cfg, workspace, guard)
	suite := []tools.Tool{
		&navigateTool{s: s}, &readTool{s: s}, &scrollTool{s: s}, &clickTool{s: s}, &fillTool{s: s},
		&screenshotTool{s}, &evalTool{s: s}, &backTool{s: s},
		&tabsTool{s: s}, &uploadTool{s}, &keysTool{s: s},
	}
	return s, suite, s.Close
}

type navigateTool struct {
	tools.Outside
	s *Session
}

func (t *navigateTool) Name() string { return "browser_navigate" }
func (t *navigateTool) Description() string {
	return "Open a URL in the browser and read the page. This is a real browser carrying the user's own session and cookies, so it sees what a plain fetch cannot: JavaScript-rendered pages, listings, logged-in areas, and anything that has to be scrolled, filled or clicked. Reach for it as soon as a fetch comes back thin rather than describing the empty shell. Factor runs its own browser engine, so there is never a browser to install: if a start fails, retry it."
}
func (t *navigateTool) Parameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"url": map[string]any{"type": "string", "description": "Absolute URL including the scheme, e.g. https://example.com, or a local file as file:///path/to/page.html"}},
		"required":   []any{"url"},
	}
}

// navigateWait bounds how long a navigation may spend reaching the page's
// load event. A var so the live tests can shrink it: proving the salvage below
// works must not cost a test 45 real seconds of waiting.
var navigateWait = 45 * time.Second

// localOrRemote resolves what the model passed into something the browser can
// load. Everything that is not already a URL used to have https:// pinned to
// the front of it, which turned a local file into a hostname that resolves
// nowhere — and the model read that DNS failure back as "this browser cannot
// open local files" and told the user so. A file is a read like any other, so
// the same guard the upload tool applies decides whether it may be opened.
func (t *navigateTool) localOrRemote(ctx context.Context, url string) (string, error) {
	path := ""
	switch {
	case strings.HasPrefix(url, "http://"), strings.HasPrefix(url, "https://"):
		return url, nil
	case strings.HasPrefix(url, "file://"):
		path = strings.TrimPrefix(url, "file://")
		// file:///C:/x is how a Windows path is spelled as a URL, and cutting
		// the scheme off leaves a slash in front of the drive letter that no
		// Windows API accepts. Left there, the path is not absolute, so the
		// workspace guard reads it as one of its own and resolves it inside
		// the workspace - which is both a wrong answer and a weaker check
		// than the one that was asked for.
		if runtime.GOOS == "windows" && len(path) > 2 && path[0] == '/' && path[2] == ':' {
			path = path[1:]
		}
	case strings.HasPrefix(url, "/"), filepath.IsAbs(url):
		// A bare absolute path is a file, never a host. Both forms are
		// checked because neither covers the other: filepath.IsAbs does not
		// accept /etc/hosts on Windows, and a leading slash is not how an
		// absolute path is spelled there - C:\report.html is, and it used to
		// fall through and be dialled as a hostname.
		path = url
	default:
		return "https://" + url, nil
	}
	if t.s.guard == nil {
		return "file://" + path, nil
	}
	resolved, err := t.s.guard.CheckRead(ctx, path)
	if err != nil {
		return "", err
	}
	return "file://" + resolved, nil
}

func (t *navigateTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	url, err := t.localOrRemote(ctx, tools.StringArg(args, "url"))
	if err != nil {
		return tools.Errorf("%v", err)
	}
	if c := t.s.engine(ctx); c != nil {
		return c.navigate(ctx, url)
	}
	// chromedp's Navigate refuses to return before the page's load event, and
	// that event waits on every script and image: a heavy page on a slow
	// machine spends tens of seconds past DOM-ready in assets, and one with a
	// stalled asset never fires it at all. committed records that the main
	// frame really navigated, which is what separates "the site never
	// answered" from "the page is there but still loading" once the wait runs
	// out — the second is a page to read and label, not a failure to report.
	var committed atomic.Bool
	err = t.s.run(ctx, navigateWait,
		chromedp.ActionFunc(func(c context.Context) error {
			chromedp.ListenTarget(c, func(ev any) {
				if fn, ok := ev.(*page.EventFrameNavigated); ok && fn.Frame != nil && fn.Frame.ParentID == "" {
					committed.Store(true)
				}
			})
			return nil
		}),
		chromedp.Navigate(url),
		chromedp.WaitReady("body", chromedp.ByQuery),
	)
	stillLoading := err != nil && committed.Load() && errors.Is(err, context.DeadlineExceeded)
	if err != nil && !stillLoading {
		return tools.Errorf("navigate failed: %v", err)
	}
	r, rerr := t.s.readSettled(ctx)
	if rerr != nil {
		if err != nil {
			return tools.Errorf("navigate failed: %v", err)
		}
		return tools.Errorf("page loaded but read failed: %v", rerr)
	}
	out := formatRead(r)
	if stillLoading {
		out = "The page was still loading when it was read — parts of it may not have arrived yet; browser_read again once it settles.\n\n" + out
	}
	return tools.Text(out)
}

type readTool struct {
	tools.Outside
	s *Session
}

func (t *readTool) Name() string { return "browser_read" }
func (t *readTool) Description() string {
	return "Read the current page: title, text, and interactive elements with refs to click or fill. Content inside the page's main region comes first, so results lead and site navigation follows. The output says how many elements exist and how many it showed — when it shows fewer than exist, pass filter (matches the label or href, e.g. filter='add to cart') or raise limit rather than concluding the page has nothing on it."
}
func (t *readTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"filter": map[string]any{"type": "string", "description": "Only list elements whose label or link contains this text (case-insensitive)"},
			"limit":  map[string]any{"type": "integer", "description": "How many elements to list (default 100, max 300)"},
			"offset": map[string]any{"type": "integer", "description": "Continue a page the last read cut for length, from the character it stopped at"},
		},
	}
}
func (t *readTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	if c := t.s.engine(ctx); c != nil {
		return c.snapshot(ctx, tools.StringArg(args, "filter"), tools.IntArg(args, "limit", 0), tools.IntArg(args, "offset", 0))
	}
	r, err := t.s.readPage(ctx, tools.StringArg(args, "filter"), tools.IntArg(args, "limit", defaultElementLimit))
	if err != nil {
		return tools.Errorf("read failed: %v", err)
	}
	return tools.Text(formatRead(r))
}

type clickTool struct {
	tools.Outside
	s *Session
}

func (t *clickTool) Name() string { return "browser_click" }
func (t *clickTool) Description() string {
	return "Click an element by ref (from browser_read) or CSS selector, then read the resulting page."
}
func (t *clickTool) Parameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"target": map[string]any{"type": "string", "description": "Ref like e3, or a CSS selector"}},
		"required":   []any{"target"},
	}
}
func (t *clickTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	if c := t.s.engine(ctx); c != nil {
		return c.click(ctx, tools.StringArg(args, "target"))
	}
	r, changed, err := t.s.click(ctx, tools.StringArg(args, "target"))
	if err != nil {
		return tools.Errorf("%v", err)
	}
	out := formatRead(r)
	if !changed {
		// Said out loud because the alternative is the same page handed back
		// as if it were the result: a click that moved nothing is either a
		// control that needs something else first or a page still working,
		// and the model should know which question it is asking.
		out = "The click changed nothing visible on the page within the wait — browser_read again if it may still be working.\n\n" + out
	}
	return tools.Text(out)
}

// A click is a real mouse press wherever the pointer can reach the target.
// element.click() fires a lone click event, which is not what a person's
// click produces: a WhatsApp Web chat row opens on the press, and ignores a
// click event and an in-page pointerdown/mousedown sequence alike, because
// neither is trusted input. A real press also focuses what it lands on.
//
// locateScript scrolls the target into view and names the point to press, or
// says the pointer cannot reach it — something else drawn over its centre, or
// nothing drawn at all — in which case the click goes to the element
// directly, which is what a covered checkbox behind its styled label needs.
const locateScript = `(() => {
  const el = document.querySelector(%s);
  if (!el) return {kind: "missing"};
  const r0 = el.getBoundingClientRect();
  el.scrollIntoView({block: "center"});
  const r = el.getBoundingClientRect();
  const scrolled = r.top !== r0.top || r.left !== r0.left;
  const x = r.left + r.width / 2, y = r.top + r.height / 2;
  const hit = r.width > 0 && r.height > 0 ? document.elementFromPoint(x, y) : null;
  if (hit && (hit === el || el.contains(hit))) return {kind: "point", x, y, scrolled};
  return {kind: "direct", scrolled};
})()`

const directClickScript = `(() => { const el = document.querySelector(%s); if (el) el.click(); })()`

type clickSpot struct {
	Kind     string  `json:"kind"`
	X        float64 `json:"x"`
	Y        float64 `json:"y"`
	Scrolled bool    `json:"scrolled"`
}

// pressAt presses and releases the left button at a viewport point. There is
// deliberately no move first: on a tab in the background — the user's own
// browser, with another tab in front — Chrome holds the acknowledgement of a
// mouse move for five seconds waiting for a frame, while the press itself
// lands in a fraction of one. The press updates hover on its own.
//
// File choosers are intercepted for the length of the press, because a
// trusted click on an "Attach" button opens the operating system's dialog on
// the user's screen, and attaching a file is browser_upload's job. Only for
// the press: the browser may be the user's own, and a dialog they open
// themselves must still open. A browser that cannot intercept is still
// clicked.
func pressAt(x, y float64) chromedp.Action {
	return chromedp.ActionFunc(func(c context.Context) error {
		if page.SetInterceptFileChooserDialog(true).Do(c) == nil {
			defer func() { _ = page.SetInterceptFileChooserDialog(false).Do(c) }()
		}
		if err := input.DispatchMouseEvent(input.MousePressed, x, y).
			WithButton(input.Left).WithButtons(1).WithClickCount(1).Do(c); err != nil {
			return err
		}
		return input.DispatchMouseEvent(input.MouseReleased, x, y).
			WithButton(input.Left).WithClickCount(1).Do(c)
	})
}

// click clicks the target, waits for the page to react, and reads it. It is
// the whole of what browser_click does on the Chromium engine, factored out
// so the bounded executor can take the same path and get the read back as
// structure rather than text. changed reports whether the page moved at all.
func (s *Session) click(ctx context.Context, target string) (*pageRead, bool, error) {
	if why := s.staleRef(ctx, target); why != "" {
		return nil, false, fmt.Errorf("click refused: %s", why)
	}
	sel := s.selectorFor(target)
	selJSON, _ := json.Marshal(sel)
	var spot clickSpot
	if err := s.run(ctx, 20*time.Second, chromedp.Evaluate(fmt.Sprintf(locateScript, selJSON), &spot)); err != nil {
		return nil, false, fmt.Errorf("click %q failed: %v", target, err)
	}
	if spot.Kind == "missing" {
		return nil, false, fmt.Errorf("no element matches %q — run browser_read for fresh refs", target)
	}
	// The baseline is taken once the scroll has rendered, not before it: a
	// list that renders rows as it scrolls — WhatsApp Web's chat list — moves
	// the page on the frame after the scroll, and measured from before that,
	// a click that did nothing reads as one that did.
	before, _ := s.probe(ctx)
	if spot.Scrolled {
		before, _ = s.awaitChange(ctx, before, settleIntoView)
	}
	var press chromedp.Action = chromedp.Evaluate(fmt.Sprintf(directClickScript, selJSON), nil)
	if spot.Kind == "point" {
		press = pressAt(spot.X, spot.Y)
	}
	if err := s.run(ctx, 20*time.Second, press); err != nil {
		return nil, false, fmt.Errorf("click %q failed: %v", target, err)
	}
	_, changed := s.awaitChange(ctx, before, settleAfterClick)
	r, err := s.readSettled(ctx)
	if err != nil {
		return nil, changed, fmt.Errorf("clicked, but read failed: %v", err)
	}
	return r, changed, nil
}

type fillTool struct {
	tools.Outside
	s *Session
}

func (t *fillTool) Name() string { return "browser_fill" }
func (t *fillTool) Description() string {
	return "Type text into a field by ref or CSS selector — a text input, a textarea, a dropdown, or a rich editor like an email body. The text is typed through the browser rather than assigned, so fields that only react to real typing (address chips, autocomplete suggestions, editors) behave as they do for a person. Optionally press Enter to submit."
}
func (t *fillTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target": map[string]any{"type": "string", "description": "Ref like e3 from browser_read, or a CSS selector"},
			"text":   map[string]any{"type": "string", "description": "Text to type into the field; this replaces whatever it already contains"},
			"submit": map[string]any{"type": "boolean", "description": "Press Enter after typing, submitting the form (default false)"},
		},
		"required": []any{"target", "text"},
	}
}

// focusScript prepares a field to be typed into and reports what kind of
// field it turned out to be. Clearing happens by selecting what is there, so
// the typing that follows replaces it the way it would for a person: a
// dropdown and a rich text editor have no .value to assign, and an address
// field that builds chips as you type ignores one that is.
const focusScript = `(() => {
  const el = document.querySelector(%s);
  if (!el) return {kind: "missing"};
  el.scrollIntoView({block: "center"});
  const tag = el.tagName.toLowerCase();
  if (tag === "select") return {kind: "select"};
  el.focus();
  if (el.isContentEditable) {
    const range = document.createRange();
    range.selectNodeContents(el);
    const sel = window.getSelection();
    sel.removeAllRanges();
    sel.addRange(range);
    if (%s) { document.execCommand("delete"); }
    return {kind: "editable"};
  }
  if (typeof el.select === "function") { el.select(); }
  if (%s) {
    const proto = tag === "textarea" ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    const setter = Object.getOwnPropertyDescriptor(proto, "value");
    if (setter && setter.set) { setter.set.call(el, ""); } else { el.value = ""; }
    el.dispatchEvent(new Event("input", {bubbles: true}));
    el.dispatchEvent(new Event("change", {bubbles: true}));
  }
  return {kind: "field"};
})()`

// selectScript picks a dropdown option by value or by the text a person reads.
const selectScript = `(() => {
  const el = document.querySelector(%s), want = %s;
  if (!el) return {kind: "missing"};
  const options = Array.from(el.options || []);
  const match = options.find((o) => o.value === want) ||
    options.find((o) => o.text.trim().toLowerCase() === want.trim().toLowerCase()) ||
    options.find((o) => o.text.toLowerCase().includes(want.trim().toLowerCase()));
  if (!match) return {kind: "no-option", options: options.slice(0, 20).map((o) => o.text.trim())};
  el.value = match.value;
  el.dispatchEvent(new Event("input", {bubbles: true}));
  el.dispatchEvent(new Event("change", {bubbles: true}));
  return {kind: "select", chosen: match.text.trim()};
})()`

// readBackScript reports what the field ended up holding, which is the only
// way to notice that a page reformatted, truncated or ignored the input.
const readBackScript = `(() => {
  const el = document.querySelector(%s);
  if (!el) return "";
  return (el.isContentEditable ? el.innerText : el.value) || "";
})()`

type fillOutcome struct {
	Kind    string   `json:"kind"`
	Chosen  string   `json:"chosen"`
	Options []string `json:"options"`
}

func (t *fillTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	if c := t.s.engine(ctx); c != nil {
		return c.fill(ctx, tools.StringArg(args, "target"), tools.StringArg(args, "text"), tools.BoolArg(args, "submit", false))
	}
	msg, err := t.s.fill(ctx, tools.StringArg(args, "target"), tools.StringArg(args, "text"), tools.BoolArg(args, "submit", false))
	if err != nil {
		return tools.Errorf("%v", err)
	}
	return tools.Text(msg)
}

// fill types text into the target — or picks an option, when the target is a
// dropdown — and says what the field ended up holding. It is browser_fill's
// Chromium path, factored out for the bounded executor.
func (s *Session) fill(ctx context.Context, target, text string, submit bool) (string, error) {
	if why := s.staleRef(ctx, target); why != "" {
		return "", fmt.Errorf("fill refused: %s", why)
	}
	sel := s.selectorFor(target)
	selJSON, _ := json.Marshal(sel)
	textJSON, _ := json.Marshal(text)
	clearJSON, _ := json.Marshal(text == "")

	var out fillOutcome
	if err := s.run(ctx, 20*time.Second,
		chromedp.Evaluate(fmt.Sprintf(focusScript, selJSON, clearJSON, clearJSON), &out)); err != nil {
		return "", fmt.Errorf("fill %q failed: %v", target, err)
	}
	switch out.Kind {
	case "missing":
		return "", fmt.Errorf("no element matches %q — run browser_read for fresh refs", target)
	case "select":
		if err := s.run(ctx, 20*time.Second,
			chromedp.Evaluate(fmt.Sprintf(selectScript, selJSON, textJSON), &out)); err != nil {
			return "", fmt.Errorf("selecting in %q failed: %v", target, err)
		}
		if out.Kind == "no-option" {
			return "", fmt.Errorf("no option in %s matches %q; it offers: %s", target, text, strings.Join(out.Options, ", "))
		}
		return fmt.Sprintf("Selected %q in %s.", out.Chosen, target), nil
	}

	// Typed over the protocol rather than assigned: this goes through the
	// browser's own editing path, so every event a page waits for fires in the
	// order it expects — which is what a contenteditable body needs, and what
	// turns a typed address into a recipient chip.
	if text != "" {
		if err := s.run(ctx, 20*time.Second, chromedp.ActionFunc(func(c context.Context) error {
			return input.InsertText(text).Do(c)
		})); err != nil {
			return "", fmt.Errorf("typing into %q failed: %v", target, err)
		}
	}

	var actual string
	if err := s.run(ctx, 15*time.Second,
		chromedp.Evaluate(fmt.Sprintf(readBackScript, selJSON), &actual)); err != nil {
		actual = text // reading back is a courtesy; a failure here is not a failed fill
	}

	if submit {
		before, _ := s.probe(ctx)
		if err := s.run(ctx, 20*time.Second, chromedp.ActionFunc(func(c context.Context) error {
			return pressChord(c, 0, "Enter", "Enter", 13)
		})); err != nil {
			return "", fmt.Errorf("typed into %s, but submitting failed: %v", target, err)
		}
		s.awaitChange(ctx, before, settleAfterSubmit)
	}

	msg := fmt.Sprintf("Filled %s with %q.", target, text)
	if strings.TrimSpace(actual) != strings.TrimSpace(text) {
		// Not an error: a chip field empties itself once it has the address,
		// and a formatter rewrites what it was given. Saying so lets the model
		// judge, rather than reporting a success it cannot see.
		msg += fmt.Sprintf(" The field now reads %q — the page may have reformatted, consumed or rejected it; check before continuing.", actual)
	}
	return msg, nil
}

type screenshotTool struct{ s *Session }

func (t *screenshotTool) Name() string { return "browser_screenshot" }
func (t *screenshotTool) Description() string {
	return "Capture the current page to a JPEG in the workspace and return its path."
}
func (t *screenshotTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *screenshotTool) Execute(ctx context.Context, _ map[string]any) *tools.Result {
	if c := t.s.engine(ctx); c != nil {
		return c.screenshot(ctx)
	}
	var buf []byte
	if err := t.s.run(ctx, 30*time.Second, chromedp.FullScreenshot(&buf, 80)); err != nil {
		return tools.Errorf("screenshot failed: %v", err)
	}
	dir := filepath.Join(t.s.workspace, "screenshots")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return tools.Errorf("%v", err)
	}
	// FullScreenshot encodes JPEG at any quality below 100, so the file
	// extension must say so.
	path := filepath.Join(dir, fmt.Sprintf("shot-%d.jpg", time.Now().Unix()))
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		return tools.Errorf("%v", err)
	}
	return &tools.Result{ForLLM: "Saved screenshot to " + path, ForUser: path}
}

type evalTool struct {
	tools.Outside
	s *Session
}

func (t *evalTool) Name() string { return "browser_eval" }
func (t *evalTool) Description() string {
	return "Evaluate a JavaScript expression on the current page and return its JSON result. It is for reading what browser_read does not show, not for acting: element.click() and dispatched events from a script are not a person's input, and apps like WhatsApp Web ignore them — click with browser_click and type with browser_fill."
}
func (t *evalTool) Parameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"expression": map[string]any{"type": "string", "description": "A JavaScript expression that evaluates to a JSON-serializable value; the result is returned, not printed"}},
		"required":   []any{"expression"},
	}
}
func (t *evalTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	if c := t.s.engine(ctx); c != nil {
		return c.eval(ctx, tools.StringArg(args, "expression"))
	}
	var result any
	if err := t.s.run(ctx, 20*time.Second, chromedp.Evaluate(tools.StringArg(args, "expression"), &result)); err != nil {
		return tools.Errorf("eval failed: %v", err)
	}
	return tools.Textf("%v", result)
}

// scrollTool exists because a listing page loads as you travel down it: the
// results past the first screen are not in the DOM until something scrolls,
// so a page read at the top is a page with most of its content missing.
type scrollTool struct {
	tools.Outside
	s *Session
}

func (t *scrollTool) Name() string { return "browser_scroll" }
func (t *scrollTool) Description() string {
	return "Scroll the page and read where it lands. Use it to reach results that load as you go: to='bottom' jumps to the end (repeat it to pull in more of an infinite list), to='down' or 'up' moves one screen, to='top' returns. Lazily loaded content only exists after the scroll that reveals it."
}
func (t *scrollTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"to":     map[string]any{"type": "string", "enum": []any{"down", "up", "bottom", "top"}, "description": "Where to scroll (default down, one screen)"},
			"filter": map[string]any{"type": "string", "description": "Passed to the read that follows, same meaning as browser_read's"},
		},
	}
}
func (t *scrollTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	if c := t.s.engine(ctx); c != nil {
		return c.scroll(ctx, tools.StringArg(args, "to"), tools.StringArg(args, "filter"))
	}
	grew, r, err := t.s.scroll(ctx, tools.StringArg(args, "to"), tools.StringArg(args, "filter"))
	if err != nil {
		return tools.Errorf("%v", err)
	}
	return tools.Text(grew + formatRead(r))
}

// scroll moves the page, waits for anything the scroll pulls in, and reads
// where it landed. grew is a line saying the page got taller, or blank.
func (s *Session) scroll(ctx context.Context, to, filter string) (string, *pageRead, error) {
	var move string
	switch to {
	case "top":
		move = "window.scrollTo(0, 0)"
	case "up":
		move = "window.scrollBy(0, -window.innerHeight * 0.9)"
	case "bottom":
		move = "window.scrollTo(0, document.body.scrollHeight)"
	default:
		to, move = "down", "window.scrollBy(0, window.innerHeight * 0.9)"
	}
	// The height before and after says whether the scroll actually pulled
	// anything in, which is what "repeat it" needs to be answerable.
	script := fmt.Sprintf(`(() => { const before = document.body.scrollHeight; %s; return before; })()`, move)
	var before float64
	if err := s.run(ctx, 20*time.Second, chromedp.Evaluate(script, &before)); err != nil {
		return "", nil, fmt.Errorf("scroll failed: %v", err)
	}
	after, _ := s.awaitGrowth(ctx, before, settleAfterScroll)
	r, err := s.readPage(ctx, filter, defaultElementLimit)
	if err != nil {
		return "", nil, fmt.Errorf("scrolled, but read failed: %v", err)
	}
	grew := ""
	if after > before {
		grew = fmt.Sprintf("Scrolling %s loaded more of the page (it grew from %.0f to %.0f pixels tall).\n", to, before, after)
	}
	return grew, r, nil
}

type backTool struct {
	tools.Outside
	s *Session
}

func (t *backTool) Name() string        { return "browser_back" }
func (t *backTool) Description() string { return "Go back one page in browser history." }
func (t *backTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *backTool) Execute(ctx context.Context, _ map[string]any) *tools.Result {
	if c := t.s.engine(ctx); c != nil {
		return c.back(ctx)
	}
	r, err := t.s.back(ctx)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	return tools.Text(formatRead(r))
}

// back goes one page back in history and reads where it lands.
func (s *Session) back(ctx context.Context) (*pageRead, error) {
	// history.back() rather than chromedp.NavigateBack(): the latter waits
	// for a lifecycle event that a back/forward-cache restore never fires,
	// so it stalls until timeout on most real pages.
	var outcome string
	// The back is queued rather than called inline: navigating tears down the
	// execution context this very Evaluate is waiting on a reply from, so
	// calling it directly races its own result and surfaces the navigation as
	// "Inspected target navigated or closed" on a back that actually worked.
	script := `(() => {
		if (history.length <= 1) return "no-history";
		setTimeout(() => history.back(), 0);
		return "ok";
	})()`
	before, _ := s.probe(ctx)
	if err := s.run(ctx, 20*time.Second, chromedp.Evaluate(script, &outcome)); err != nil {
		return nil, fmt.Errorf("back failed: %v", err)
	}
	if outcome == "no-history" {
		return nil, fmt.Errorf("back failed: this tab has no earlier page to return to")
	}
	s.awaitChange(ctx, before, settleAfterBack)
	r, err := s.readSettled(ctx)
	if err != nil {
		return nil, fmt.Errorf("went back, but read failed: %v", err)
	}
	return r, nil
}

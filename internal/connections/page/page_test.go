package page

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/network"
	cdppage "github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/connections/doortest"
	"github.com/cyqlelabs/factor/internal/rendezvous"
	"github.com/cyqlelabs/factor/internal/tools"
)

var (
	built    = filepath.Join(os.TempDir(), "factor-page-test")
	buildOne sync.Once
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "factor-page-test-")
	if err != nil {
		panic(err)
	}
	built = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// site is the page as it is served.
func site(t *testing.T) http.Handler {
	t.Helper()
	t.Parallel()
	if testing.Short() {
		t.Skip("builds the page")
	}
	buildOne.Do(func() {
		if out, err := exec.Command("go", "run", "./make", "-out", built).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	})
	h, err := Handler(built)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestServing(t *testing.T) {
	h := site(t)
	if _, err := Handler(t.TempDir()); err == nil {
		t.Error("served an empty folder")
	}
	get := func(path string, zipped bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if zipped {
			r.Header.Set("Accept-Encoding", "br, gzip")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	index := get("/", false)
	if index.Code != 200 || index.Header().Get("Cache-Control") != "no-cache" ||
		index.Header().Get("Content-Security-Policy") != "frame-ancestors 'none'" || index.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("the page comes as %d with %v", index.Code, index.Header())
	}
	files, _ := filepath.Glob(filepath.Join(built, "client-*.wasm"))
	wasm := get("/"+filepath.Base(files[0]), true)
	if wasm.Code != 200 || wasm.Header().Get("Content-Type") != "application/wasm" || wasm.Header().Get("Content-Encoding") != "gzip" ||
		!strings.Contains(wasm.Header().Get("Cache-Control"), "immutable") {
		t.Errorf("the client comes as %d with %v", wasm.Code, wasm.Header())
	}
	if plain := get("/"+filepath.Base(files[0]), false); plain.Header().Get("Content-Encoding") != "" || plain.Body.Len() <= wasm.Body.Len() {
		t.Error("compressed for a browser that did not ask")
	}
	for _, path := range []string{"/../page.go", "/nothing.js", "/index.html.gz", "/.."} {
		if w := get(path, false); w.Code != 404 && path != "/.." {
			t.Errorf("%s answers %d", path, w.Code)
		}
	}
	post := httptest.NewRecorder()
	h.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/", nil))
	if post.Code != 404 {
		t.Errorf("a POST answers %d", post.Code)
	}
}

// phone is a browser on a page.
type phone struct {
	t   *testing.T
	ctx context.Context
	at  string
}

func newPhone(t *testing.T, at string) *phone {
	t.Helper()
	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.Flag("headless", "new"), chromedp.NoSandbox, chromedp.DisableGPU,
		chromedp.Flag("disable-dev-shm-usage", true), chromedp.WindowSize(390, 844))
	ctx, stop := chromedp.NewExecAllocator(context.Background(), opts...)
	t.Cleanup(stop)
	ctx, stop = chromedp.NewContext(ctx)
	t.Cleanup(stop)
	if err := chromedp.Run(ctx); err != nil {
		if errors.Is(err, exec.ErrNotFound) && os.Getenv("CI") == "" {
			t.Skip("no Chrome here")
		}
		t.Fatal(err)
	}
	chromedp.ListenTarget(ctx, func(ev any) {
		switch ev := ev.(type) {
		case *runtime.EventConsoleAPICalled:
			for _, a := range ev.Args {
				t.Logf("console: %s %s", a.Value, a.Description)
			}
		case *runtime.EventExceptionThrown:
			t.Logf("thrown: %s", ev.ExceptionDetails.Error())
		case *log.EventEntryAdded:
			t.Logf("browser: %s %s", ev.Entry.Text, ev.Entry.URL)
		}
	})
	p := &phone{t: t, ctx: ctx, at: strings.Replace(at, "ws", "http", 1)}
	p.run("focus", emulation.SetFocusEmulationEnabled(true))
	return p
}

func (p *phone) run(what string, actions ...chromedp.Action) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
	defer cancel()
	if err := chromedp.Run(ctx, actions...); err != nil {
		var text string
		_ = chromedp.Run(p.ctx, chromedp.Evaluate(`document.body.innerText`, &text))
		p.t.Fatalf("%s: %v\nthe page says: %s", what, err, text)
	}
}

// first has every page opened from here on run js before anything else.
func (p *phone) first(what, js string) {
	p.t.Helper()
	p.run(what, chromedp.ActionFunc(func(ctx context.Context) error {
		_, err := cdppage.AddScriptToEvaluateOnNewDocument(js).Do(ctx)
		return err
	}))
}

// open taps a link.
func (p *phone) open(fragment string) {
	p.t.Helper()
	p.run("open "+fragment, chromedp.Navigate("about:blank"), chromedp.Navigate(p.at+"/"+fragment))
}

func (p *phone) eval(js string) (out any) {
	p.t.Helper()
	p.run(js, chromedp.Evaluate(js, &out, func(e *runtime.EvaluateParams) *runtime.EvaluateParams { return e.WithAwaitPromise(true) }))
	return out
}

// sees waits for the page to say something, and returns all it says.
func (p *phone) sees(text string) (all string) {
	p.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		// It may be between two pages.
		if chromedp.Run(p.ctx, chromedp.Evaluate(`document.body.innerText`, &all)) == nil && strings.Contains(all, text) {
			return all
		}
	}
	p.t.Fatalf("waiting for %q, the page says: %s", text, all)
	return ""
}

func named(label string) string {
	return `//button[starts-with(normalize-space(.), "` + label + `")]`
}

// taps presses a button, once it can be.
func (p *phone) taps(label string) {
	p.t.Helper()
	p.run("tap "+label, chromedp.WaitEnabled(named(label)), chromedp.Click(named(label)))
}

const tag = "k3v9q2m7xd"

// connects an app to a Factor by link.
func (p *phone) connects(d *doortest.Door, tag, app string) {
	p.t.Helper()
	code, asked := d.Code()
	p.open("#" + tag + "-" + code + "/" + url.PathEscape(app))
	p.sees("Connect " + app + " to your Factor?")
	p.taps("Connect")
	var a doortest.Asked
	select {
	case a = <-asked:
	case <-time.After(20 * time.Second):
		p.t.Fatalf("nobody knocked; the page says: %s", p.sees(""))
	}
	p.sees(a.Number)
	a.Let <- true
	p.sees(app + " is connected to")
}

func TestThePage(t *testing.T) {
	h := site(t)
	d := doortest.New(t, "Office", h)
	p := newPhone(t, d.Rendezvous)

	p.open("")
	p.sees("Connect an app to your Factor")
	p.open("#" + tag + "/hi")
	if got := p.sees("not connected to that Factor"); strings.Contains(got, "Send") {
		t.Error("a link with an unknown tag can be sent")
	}
	p.connects(d, tag, "Claude")
	p.sees("It may ask, search the web and keep a memory of its own, until ")

	// What it asks leaves the address at once, and nothing is sent before a press.
	var got []string
	d.Answer(func(_ context.Context, rt agent.RemoteTurn) (string, error) {
		got = append(got, rt.Content)
		return "<b>4.217,35 €</b><img src=x onerror=alert(1)>", nil
	})
	p.open("#" + tag + "/How%20much%20did%20we%20invoice%3F%0A100%25%20sure%2C%20100%%20%3Cb%3Ebold%3C/b%3E")
	p.sees("Send this to Office?")
	if all := p.sees("To Office, as Claude, who may ask"); !strings.Contains(all, "How much did we invoice?\n100% sure, 100% <b>bold</b>") {
		t.Errorf("the page shows %q", all)
	}
	if at := p.eval(`location.href`); at != p.at+"/" {
		t.Errorf("the address still holds %v", at)
	}
	p.taps("Send")
	if all := p.sees("Office answered"); !strings.Contains(all, "<b>4.217,35 €</b><img src=x onerror=alert(1)>") {
		t.Errorf("the answer is shown as %q", all)
	}
	if len(got) != 1 || got[0] != "How much did we invoice?\n100% sure, 100% <b>bold</b>" {
		t.Errorf("the Factor got %q", got)
	}
	p.eval(`navigator.clipboard.writeText = (text) => { globalThis.copied = text; return Promise.resolve() }; 0`)
	p.taps("Copy for Claude")
	p.sees("Copied")
	if copied := p.eval(`copied`).(string); !strings.HasPrefix(copied, "<b>4.217,35 €</b>") || !strings.Contains(copied, p.at+"/#"+tag+"/<request>") {
		t.Errorf("copied %q", copied)
	}

	// A key that could be taken out of the browser is no key at all.
	p.eval(`(() => { const make = crypto.subtle.generateKey.bind(crypto.subtle); crypto.subtle.generateKey = (how, _, uses) => make(how, true, uses) })()`)
	code, asked := d.Code()
	p.eval(`location.hash = "#abcdefghij-` + code + `/ChatGPT"; 0`)
	p.sees("Connect ChatGPT to your Factor?")
	p.taps("Connect")
	p.sees("would let a page copy the key")
	if len(asked) > 0 {
		t.Error("it knocked with a key that can be exported")
	}
}

// A request can end in a question, and the page can be closed while it waits for the
// user at either end.
func TestComingBack(t *testing.T) {
	h := site(t)
	d := doortest.New(t, "Office", h)
	p := newPhone(t, d.Rendezvous)

	// Left while the number is on screen, which is where the user has to leave it.
	code, asked := d.Code()
	link := "#" + tag + "-" + code + "/Claude"
	p.open(link)
	p.taps("Connect")
	a := <-asked
	p.sees(a.Number)
	p.open("")
	p.sees(a.Number)
	p.open(link)
	p.sees(a.Number)
	a.Let <- true
	p.sees("Claude is connected to Office")

	release := make(chan struct{})
	d.Answer(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		if rt.Content == "slow" {
			<-release
			return "done at last", nil
		}
		first, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "Which year?", Options: []string{"2025", "2026"}})
		if err != nil {
			return "", err
		}
		second, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "Which client?"})
		return first.Text + " for " + second.Text, err
	})
	p.open("#" + tag + "/sum%20it%20up")
	p.taps("Send")
	p.sees("Which year?")
	p.taps("2026")
	p.sees("Which client?")
	p.run("write the answer", chromedp.SendKeys(`textarea`, "Acme"))
	p.taps("Send this answer")
	p.sees("2026 for Acme")

	p.open("#" + tag + "/slow")
	p.taps("Send")
	p.sees("Office is working on it")
	p.open("")
	p.sees("Office is working on it")
	p.open("#" + tag + "/another")
	p.sees("Your last request is not finished")
	p.taps("Go to the last request")
	close(release)
	p.sees("done at last")
	p.taps("Go to your new request")
	p.sees("another")
	// The browser threw the page away with the request on screen.
	p.open("")
	p.sees("Send this to Office?")

	d.Remove("Claude")
	p.open("")
	p.sees("Office disconnected Claude")
	p.open("")
	p.sees("Connect an app to your Factor")
}

// What is sent is what was read, by somebody who had the time to.
func TestNothingIsSentUnread(t *testing.T) {
	h := site(t)
	d := doortest.New(t, "Office", h)
	p := newPhone(t, d.Rendezvous)
	p.connects(d, tag, "Claude")
	got := make(chan string, 4)
	d.Answer(func(_ context.Context, rt agent.RemoteTurn) (string, error) { got <- rt.Content; return "ok", nil })

	// Zero-width, a tag character, and one that turns the text around.
	p.open("#" + tag + "/" + url.PathEscape("pay\u200b the \U000E0061rent\u202e now"))
	p.sees("Left out 3 hidden characters")
	// A press that lands as the page appears was meant for whatever was there before.
	var x, y float64
	p.run("find Send", chromedp.Evaluate(`(() => { const r = document.querySelector("button.send").getBoundingClientRect(); return r.x + r.width / 2 })()`, &x),
		chromedp.Evaluate(`(() => { const r = document.querySelector("button.send").getBoundingClientRect(); return r.y + r.height / 2 })()`, &y),
		chromedp.Evaluate(`dispatchEvent(new Event("focus"))`, nil), chromedp.MouseClickXY(x, y))
	p.eval(`document.querySelector("button.send").disabled = false; document.querySelector("button.send").click()`)
	select {
	case text := <-got:
		t.Fatalf("sent %q at a tap nobody meant", text)
	case <-time.After(300 * time.Millisecond):
	}
	p.sees("Send this to Office?")
	time.Sleep(time.Second)
	p.taps("Send")
	p.sees("Office answered")
	if text := <-got; text != "pay the rent now" {
		t.Errorf("sent %q", text)
	}

	// Another page cannot hold this one in a frame.
	frame := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<p>around it</p><iframe src="` + p.at + "/#" + tag + `/pay"></iframe>`))
	}))
	defer frame.Close()
	p.run("a page around it", chromedp.Navigate(frame.URL))
	time.Sleep(500 * time.Millisecond)
	if in := p.eval(`frames[0].length + ":" + (() => { try { return frames[0].document.body.innerText } catch { return "closed" } })()`); in != "0:closed" {
		t.Errorf("the frame holds %v", in)
	}
}

// A Factor that took the name of one already here is told apart from it, and nothing
// is downloaded twice.
func TestTwoFactorsOfOneName(t *testing.T) {
	h := site(t)
	d := doortest.New(t, "Office", h)
	p := newPhone(t, d.Rendezvous)
	p.connects(d, tag, "Claude")

	var mu sync.Mutex
	var fetched []string
	chromedp.ListenTarget(p.ctx, func(ev any) {
		if r, ok := ev.(*network.EventResponseReceived); ok && !r.Response.FromDiskCache && strings.HasPrefix(r.Response.URL, "http") {
			mu.Lock()
			fetched = append(fetched, r.Response.URL)
			mu.Unlock()
		}
	})
	p.run("watch the network", network.Enable())
	p.connects(doortest.At(t, "office", d.Rendezvous), "abcdefghij", "ChatGPT")
	p.sees("This is not the office you connected on")
	p.open("#abcdefghij/hi")
	p.sees("It is another Factor with the same name")
	p.open("#" + tag + "/hi")
	if all := p.sees("Send this to Office?"); strings.Contains(all, "another Factor") {
		t.Errorf("the first one is called into question: %s", all)
	}
	mu.Lock()
	for _, url := range fetched {
		if strings.Contains(url, "client-") || strings.Contains(url, "page-") {
			t.Errorf("downloaded again: %s", url)
		}
	}
	if len(fetched) == 0 {
		t.Error("the network was not watched")
	}
	mu.Unlock()

	p.run("the way home", chromedp.Click(`header a`))
	p.sees("Your connections")
	p.taps("Disconnect")
	p.taps("Disconnect Claude? Press again")
	p.run("one connection is left", chromedp.Poll(`document.querySelectorAll("section h2").length === 2`, nil))
	if all := p.sees("office, as ChatGPT"); strings.Contains(all, "as Claude") {
		t.Errorf("still listed: %s", all)
	}
}

// The page can be somewhere else than the rendezvous, and is then tied to the one it
// was built for. Its browser has no WebRTC here, like an iPhone in Lockdown Mode.
func TestAPageOfItsOwn(t *testing.T) {
	site(t)
	var h http.Handler
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer elsewhere.Close()
	srv, err := rendezvous.New(rendezvous.Config{Data: filepath.Join(t.TempDir(), "store"), Create: true, WorkBits: 4, Pages: []string{elsewhere.URL}})
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(srv.Handler())
	defer relay.Close()
	d := doortest.At(t, "Office", strings.Replace(relay.URL, "http", "ws", 1))
	dir := t.TempDir()
	if out, err := exec.Command("go", "run", "./make", "-out", dir, "-rendezvous", d.Rendezvous).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if h, err = Handler(dir); err != nil {
		t.Fatal(err)
	}
	p := newPhone(t, elsewhere.URL)
	p.first("lockdown", `delete window.RTCPeerConnection`)
	p.connects(d, tag, "Claude")
	if got := p.eval(`fetch("` + strings.Replace(doortest.New(t, "Other").Rendezvous, "ws", "http", 1) + `").then(() => "reached", () => "blocked")`); got != "blocked" {
		t.Errorf("the page talks to other servers: %v", got)
	}
}

// Once the page has reached the Factor through the rendezvous, its requests go straight
// there.
func TestThePageGoesDirect(t *testing.T) {
	onNetwork(t)
	d := doortest.New(t, "Office", site(t))
	p := newPhone(t, d.Rendezvous)
	p.first("watch the connections", `window.direct = [];
			window.RTCPeerConnection = class extends RTCPeerConnection { constructor(...a) { super(...a); direct.push(this); } };
			window.received = async () => {
				let n = 0;
				for (const pc of direct) for (const s of (await pc.getStats()).values()) if (s.type === "data-channel") n += s.bytesReceived;
				return n;
			}`)
	p.connects(d, tag, "Claude")
	open := false
	for end := time.Now().Add(10 * time.Second); !open && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		open = p.eval(`direct.some((pc) => pc.connectionState === "connected")`).(bool)
	}
	if !open {
		t.Fatal("no direct path opened")
	}
	long := strings.Repeat("straight to you ", 200)
	p.eval(`location.hash = "#` + tag + `/` + url.PathEscape(long) + `"; 0`)
	p.sees("Send this to Office?")
	p.taps("Send")
	p.sees("you said straight to you")
	if got, _ := p.eval(`received()`).(float64); got < float64(len(long)) {
		t.Errorf("%v bytes of the answer came directly", got)
	}
}

// onNetwork skips a machine with no network at all: a direct path never uses loopback.
func onNetwork(t *testing.T) {
	t.Helper()
	all, _ := net.InterfaceAddrs()
	for _, a := range all {
		if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
			return
		}
	}
	t.Skip("this machine is on no network")
}

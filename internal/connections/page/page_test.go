package page

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"

	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/connections/doortest"
	"github.com/cyqlelabs/factor/internal/connections/page/phonetest"
	"github.com/cyqlelabs/factor/internal/rendezvous"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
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
	guarded(t, index.Result())
	known := httptest.NewRequest(http.MethodGet, "/", nil)
	known.Header.Set("If-None-Match", index.Header().Get("ETag"))
	same := httptest.NewRecorder()
	h.ServeHTTP(same, known)
	if same.Code != http.StatusNotModified || index.Header().Get("Last-Modified") != "" {
		t.Errorf("a page that has not changed comes as %d, and is known by %v", same.Code, index.Header())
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
	for _, path := range []string{"/../page.go", "/nothing.js", "/index.html.gz", "/..", "//index.html", "/%69ndex.html", "/./index.html", "/Ignore%20this/../index.html"} {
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

// guarded checks the headers that keep other sites out of the page, and an old page
// from staying after a new one is out.
func guarded(t *testing.T, r *http.Response) {
	t.Helper()
	for name, want := range map[string]string{
		"Cache-Control": "no-cache, no-transform", "Content-Security-Policy": "frame-ancestors 'none'", "X-Frame-Options": "DENY",
		"X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer", "Cross-Origin-Opener-Policy": "same-origin",
		"Document-Policy": "force-load-at-top", "Content-Type": "text/html; charset=utf-8",
	} {
		if got := r.Header.Get(name); got != want {
			t.Errorf("the page comes with %s %q, want %q", name, got, want)
		}
	}
	if !strings.Contains(r.Header.Get("Strict-Transport-Security"), "max-age=") || r.Header.Get("ETag") == "" {
		t.Errorf("the page comes with %v", r.Header)
	}
}

// The page that is online is the one built from this tree, byte for byte, whether or not
// a browser takes it compressed.
func TestTheLivePage(t *testing.T) {
	at := os.Getenv("FACTOR_LIVE_PAGE")
	if at == "" {
		t.Skip("FACTOR_LIVE_PAGE names no page, like https://go.fctr.app")
	}
	site(t)
	plain := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, DisableCompression: true}}
	get := func(client *http.Client, name string) (*http.Response, []byte) {
		resp, err := client.Get(strings.TrimSuffix(at, "/") + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, body
	}
	index, _ := get(plain, "")
	guarded(t, index)
	files, err := os.ReadDir(built)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		name := f.Name()
		if strings.HasSuffix(name, ".gz") {
			continue
		}
		if name == "index.html" {
			name = ""
		}
		want, err := os.ReadFile(filepath.Join(built, cmp.Or(name, "index.html")))
		if err != nil {
			t.Fatal(err)
		}
		for _, client := range []*http.Client{plain, http.DefaultClient} {
			if resp, got := get(client, name); !bytes.Equal(got, want) {
				t.Errorf("/%s is not what this tree builds: %s, %d bytes where %d are due, compressed: %v", name, resp.Status, len(got), len(want), resp.Uncompressed)
			}
		}
	}
}

const tag = "k3v9q2m7xd"

// connects an app to a Factor by link.
func connects(t *testing.T, p *phonetest.Phone, d *doortest.Door, tag, app string) {
	t.Helper()
	code, asked := d.Code()
	p.Open("#" + tag + "-" + code + "/" + url.PathEscape(app))
	p.Sees("Connect an app to your Factor?")
	p.Taps("Connect")
	var a doortest.Asked
	select {
	case a = <-asked:
	case <-time.After(20 * time.Second):
		t.Fatalf("nobody knocked; the page says: %s", p.Sees(""))
	}
	p.Sees(a.Number)
	a.Let <- true
	took(p, a.Number)
	p.Sees(app + " is connected to")
}

// took is the user saying that their Factor took the number.
func took(p *phonetest.Phone, number string) {
	p.Sees("Did your Factor take this number?")
	p.Sees(number)
	p.Taps("Yes, it took it")
}

func TestThePage(t *testing.T) {
	h := site(t)
	d := doortest.New(t, "Office", h)
	// The Factor may know the rendezvous by an address that this page cannot use.
	p := phonetest.New(t, strings.Replace(d.Rendezvous, "127.0.0.1", "localhost", 1))

	p.Open("")
	p.Sees("Connect an app to your Factor")
	p.Open("#" + tag + "/hi")
	if got := p.Sees("not connected to that Factor"); strings.Contains(got, "Send") {
		t.Error("a link with an unknown tag can be sent")
	}
	connects(t, p, d, tag, "Claude")
	p.Sees("It may ask, search the web and keep a memory of its own, until ")

	// What it asks leaves the address at once, and nothing is sent before a press.
	var got []string
	d.Answer(func(_ context.Context, rt agent.RemoteTurn) (string, error) {
		got = append(got, rt.Content)
		return "<b>4.217,35 €</b><img src=x onerror=alert(1)>", nil
	})
	p.Open("#" + tag + "/How%20much%20did%20we%20invoice%3F%0A100%25%20sure%2C%20100%%20%3Cb%3Ebold%3C/b%3E")
	p.Sees("Send this to Office?")
	if all := p.Sees("To Office, as Claude, who may ask"); !strings.Contains(all, "How much did we invoice?\n100% sure, 100% <b>bold</b>") {
		t.Errorf("the page shows %q", all)
	}
	if at := p.Eval(`location.href`); at != p.At+"/" {
		t.Errorf("the address still holds %v", at)
	}
	p.Taps("Send")
	if all := p.Sees("Office answered"); !strings.Contains(all, "<b>4.217,35 €</b><img src=x onerror=alert(1)>") {
		t.Errorf("the answer is shown as %q", all)
	}
	if len(got) != 1 || got[0] != "How much did we invoice?\n100% sure, 100% <b>bold</b>" {
		t.Errorf("the Factor got %q", got)
	}
	p.Eval(`navigator.clipboard.writeText = (text) => { globalThis.copied = text; return Promise.resolve() }; 0`)
	p.Taps("Copy for Claude")
	p.Sees("Copied")
	if copied := p.Eval(`copied`).(string); !strings.HasPrefix(copied, "<b>4.217,35 €</b>") || !strings.Contains(copied, p.At+"/#"+tag+"/<request>") {
		t.Errorf("copied %q", copied)
	}

	// A key that could be taken out of the browser is no key at all.
	p.Eval(`(() => { const make = crypto.subtle.generateKey.bind(crypto.subtle); crypto.subtle.generateKey = (how, _, uses) => make(how, true, uses) })()`)
	code, asked := d.Code()
	p.Eval(`location.hash = "#abcdefghij-` + code + `/ChatGPT"; 0`)
	p.Sees("Connect an app to your Factor?")
	p.Taps("Connect")
	p.Sees("would let a page copy the key")
	if len(asked) > 0 {
		t.Error("it knocked with a key that can be exported")
	}
}

// A request can end in a question, and the page can be closed while it waits for the
// user at either end.
func TestComingBack(t *testing.T) {
	h := site(t)
	d := doortest.New(t, "Office", h)
	p := phonetest.New(t, d.Rendezvous)

	// Left while the number is on screen, which is where the user has to leave it.
	code, asked := d.Code()
	link := "#" + tag + "-" + code + "/Claude"
	p.Open(link)
	p.Taps("Connect")
	a := <-asked
	p.Sees(a.Number)
	p.Open("")
	p.Sees(a.Number)
	p.Open(link)
	p.Sees(a.Number)
	a.Let <- true
	p.Sees("Did your Factor take this number?")
	p.Open("")
	p.Sees("Did your Factor take this number?")
	p.Open("#" + tag + "/hi")
	took(p, a.Number)
	p.Sees("Claude is connected to Office")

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
	p.Open("#" + tag + "/sum%20it%20up")
	p.Taps("Send")
	p.Sees("Which year?")
	p.Taps("2026")
	p.Sees("Which client?")
	p.Run("write the answer", chromedp.SendKeys(`textarea`, "Acme"))
	p.Taps("Send this answer")
	p.Sees("2026 for Acme")

	p.Open("#" + tag + "/slow")
	p.Taps("Send")
	p.Sees("Office is working on it")
	p.Open("")
	p.Sees("Office is working on it")
	p.Open("#" + tag + "/another")
	p.Sees("Your last request is not finished")
	p.Taps("Go to the last request")
	close(release)
	p.Sees("done at last")
	p.Taps("Go to your new request")
	p.Sees("another")
	// The browser threw the page away with the request on screen.
	p.Open("")
	p.Sees("Send this to Office?")

	p.Run("leave", chromedp.Navigate("about:blank"))
	d.Remove("Claude")
	p.Open("")
	p.Sees("Office no longer lets Claude in")
	p.Open("")
	p.Sees("Connect an app to your Factor")
}

// The number is typed in another app, so the page is left and looked at again, for
// longer and shorter, on a phone that stops what is not in front.
func TestTheNumberIsTypedElsewhere(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	code, asked := d.Code()
	p.Open("#" + tag + "-" + code + "/Claude")
	p.Taps("Connect")
	a := <-asked
	p.Sees(a.Number)
	p.Eval(`(() => {
		window.hide = (is) => { Object.defineProperty(document, "hidden", { value: is, configurable: true }); document.dispatchEvent(new Event("visibilitychange")) };
		const now = performance.now.bind(performance);
		hide(true); performance.now = () => now() + 60000; hide(false);
	})()`)
	p.Sees(a.Number)
	p.Eval(`hide(true)`)
	time.Sleep(3 * time.Second) // past the page's next look
	a.Let <- true
	p.Eval(`hide(false)`)
	p.Sees("Did your Factor take this number?")
}

// A Factor that is asleep when the page comes back, long after, may have let it in.
func TestAFactorThatDoesNotAnswer(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	code, asked := d.Code()
	p.Open("#" + tag + "-" + code + "/Claude")
	p.Taps("Connect")
	a := <-asked
	p.Sees(a.Number)
	p.Eval(`all().then(([rec]) => add(Object.assign(rec, { since: Date.now() - 11 * 60000 })))`)
	p.Open("../somewhere-else")
	a.Let <- true
	for end := time.Now().Add(5 * time.Second); d.Status() == "none" && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	d.Close()
	p.Open("")
	p.Sees("Your Factor does not answer")
	p.Taps("Try again")
	p.Sees("Your Factor does not answer")
	if n := p.Eval(`all().then((l) => l.length)`); n != 1.0 {
		t.Errorf("the browser keeps %v connections", n)
	}
	p.Taps("Forget this connection")
	p.Sees("Connect an app to your Factor")
}

// Send can be tapped while the client still loads, and everything goes over one line.
func TestSendingBeforeTheClientIsThere(t *testing.T) {
	h := site(t)
	gate := make(chan struct{})
	var slow atomic.Bool
	d := doortest.New(t, "Office", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow.Load() && strings.HasSuffix(r.URL.Path, ".wasm") {
			<-gate
		}
		h.ServeHTTP(w, r)
	}))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	d.Answer(func(context.Context, agent.RemoteTurn) (string, error) { return "here it is", nil })
	p.First("count the lines", `window.lines = 0; window.WebSocket = class extends WebSocket { constructor(...a) { super(...a); lines++; } };`)
	slow.Store(true)
	p.Run("forget the client", network.Enable(), network.SetCacheDisabled(true))
	p.Open("#" + tag + "/report")
	p.Taps("Send")
	p.Sees("Sending to Office…")
	close(gate)
	p.Sees("here it is")
	if n := p.Eval(`lines`); n != 1.0 {
		t.Errorf("the page opened %v lines", n)
	}
}

// What is sent is what was read, by somebody who had the time to.
func TestNothingIsSentUnread(t *testing.T) {
	h := site(t)
	d := doortest.New(t, "Office", h)
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	got := make(chan string, 4)
	d.Answer(func(_ context.Context, rt agent.RemoteTurn) (string, error) { got <- rt.Content; return "ok", nil })

	// Zero-width, a tag character, and one that turns the text around.
	p.Open("#" + tag + "/" + url.PathEscape("pay\u200b the \U000E0061rent\u202e now"))
	p.Sees("Left out 3 hidden characters")
	// A press that lands as the page appears was meant for whatever was there before.
	var x, y float64
	p.Run("find Send", chromedp.Evaluate(`(() => { const r = document.querySelector("button.send").getBoundingClientRect(); return r.x + r.width / 2 })()`, &x),
		chromedp.Evaluate(`(() => { const r = document.querySelector("button.send").getBoundingClientRect(); return r.y + r.height / 2 })()`, &y),
		chromedp.Evaluate(`dispatchEvent(new Event("focus"))`, nil), chromedp.MouseClickXY(x, y))
	p.Eval(`document.querySelector("button.send").disabled = false; document.querySelector("button.send").click()`)
	select {
	case text := <-got:
		t.Fatalf("sent %q at a tap nobody meant", text)
	case <-time.After(300 * time.Millisecond):
	}
	p.Sees("Send this to Office?")
	time.Sleep(time.Second)
	p.Taps("Send")
	p.Sees("Office answered")
	if text := <-got; text != "pay the rent now" {
		t.Errorf("sent %q", text)
	}

	// Another page cannot hold this one in a frame.
	frame := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<p>around it</p><iframe src="` + p.At + "/#" + tag + `/pay"></iframe>`))
	}))
	defer frame.Close()
	p.Run("a page around it", chromedp.Navigate(frame.URL))
	time.Sleep(500 * time.Millisecond)
	if in := p.Eval(`frames[0].length + ":" + (() => { try { return frames[0].document.body.innerText } catch { return "closed" } })()`); in != "0:closed" {
		t.Errorf("the frame holds %v", in)
	}
}

// A Factor that took the name of one already here is told apart from it, and nothing
// is downloaded twice.
func TestTwoFactorsOfOneName(t *testing.T) {
	h := site(t)
	var mu sync.Mutex
	var fetched []string
	d := doortest.New(t, "Office", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetched = append(fetched, r.URL.Path)
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	mu.Lock()
	fetched = nil
	mu.Unlock()
	connects(t, p, doortest.At(t, "office", d.Rendezvous), "abcdefghij", "ChatGPT")
	p.Sees("This is not the office you connected on")
	p.Open("#abcdefghij/hi")
	p.Sees("It is another Factor with the same name")
	connects(t, p, doortest.At(t, "0ffice", d.Rendezvous), "bcdefghijk", "Gemini")
	p.Sees("This is not Office or office, which you connected before, but another Factor.")
	p.Open("#" + tag + "/hi")
	if all := p.Sees("Send this to Office?"); strings.Contains(all, "another Factor") {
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

	p.Run("the way home", chromedp.Click(`header a`))
	p.Sees("Your connections")
	p.Taps("Disconnect")
	p.Taps("Disconnect Claude? Press again")
	p.Run("one connection is left", chromedp.Poll(`document.querySelectorAll("section h2").length === 3`, nil))
	if all := p.Sees("office, as ChatGPT"); strings.Contains(all, "as Claude") {
		t.Errorf("still listed: %s", all)
	}
	// The one that is gone is still the one that was here first.
	p.Sees("This is not the office you connected on")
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
	t.Cleanup(func() {
		relay.Close()
		srv.Close()
	})
	d := doortest.At(t, "Office", strings.Replace(relay.URL, "http", "ws", 1))
	dir := t.TempDir()
	if out, err := exec.Command("go", "run", "./make", "-out", dir, "-rendezvous", d.Rendezvous).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if h, err = Handler(dir); err != nil {
		t.Fatal(err)
	}
	p := phonetest.New(t, elsewhere.URL)
	p.First("lockdown", `delete window.RTCPeerConnection`)
	connects(t, p, d, tag, "Claude")
	if got := p.Eval(`fetch("` + strings.Replace(doortest.New(t, "Other").Rendezvous, "ws", "http", 1) + `").then(() => "reached", () => "blocked")`); got != "blocked" {
		t.Errorf("the page talks to other servers: %v", got)
	}
}

// Once the page has reached the Factor through the rendezvous, its requests go straight
// there.
func TestThePageGoesDirect(t *testing.T) {
	onNetwork(t)
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	p.WatchDirect()
	connects(t, p, d, tag, "Claude")
	if !p.GoesDirect() {
		t.Fatal("no direct path opened")
	}
	long := strings.Repeat("straight to you ", 200)
	p.Eval(`location.hash = "#` + tag + `/` + url.PathEscape(long) + `"; 0`)
	p.Sees("Send this to Office?")
	p.Taps("Send")
	p.Sees("you said straight to you")
	if got, _ := p.Eval(`received()`).(float64); got < float64(len(long)) {
		t.Errorf("%v bytes of the answer came directly", got)
	}
}

// onNetwork skips a machine with no network at all: a direct path never uses loopback.
func onNetwork(t *testing.T) {
	t.Helper()
	o, err := peer.OfferPath(t.Context(), "")
	if errors.Is(err, peer.ErrNoPath) {
		t.Skip("this build keeps to the relay")
	}
	if err != nil {
		t.Fatal(err)
	}
	o.Close()
	all, _ := net.InterfaceAddrs()
	for _, a := range all {
		if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
			return
		}
	}
	t.Skip("this machine is on no network")
}

// Package phonetest is a phone's browser on the page, for the tests of what somebody
// does there.
package phonetest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/log"
	cdppage "github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

// Phone is a browser on a page.
type Phone struct {
	At  string          // where the page is
	Ctx context.Context // the browser's, for what chromedp can do besides

	t *testing.T
}

// New opens a browser with no window, on the page served at an address.
func New(t *testing.T, at string) *Phone {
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
			// It drops what came before a goodbye that is said twice, like why.
			if strings.Contains(ev.Entry.Text, "Close received after close") {
				t.Error("the rendezvous said goodbye twice")
			}
		}
	})
	p := &Phone{t: t, Ctx: ctx, At: strings.Replace(at, "ws", "http", 1)}
	p.Run("focus", emulation.SetFocusEmulationEnabled(true))
	return p
}

// Tab is the same browser with another tab open.
func (p *Phone) Tab() *Phone {
	p.t.Helper()
	ctx, stop := chromedp.NewContext(p.Ctx)
	p.t.Cleanup(stop)
	if err := chromedp.Run(ctx); err != nil { // Run would close it again
		p.t.Fatal(err)
	}
	q := &Phone{t: p.t, Ctx: ctx, At: p.At}
	q.Run("focus", emulation.SetFocusEmulationEnabled(true))
	return q
}

// Run does something in the browser, and fails with what the page says.
func (p *Phone) Run(what string, actions ...chromedp.Action) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.Ctx, 20*time.Second)
	defer cancel()
	err := chromedp.Run(ctx, actions...)
	for err != nil && strings.Contains(err.Error(), "Cannot find context") && ctx.Err() == nil { // it was between two pages
		time.Sleep(20 * time.Millisecond)
		err = chromedp.Run(ctx, actions...)
	}
	if err != nil {
		var text string
		_ = chromedp.Run(p.Ctx, chromedp.Evaluate(`document.body.innerText`, &text))
		p.t.Fatalf("%s: %v\nthe page says: %s", what, err, text)
	}
}

// First has every page opened from here on run js before anything else.
func (p *Phone) First(what, js string) {
	p.t.Helper()
	p.Run(what, chromedp.ActionFunc(func(ctx context.Context) error {
		_, err := cdppage.AddScriptToEvaluateOnNewDocument(js).Do(ctx)
		return err
	}))
}

// Open taps a link.
func (p *Phone) Open(fragment string) {
	p.t.Helper()
	p.Run("open "+fragment, chromedp.Navigate("about:blank"), chromedp.Navigate(p.At+"/"+fragment))
}

// Eval is what a line of JavaScript comes to.
func (p *Phone) Eval(js string) (out any) {
	p.t.Helper()
	p.Run(js, chromedp.Evaluate(js, &out, func(e *runtime.EvaluateParams) *runtime.EvaluateParams { return e.WithAwaitPromise(true) }))
	return out
}

// Sees waits for the page to say something, and returns all it says.
func (p *Phone) Sees(text string) (all string) {
	p.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		// It may be between two pages.
		if chromedp.Run(p.Ctx, chromedp.Evaluate(`document.body.innerText`, &all)) == nil && strings.Contains(all, text) {
			return all
		}
	}
	p.t.Fatalf("waiting for %q, the page says: %s", text, all)
	return ""
}

func named(label string) string {
	return `//button[starts-with(normalize-space(.), "` + label + `")]`
}

// Taps presses a button, once it can be.
func (p *Phone) Taps(label string) {
	p.t.Helper()
	p.Run("tap "+label, chromedp.WaitEnabled(named(label)), chromedp.Click(named(label)))
}

// WatchDirect keeps count of the direct connections of the pages opened from here on.
func (p *Phone) WatchDirect() {
	p.t.Helper()
	p.First("watch the connections", `window.direct = [];
			window.RTCPeerConnection = class extends RTCPeerConnection { constructor(...a) { super(...a); direct.push(this); } };
			window.received = async () => {
				let n = 0;
				for (const pc of direct) for (const s of (await pc.getStats()).values()) if (s.type === "data-channel") n += s.bytesReceived;
				return n;
			}`)
}

// GoesDirect waits for a direct connection, and reports whether one opened.
func (p *Phone) GoesDirect() bool {
	p.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if p.Eval(`direct.some((pc) => pc.connectionState === "connected")`).(bool) {
			return true
		}
	}
	return false
}

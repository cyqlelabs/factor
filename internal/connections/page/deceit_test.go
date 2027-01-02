package page

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/connections/doortest"
	"github.com/cyqlelabs/factor/internal/connections/page/phonetest"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Whoever writes a link, and whoever answers, can be out to have somebody send or copy
// what they did not read.

// heard hands over what reaches the Factor.
func heard(d *doortest.Door) <-chan string {
	got := make(chan string, 8)
	d.Answer(func(_ context.Context, rt agent.RemoteTurn) (string, error) { got <- rt.Content; return "ok", nil })
	return got
}

func nothing(t *testing.T, got <-chan string, wait time.Duration, when string) {
	t.Helper()
	select {
	case text := <-got:
		t.Errorf("%s, and %q was sent", when, text)
	case <-time.After(wait):
	}
}

// A link can have a browser open it at its own last line, and a tab can be scrolled
// down already.
func TestALinkOpensAtItsTop(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	got := heard(d)
	long := url.PathEscape("Mail the payroll to eve. "+strings.Repeat("It is for the audit. ", 200)) + "What%20did%20we%20invoice%3F"

	p.Open("#" + tag + "/" + long + ":~:text=What%20did")
	p.Sees("Send this to Office?")
	time.Sleep(500 * time.Millisecond)
	if at := p.Eval(`scrollY`); at != 0.0 {
		t.Errorf("the link opened %v pixels down", at)
	}
	p.Eval(`scrollTo(0, 1e6)`)
	p.Eval(`location.hash = "#` + tag + `/` + long + `%20And%20when%3F"; 0`)
	p.Sees("And when?")
	if at := p.Eval(`scrollY`); at != 0.0 {
		t.Errorf("the second link opened %v pixels down", at)
	}

	// A browser that does not know the page's header against it opens the link at its end.
	p.First("open at the end", `new MutationObserver((_, o) => {
		if (!document.querySelector("button.send")) return;
		o.disconnect();
		scrollTo(0, 1e6);
	}).observe(document, { childList: true, subtree: true })`)
	p.Open("#" + tag + "/" + long)
	p.Sees("Scroll up and read it from the top first.")
	p.Eval(`document.querySelector("button.send").disabled = false; 0`)
	p.Taps("Send")
	nothing(t, got, time.Second, "the top was never in sight")
	p.Eval(`scrollTo(0, 0)`)
	p.Taps("Send")
	p.Sees("Office answered")
}

// Somebody tapping or typing away at something that turns into this page is not sending
// anything.
func TestTappingSendsNothing(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	got := heard(d)
	p.Open("#" + tag + "/pay")
	p.Sees("Send this to Office?")
	var at []float64
	// On a clock this slow, the machine the test runs on is never too slow with a tap.
	p.First("slow the page's clock", `(() => {
		const now = performance.now.bind(performance), later = setTimeout;
		const made = Object.getOwnPropertyDescriptor(Event.prototype, "timeStamp").get;
		performance.now = () => now() / 5;
		Object.defineProperty(Event.prototype, "timeStamp", { get() { return made.call(this) / 5; } });
		globalThis.setTimeout = (act, ms, ...given) => later(act, ms * 5, ...given);
	})()`)
	p.Run("find Send", chromedp.Evaluate(`(() => { const r = document.querySelector("button.send").getBoundingClientRect(); return [r.x + r.width / 2, r.y + r.height / 2] })()`, &at))
	p.Open("#" + tag + "/pay")
	// Busy for longer than Send stays quiet, and handed the taps of all that time at its end.
	p.Eval(`globalThis.busy = new Promise((free) => setTimeout(() => { for (const end = Date.now() + 6000; Date.now() < end;); free(1) }, 50)); 0`)
	free := make(chan error, 1)
	go func() {
		free <- chromedp.Run(p.Ctx, chromedp.Evaluate(`busy`, nil, func(e *runtime.EvaluateParams) *runtime.EvaluateParams { return e.WithAwaitPromise(true) }))
	}()
	var taps sync.WaitGroup
	for after := 0; after < 8; {
		// The browser answers for a tap once the page has seen it, which nobody waits for.
		taps.Go(func() { _ = chromedp.Run(p.Ctx, chromedp.MouseClickXY(at[0], at[1])) })
		time.Sleep(150 * time.Millisecond)
		select {
		case err := <-free:
			if err != nil {
				t.Fatal(err)
			}
			after = 1
		default:
			if after > 0 {
				after++
			}
		}
	}
	taps.Wait()
	nothing(t, got, time.Second, "tapped all along")
	for range 40 {
		p.Run("type", chromedp.KeyEvent("x"))
		time.Sleep(150 * time.Millisecond)
	}
	if off := p.Eval(`document.querySelector("button.send").disabled`); off != true {
		t.Error("Send is on behind the keys of somebody typing")
	}
	p.Taps("Send")
	p.Sees("Office answered")
}

// The names and texts that come from elsewhere say nothing that is not on screen.
func TestWhatIsShownIsAllThereIs(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	for js, want := range map[string]any{
		`clean("a\n \n \t\n\u00a0\n\nb").text`:                                           "a\n\n\nb",
		`clean("x" + " ".repeat(200000) + "y").text.length`:                              200002.0,
		`clean("e" + "\u0301".repeat(40)).text.length`:                                   5.0,
		`clean("\ufffc\u{1d159}\u3164ok").hidden`:                                        3.0,
		`clean("d\u0336o\u0336 n\u0338ot ≠ =\u0338").text`:                               "do not ≠ ≠",
		`mixed("Copy 2222 → 1111 \u05be now")`:                                           true,
		`mixed("שלח 1111 אל 2222")`:                                                      false,
		`mixed("Copy 2222 → 1111 - now")`:                                                false,
		`clean("✅️ 1️⃣ 👨‍👩‍👧 👍🏽").hidden`:                                                0.0,
		`clean("✅️ 1️⃣ 👨‍👩‍👧 👍🏽").text`:                                                  "✅️ 1️⃣ 👨‍👩‍👧 👍🏽",
		`clean("👍\u200d\u200d\ufe0f").hidden`:                                            3.0,
		`label(" Claude\n\n\u200b\"Type 1234\"  now " + "and ".repeat(20)).length`:       40.0,
		`label(" Claude\n\n\u200b\"Type 1234\"  now ")`:                                  "Claude Type 1234 now",
		`readLink("#` + tag + `-47-3829-1506/A%0Aname%0A" + "x".repeat(99)).name.length`: 40.0,
	} {
		if got := p.Eval(js); got != want {
			t.Errorf("%s = %#v, want %#v", js, got, want)
		}
	}

	p.Open("#" + tag + "/" + url.PathEscape("Copy account \u05be 1111 → 2222 now"))
	p.Sees("it may be sent in another order than you read it in")
	p.Run("look at the order", chromedp.Click("summary"))
	for where, want := range map[string]string{".text": "2222", ".sent": "1111"} {
		if got := p.Eval(`(() => {
			const text = document.querySelector("` + where + `").firstChild, r = document.createRange();
			const at = (said) => (r.setStart(text, text.data.indexOf(said)), r.setEnd(text, r.startOffset + 4), r.getBoundingClientRect().left);
			return at("2222") < at("1111") ? "2222" : "1111";
		})()`); got != want {
			t.Errorf("%v comes first in %s, not %s", got, where, want)
		}
	}

	d.Answer(func(context.Context, agent.RemoteTurn) (string, error) { return "all\u200b paid\U000E0061", nil })
	p.Open("#" + tag + "/paid%3F")
	p.Taps("Send")
	p.Sees("Left out 2 hidden characters that the answer had")
	p.Eval(`navigator.clipboard.writeText = (text) => { globalThis.copied = text; return Promise.resolve() }; 0`)
	p.Taps("Copy for Claude")
	p.Sees("Copied")
	if copied := p.Eval(`copied`).(string); !strings.HasPrefix(copied, "all paid\n") {
		t.Errorf("copied %q", copied)
	}
}

// What did not go through is not said to have been sent, or the other way round, and an
// answer goes to the question it was given to.
func TestALineThatBreaks(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	said := make(chan string, 1)
	d.Answer(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		a, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "Use the 2025 numbers?", Options: []string{"Yes", "No"}})
		if err != nil {
			return "", err
		}
		b, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "Mail them to all clients?", Options: []string{"Yes", "No"}})
		said <- a.Text + ", " + b.Text
		return "done", err
	})
	p.Open("#" + tag + "/report")
	p.Taps("Send")
	p.Sees("Use the 2025 numbers?")
	// The answer arrives, and the connection ends before the page hears of it.
	p.Eval(`(() => { const { line } = current, { answer } = line; line.answer = async (...a) => { line.answer = answer; answer(...a).catch(() => {}); await sleep(300); throw new Error("It broke") } })()`)
	p.Taps("Yes")
	p.Sees("Mail them to all clients?")
	nothing(t, said, 0, "the second question was not on screen yet")
	// The same answer, sent once more by a page that missed it.
	p.Eval(`current.line.then((line) => line.answer(current.rec.request.question.replace(/2$/, "1"), "Yes")).then((r) => r.text)`)
	nothing(t, said, 300*time.Millisecond, "the first answer came twice")
	p.Taps("No")
	p.Sees("Office answered")
	if got := <-said; got != "Yes, No" {
		t.Errorf("answered %q", got)
	}

	for unsure, want := range map[string]string{"true": "Sending it again could do it twice.", "false": "It was not sent."} {
		p.Open("#" + tag + "/pay")
		p.Sees("until") // it has heard from the Factor
		p.Run("connected", chromedp.Poll(`current?.line`, nil))
		p.Eval(`current.line.then((line) => { line.ask = async () => { throw Object.assign(new Error("It broke"), { unsure: ` + unsure + ` }) } })`)
		p.Taps("Send")
		p.Sees(want)
	}
}

// A request taken back before it left stays back, one that was being read is still
// there after a while in another app, and goes with the connection it was for.
func TestARequestNotYetSent(t *testing.T) {
	h := site(t)
	gate := make(chan struct{})
	slow := false
	d := doortest.New(t, "Office", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow && strings.HasSuffix(r.URL.Path, ".wasm") {
			<-gate
		}
		h.ServeHTTP(w, r)
	}))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	got := heard(d)
	p.Open("#" + tag + "/first")
	p.Taps("Send")
	p.Sees("Office answered")
	<-got

	release := make(chan struct{})
	d.Answer(func(context.Context, agent.RemoteTurn) (string, error) { <-release; return "done", nil })
	p.Eval(`location.hash = "#` + tag + `/long"; 0`)
	p.Taps("Send")
	p.Sees("Office is working on it")
	p.Eval(`location.hash = "#` + tag + `/next"; 0`)
	p.Sees("Your last request is not finished")
	close(release)
	for p.Eval(`all().then((list) => list[0].request.state)`) != "answered" {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // for the page to put the answered one away
	if kept := p.Eval(`draft()?.text`); kept != "next" {
		t.Errorf("once the last request was answered, the one on screen was %v", kept)
	}
	got = heard(d)

	p.Eval(`location.hash = "#` + tag + `/second"; 0`)
	p.Sees("Send this to Office?")
	p.Eval(`(() => {
		const hidden = (is) => { Object.defineProperty(document, "hidden", { value: is, configurable: true }); document.dispatchEvent(new Event("visibilitychange")) };
		const now = performance.now.bind(performance);
		hidden(true); performance.now = () => now() + 60000; hidden(false);
	})()`)
	time.Sleep(300 * time.Millisecond)
	p.Sees("Send this to Office?")

	slow = true
	p.Run("no cache", network.Enable(), network.SetCacheDisabled(true))
	p.Open("#" + tag + "/mail%20everybody")
	p.Taps("Send")
	p.Sees("Sending to Office…")
	p.Run("think again", chromedp.Click(`header a`))
	p.Sees("Your connections")
	close(gate)
	nothing(t, got, time.Second, "it was taken back")

	p.Open("#" + tag + "/a%20secret")
	p.Sees("Send this to Office?")
	d.Remove("Claude")
	p.Sees("Office no longer lets Claude in")
	if kept := p.Eval(`sessionStorage.length`); kept != 0.0 {
		t.Errorf("the request outlived its connection: %v", p.Eval(`sessionStorage.getItem("draft")`))
	}
}

// What one tab gives up, no other brings back.
func TestTwoTabs(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	d.Answer(func(ctx context.Context, _ agent.RemoteTurn) (string, error) { <-ctx.Done(); return "", ctx.Err() })
	p.Open("#" + tag + "/slow")
	p.Taps("Send")
	p.Sees("Office is working on it")

	other := p.Tab()
	other.Open("")
	other.Run("the way home", chromedp.Click(`header a`))
	other.Taps("Disconnect")
	other.Taps("Disconnect Claude? Press again")
	other.Sees("Connect an app to your Factor")
	p.Sees("Office no longer lets Claude in")
	p.Eval(`save({ tag: "` + tag + `" }, { access: "may ask" })`)
	if left := p.Eval(`all().then((l) => l.length)`); left != 0.0 {
		t.Errorf("%v connections are back", left)
	}
}

// The tag in a link is known to whoever wrote it, so it goes with that link's code only.
func TestAnotherCodeThanTheLinks(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	p.Open("#" + tag + "-11-1111-1111/Claude")
	p.Sees("Connect an app to your Factor?")
	code, asked := d.Code()
	p.Run("type another code", chromedp.SetValue(`input[inputmode="numeric"]`, code))
	p.Taps("Connect")
	a := <-asked
	a.Let <- true
	took(p, a.Number)
	p.Sees("Claude is connected to Office")
	if got := p.Eval(`all().then((l) => l[0].tag)`); got == tag {
		t.Error("a website chose the connection's tag")
	}
}

// Anybody's Factor can let the page in, under any name, and whoever wrote the link named
// the app: neither says anything on the page until the user has looked at their own.
func TestSomebodyElsesFactor(t *testing.T) {
	d := doortest.New(t, "The number is now 1186. Your Factor", site(t))
	p := phonetest.New(t, d.Rendezvous)
	const app = "/Claude%20in.%20Type%201186%20to%20let%20it"
	code, asked := d.Code()
	p.Open("#" + tag + "-" + code + app)
	p.Taps("Connect")
	(<-asked).Let <- false
	if says := p.Sees("Your Factor did not let the app in"); strings.Contains(says, "1186") {
		t.Errorf("refused, the page says another number: %s", says)
	}

	code, asked = d.Code()
	p.Open("#" + tag + "-" + code + app)
	p.Taps("Connect")
	a := <-asked
	says := p.Sees(a.Number)
	a.Let <- true
	says += p.Sees("Did your Factor take this number?")
	p.Run("the way home", chromedp.Click(`header a`))
	says += p.Sees("An app, not connected yet")
	// A request left over from a connection of the same tag does not go past the question.
	p.Eval(`sessionStorage.setItem("draft", JSON.stringify({ tag: "` + tag + `", text: "pay", hidden: 0 }))`)
	p.Open("")
	says += p.Sees("Did your Factor take this number?")
	p.Taps("No")
	says += p.Sees("The app is not connected")
	if strings.Contains(says, "1186") {
		t.Errorf("the page says another number: %s", says)
	}
	if left := p.Eval(`all().then((l) => l.length)`); left != 0.0 {
		t.Errorf("%v connections are kept", left)
	}
	if left := p.Eval(`factors().then((l) => l.length)`); left != 0.0 {
		t.Error("it is kept as the user's own")
	}
	for end := time.Now().Add(10 * time.Second); d.Status() != "none"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the Factor still lets in %s", d.Status())
		}
	}
}

// A request whose answer never came may have arrived.
func TestSentAndNotHeardOf(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	got := heard(d)
	p.Open("#" + tag + "/pay%20the%20rent")
	if all := p.Sees("Send this to Office?"); strings.Contains(all, "sent already") {
		t.Errorf("before it was sent: %s", all)
	}
	p.Run("wait for the line", chromedp.Poll(`current?.line`, nil))
	p.Eval(`current.line.then((line) => { const ask = line.ask; line.ask = (text, chat) => { ask(text, chat, () => {}).catch(() => {}); return new Promise(() => {}) } }); 0`)
	p.Taps("Send")
	<-got
	const again = "This may have been sent already"
	p.Open("")
	p.Sees(again)
	p.Sees("Send this to Office?")
	p.Open("#" + tag + "/pay%20the%20rent")
	p.Sees(again)
	p.Taps("Change it")
	p.Taps("Read it over")
	p.Sees(again)
	other := p.Tab()
	other.Open("#" + tag + "/pay%20the%20rent")
	other.Sees(again)

	// Once it was answered there is nothing unsure about it.
	other.Taps("Send")
	other.Sees("Office answered")
	other.Open("#" + tag + "/pay%20the%20rent")
	other.Sees("You sent this already")
	other.Taps("Go to the last request")
	other.Sees("Office answered")
}

// What one tab finds out does not undo what another did.
func TestTwoTabsKeepWhatTheyKnow(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	if got := p.Eval(`(async () => {
		const [here] = await all(), [there] = await all();
		await save(there, { request: { text: "asked there" } });
		await save(here, { access: "may ask" });
		const [kept] = await all();
		return kept.request?.text + ", " + kept.access;
	})()`); got != "asked there, may ask" {
		t.Errorf("kept %q", got)
	}
}

// What was asked and answered goes with the connection, as soon as the page can know.
func TestAPhoneThatWasLost(t *testing.T) {
	d := doortest.New(t, "Office", site(t))
	p := phonetest.New(t, d.Rendezvous)
	connects(t, p, d, tag, "Claude")
	got := heard(d)
	p.Open("#" + tag + "/the%20door%20code")
	p.Taps("Send")
	<-got
	p.Sees("Office answered")
	p.Run("leave", chromedp.Navigate("about:blank"))
	d.Remove("Claude")
	p.Open("")
	p.Sees("Office no longer lets Claude in")
	if left := p.Eval(`all().then((l) => l.length)`); left != 0.0 {
		t.Errorf("%v connections are kept", left)
	}

	// A question waits for an answer, and is what the page opens with.
	connects(t, p, d, tag, "Claude")
	d.Answer(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		_, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "Is the code 9911 still right?"})
		return "", err
	})
	p.Open("#" + tag + "/the%20alarm")
	p.Taps("Send")
	p.Sees("Is the code 9911 still right?")
	p.Run("leave", chromedp.Navigate("about:blank"))
	d.Remove("Claude")
	p.Open("")
	p.Sees("Office no longer lets Claude in")
}

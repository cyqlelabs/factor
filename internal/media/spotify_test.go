package media

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestSpotifyURIs(t *testing.T) {
	for _, c := range []struct{ in, want, err string }{
		{"spotify:track:4uLU6hMCjMI75M1A2tKUQC", "spotify:track:4uLU6hMCjMI75M1A2tKUQC", ""},
		{"https://open.spotify.com/track/4uLU6hMCjMI75M1A2tKUQC?si=abc", "spotify:track:4uLU6hMCjMI75M1A2tKUQC", ""},
		{"https://open.spotify.com/intl-es/playlist/37i9dQZF1DX0XUsuxWHRQd", "spotify:playlist:37i9dQZF1DX0XUsuxWHRQd", ""},
		{"https://open.spotify.com/album/1DFixLWuPkv3KT3TnV35m3", "spotify:album:1DFixLWuPkv3KT3TnV35m3", ""},
		{"spotify:search:synthwave", "", "does not start playback"},
		{"https://open.spotify.com/search/synthwave", "", "does not start playback"},
		{"spotify:user:x:playlist:y", "", "not a Spotify link"},
		{"https://open.spotify.com/", "", "not a Spotify link"},
	} {
		got, ok, err := spotifyURI(c.in)
		if !ok {
			t.Errorf("%s was not recognised as Spotify's", c.in)
			continue
		}
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: err = %v, want %q", c.in, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s -> %q %v, want %q", c.in, got, err, c.want)
		}
	}
	for _, other := range []string{"https://www.youtube.com/watch?v=x", "ytsearch:synthwave", "/music/a.mp3"} {
		if _, ok, _ := spotifyURI(other); ok {
			t.Errorf("%s was taken for Spotify", other)
		}
	}
}

// fakeApp records what the player asked of the app.
type fakeApp struct {
	mu     sync.Mutex
	calls  []string
	st     Status
	now    bool
	closed bool
	gone   bool // the user closed the app
}

func (f *fakeApp) record(call string) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
}

func (f *fakeApp) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, " ")
}

func (f *fakeApp) open(_ context.Context, uri string) (Status, error) {
	f.record("open " + uri)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st, f.now = Status{State: StatePlaying, Title: "Nightcall by Kavinsky", App: "Spotify", Volume: 80}, true
	return f.st, nil
}

func (f *fakeApp) status(context.Context) Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st
}

func (f *fakeApp) control(_ context.Context, verb string) error {
	f.record(verb)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gone {
		return errors.New("Spotify is not running")
	}
	switch verb {
	case "Pause":
		f.st.State, f.now = StatePaused, false
	case "Play":
		f.st.State, f.now = StatePlaying, true
	}
	return nil
}

func (f *fakeApp) setVolume(_ context.Context, level int) error {
	f.record("volume " + strconv.Itoa(level))
	return nil
}

func (f *fakeApp) duck(_ context.Context, on bool) error {
	if on {
		f.record("duck")
	} else {
		f.record("unduck")
	}
	return nil
}

func (f *fakeApp) playing() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeApp) close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

// A Spotify link plays in the app, mpv stops for it, and from then on every
// verb, the status, the microphone's question and the ducking follow the app
// — until something is played through mpv again.
func TestSpotifyTakesOverAndHandsBack(t *testing.T) {
	p := newTestPlayer(t, nil)
	fake := &fakeApp{}
	p.spotify = fake
	tool := NewTool(p, nil)
	ctx := context.Background()

	if res := tool.Execute(ctx, map[string]any{"action": "play", "source": "https://radio.example/stream"}); res.IsError {
		t.Fatal(res.ForLLM)
	}
	res := tool.Execute(ctx, map[string]any{"action": "play", "source": "https://open.spotify.com/intl-es/track/0U0ldCRmgCqhVvD6ksG63j?si=x"})
	if res.IsError || !strings.Contains(res.ForLLM, `Playing "Nightcall by Kavinsky"`) || !strings.Contains(res.ForLLM, "Spotify app") {
		t.Fatalf("play = %+v", res)
	}
	if fake.log() != "open spotify:track:0U0ldCRmgCqhVvD6ksG63j" {
		t.Errorf("app calls = %s", fake.log())
	}
	p.mu.Lock()
	mpvLoaded := p.loaded
	p.mu.Unlock()
	if mpvLoaded {
		t.Error("mpv kept playing under Spotify")
	}
	if !p.Sounding() {
		t.Error("the microphone was not told Spotify is playing")
	}

	p.Duck(true)
	p.Duck(false)
	for _, args := range []map[string]any{
		{"action": "pause"}, {"action": "resume"}, {"action": "next"}, {"action": "volume", "volume": 40},
	} {
		if res := tool.Execute(ctx, args); res.IsError {
			t.Errorf("%v: %s", args, res.ForLLM)
		}
	}
	if want := "duck unduck Pause Play Next volume 40"; !strings.HasSuffix(fake.log(), want) {
		t.Errorf("app calls = %s, want them to end %q", fake.log(), want)
	}
	if res := tool.Execute(ctx, map[string]any{"action": "queue", "source": "spotify:track:x"}); !res.IsError {
		t.Error("a Spotify link was queued")
	}

	// mpv takes the speakers back, and Spotify is paused for it.
	if res := tool.Execute(ctx, map[string]any{"action": "play", "source": "https://radio.example/stream"}); res.IsError {
		t.Fatal(res.ForLLM)
	}
	if !strings.HasSuffix(fake.log(), "Pause") {
		t.Errorf("Spotify was left playing under mpv: %s", fake.log())
	}
	if st := p.Status(ctx); st.App != "" || st.State != StatePlaying {
		t.Errorf("status after handing back = %+v", st)
	}

	// stop on the app pauses it and hands playback back to mpv's side.
	tool.Execute(ctx, map[string]any{"action": "play", "source": "spotify:album:1DFixLWuPkv3KT3TnV35m3"})
	if res := tool.Execute(ctx, map[string]any{"action": "stop"}); res.IsError || !strings.Contains(res.ForLLM, "Nothing is playing") {
		t.Errorf("stop = %+v", res)
	}

	// The user closed Spotify themselves: stopping it is not an error.
	tool.Execute(ctx, map[string]any{"action": "play", "source": "spotify:album:1DFixLWuPkv3KT3TnV35m3"})
	fake.mu.Lock()
	fake.gone, fake.st = true, Status{State: StateOff, App: "Spotify"}
	fake.mu.Unlock()
	if res := tool.Execute(ctx, map[string]any{"action": "stop"}); res.IsError {
		t.Errorf("stop on a closed app = %s", res.ForLLM)
	}
	p.Close()
	if !fake.closed {
		t.Error("the app's connection was left open")
	}
}

func TestSpotifyWithoutTheAppSaysSo(t *testing.T) {
	p := newTestPlayer(t, nil)
	p.spotify = nil
	if _, err := p.PlaySpotify(context.Background(), "spotify:track:x", origin); err == nil {
		t.Error("a machine that cannot drive Spotify claimed to play it")
	}
}

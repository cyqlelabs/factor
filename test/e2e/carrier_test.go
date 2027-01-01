//go:build e2e && linux

package e2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

// carrier is Telnyx: the REST commands Factor sends it, the signed webhooks it
// answers with, and the socket each call's audio rides.
type carrier struct {
	*httptest.Server
	t       *testing.T
	key     ed25519.PrivateKey
	texts   []string      // guarded by mu
	webhook string        // where the voice shell listens
	ahead   time.Duration // how far its clock is ahead of this machine's
	speech  *speech

	mu     sync.Mutex
	calls  map[string]*line
	texts  []string
	dialed chan *line
}

// line is one call, from the end of the person holding the other phone.
type line struct {
	*carrier
	id, from, to string
	outgoing     bool

	socket  atomic.Pointer[websocket.Conn]
	said    chan []byte
	ended   chan struct{} // the call is over
	endOnce sync.Once
	dropped atomic.Bool  // because Factor told the carrier to hang up
	sounds  atomic.Int64 // pieces of audio that have arrived
	last    atomic.Int64 // when the last one did
	cleared atomic.Int64 // times Factor took back what was still to be heard
}

func newCarrier(t *testing.T, speech *speech) *carrier {
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &carrier{t: t, key: key, speech: speech, calls: map[string]*line{}, dialed: make(chan *line, 4)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/calls", c.dial)
	mux.HandleFunc("POST /v2/calls/{id}/actions/{action}", c.act)
	mux.HandleFunc("POST /v2/messages", c.text)
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, _ *http.Request) { reply(w, map[string]any{}) })
	c.Server = httptest.NewServer(mux)
	t.Cleanup(c.Close)
	return c
}

// text takes a message and hangs up without a word, as a carrier does on a bad
// day. Whether it goes out is anybody's guess.
func (c *carrier) text(w http.ResponseWriter, r *http.Request) {
	var req struct{ To, Text string }
	_ = json.NewDecoder(r.Body).Decode(&req)
	c.mu.Lock()
	c.texts = append(c.texts, req.To+": "+req.Text)
	c.mu.Unlock()
	if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
		_ = conn.Close()
	}
}

func (c *carrier) publicKey() string {
	return base64.StdEncoding.EncodeToString(c.key.Public().(ed25519.PublicKey))
}

func reply(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (c *carrier) open(from, to string, outgoing bool) *line {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := &line{carrier: c, id: fmt.Sprintf("v3:call-%d", len(c.calls)+1), from: from, to: to, outgoing: outgoing,
		said: make(chan []byte, 8), ended: make(chan struct{})}
	c.calls[l.id] = l
	return l
}

func (c *carrier) dial(w http.ResponseWriter, r *http.Request) {
	var req struct{ From, To string }
	_ = json.NewDecoder(r.Body).Decode(&req)
	l := c.open(req.From, req.To, true)
	reply(w, map[string]any{"call_control_id": l.id})
	c.dialed <- l
}

func (c *carrier) act(w http.ResponseWriter, r *http.Request) {
	id, _ := url.PathUnescape(r.PathValue("id"))
	c.mu.Lock()
	l := c.calls[id]
	c.mu.Unlock()
	if l == nil {
		http.Error(w, "no such call", http.StatusNotFound)
		return
	}
	var req struct {
		StreamURL string `json:"stream_url"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	action := r.PathValue("action")
	if action == "answer" && l.outgoing {
		// Patter answers every call it hears of, and Telnyx will not have one
		// it placed answered from this end.
		http.Error(w, "this call cannot be answered", http.StatusUnprocessableEntity)
		return
	}
	reply(w, map[string]any{"result": "ok"})
	switch action {
	case "answer", "streaming_start":
		go l.connect(req.StreamURL)
	case "hangup":
		l.dropped.Store(true)
		go l.end()
	}
}

// event sends the voice shell a webhook, signed as Telnyx signs them.
func (l *line) event(kind string, more map[string]any) {
	direction := "incoming"
	if l.outgoing {
		direction = "outgoing"
	}
	payload := map[string]any{"call_control_id": l.id, "from": l.from, "to": l.to, "direction": direction}
	for name, value := range more {
		payload[name] = value
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]any{"event_type": kind, "payload": payload}})
	stamp := strconv.FormatInt(time.Now().Add(l.ahead).Unix(), 10)
	req, _ := http.NewRequest(http.MethodPost, l.webhook+"/webhooks/telnyx/voice", bytes.NewReader(body))
	req.Header.Set("Telnyx-Timestamp", stamp)
	req.Header.Set("Telnyx-Signature-Ed25519",
		base64.StdEncoding.EncodeToString(ed25519.Sign(l.key, append([]byte(stamp+"|"), body...))))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.t.Errorf("the voice shell took no %s webhook: %v", kind, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		l.t.Errorf("the voice shell answered a %s webhook with %s", kind, resp.Status)
	}
}

// rings waits for Factor to dial, and has them pick up.
func (c *carrier) rings(number string) *line {
	c.t.Helper()
	select {
	case l := <-c.dialed:
		if l.to != number {
			c.t.Fatalf("Factor dialled %s, want %s", l.to, number)
		}
		l.event("call.initiated", nil)
		l.event("call.answered", nil)
		l.connected()
		return l
	case <-time.After(patience):
		c.t.Fatalf("Factor never dialled %s", number)
		return nil
	}
}

// ringsNobodyElse requires that every call Factor placed was waited for.
func (c *carrier) ringsNobodyElse() {
	c.t.Helper()
	select {
	case l := <-c.dialed:
		c.t.Errorf("Factor also dialled %s", l.to)
	default:
	}
}

// call has somebody ring Factor.
func (c *carrier) call(from string) *line {
	c.t.Helper()
	l := c.open(from, factorNumber, false)
	l.event("call.initiated", nil)
	return l
}

func (l *line) connected() {
	l.t.Helper()
	eventually(l.t, "the call's audio", func() bool { return l.socket.Load() != nil })
}

// connect opens the socket a call's audio rides, where Factor asked for it.
func (l *line) connect(stream string) {
	at, err := url.Parse(stream)
	if err != nil {
		l.t.Errorf("stream_url %q: %v", stream, err)
		return
	}
	ctx := context.Background()
	socket, _, err := websocket.Dial(ctx, strings.Replace(l.webhook, "http", "ws", 1)+at.RequestURI(), nil)
	if err != nil {
		l.t.Errorf("the voice shell took no audio: %v", err)
		return
	}
	socket.SetReadLimit(1 << 20)
	l.send(ctx, socket, map[string]any{"event": "connected"})
	l.send(ctx, socket, map[string]any{"event": "start", "start": map[string]any{
		"call_control_id": l.id, "from": l.from, "to": l.to,
		"media_format": map[string]any{"encoding": "PCMU", "sample_rate": 8000, "channels": 1}}})
	l.socket.Store(socket)
	go l.talk(ctx, socket)
	l.listen(ctx, socket)
}

func (l *line) send(ctx context.Context, socket *websocket.Conn, frame map[string]any) {
	raw, _ := json.Marshal(frame)
	_ = socket.Write(ctx, websocket.MessageText, raw)
}

// talk sends what is said into the phone, twenty milliseconds at a time.
// Between sentences it sends nothing, which is what Telnyx does.
func (l *line) talk(ctx context.Context, socket *websocket.Conn) {
	const frame = 160
	for {
		select {
		case <-l.ended:
			return
		case audio := <-l.said:
			tick := time.NewTicker(20 * time.Millisecond)
			for ; len(audio) >= frame; audio = audio[frame:] {
				<-tick.C
				l.send(ctx, socket, map[string]any{"event": "media", "media": map[string]any{
					"track": "inbound", "payload": base64.StdEncoding.EncodeToString(audio[:frame])}})
			}
			tick.Stop()
		}
	}
}

func (l *line) listen(ctx context.Context, socket *websocket.Conn) {
	for {
		_, raw, err := socket.Read(ctx)
		if err != nil {
			l.end()
			return
		}
		var frame struct{ Event string }
		_ = json.Unmarshal(raw, &frame)
		switch frame.Event {
		case "media":
			l.sounds.Add(1)
			l.last.Store(time.Now().UnixNano())
		case "clear":
			l.cleared.Add(1)
		}
	}
}

// end closes the call, whoever ended it.
func (l *line) end() {
	l.endOnce.Do(func() {
		close(l.ended)
		if socket := l.socket.Load(); socket != nil {
			l.send(context.Background(), socket, map[string]any{"event": "stop"})
			_ = socket.Close(websocket.StatusNormalClosure, "")
		}
	})
}

// says speaks into the phone. It does not wait for Factor to finish first.
func (l *line) says(words string) {
	l.speech.hear(words)
	l.said <- speechClip
}

// hears waits for Factor's next sentences and for the sound of them to reach
// the phone.
func (l *line) hears(parts ...string) {
	l.t.Helper()
	for _, part := range parts {
		before := l.sounds.Load()
		l.speech.next(l.t, "the caller", part)
		eventually(l.t, "the sound of "+part, func() bool { return l.sounds.Load() > before })
	}
}

// isQuiet waits for Factor to have finished talking.
func (l *line) isQuiet() {
	l.t.Helper()
	eventually(l.t, "silence on the line", func() bool {
		return time.Since(time.Unix(0, l.last.Load())) > 600*time.Millisecond
	})
}

func (l *line) isHungUp() {
	l.t.Helper()
	eventually(l.t, "Factor hanging up", l.dropped.Load)
}

func (l *line) isStillUp() {
	l.t.Helper()
	select {
	case <-l.ended:
		l.t.Fatal("the call is over")
	default:
	}
}

package phone

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/clarity"
	"github.com/cyqlelabs/factor/internal/tools"
)

// The bridge is the agent's half of the voice link: an OpenAI-compatible
// chat-completions endpoint on loopback that the voice shell puts the caller's
// questions to. Every request is one conversational turn, run synchronously
// through the agent loop under the caller's own session key — so history and
// memory work with no extra machinery, and hanging up (or talking over the
// agent) cancels the HTTP request, which cancels the turn.
//
// It never leaves 127.0.0.1 and it is guarded by a bearer secret regenerated
// on every boot and handed to the voice shell on its standard input.

// TurnFunc runs one synchronous turn (wired to Loop.ProcessDirectNotice).
// notice carries what the agent says on its way to the reply, as it says it.
type TurnFunc func(ctx context.Context, content, sessionKey, speaker, audience string, notice func(string)) (string, error)

// origin is the session a call was started from, so its outcome can be
// reported back where the user asked for it.
type origin struct {
	Channel string
	ChatID  string
	// outcome is where a turn that is waiting for the call hears how it went.
	// Nil where the conversation is told instead.
	outcome chan string
}

// chat is a conversation, as a turn's tools know it.
type chat struct{ channel, id string }

func (o origin) chat() chat { return chat{o.Channel, o.ChatID} }

// callInfo is what the bridge remembers about a live call.
type callInfo struct {
	From      string
	To        string
	Direction string
	Goal      string
	Opening   string // the words the call opened with, where it was given any
	Origin    origin
	placed    bool // Factor dialled it: the shell calling it outbound is not enough
	at        time.Time
	begun     bool // its first turn was handed to the model already
	goodbye   bool // Factor said goodbye, and they have said nothing since
	voices    lineVoices
}

// endedCall is a call Factor placed, for the conversation it was placed from.
type endedCall struct {
	voices *lineVoices
	at     time.Time
}

// endedCallKept is how long a voice can still be saved after its call.
const endedCallKept = time.Hour

const (
	directionInbound  = "inbound"
	directionOutbound = "outbound"

	// transcriptTailLimit bounds what a finished call injects back into the
	// originating session. It is all the user learns of a message somebody
	// left, so it holds about a quarter of an hour of talk.
	transcriptTailLimit = 12000
)

type bridge struct {
	token   string
	owner   string        // the user's own number
	longest time.Duration // no call is up for longer
	allow   func(number string) bool
	publish func(bus.InboundMessage) bool
	apology string

	mu      sync.Mutex
	run     TurnFunc
	calls   map[string]*callInfo
	aliases map[string]string // voice shell session id -> call id
	speech  speechUpstream
	hearing Transcriber

	// voices recognizes callers; nil where that is off.
	voices *callVoices
	// ended is the last answered call placed from each conversation.
	ended map[chat]endedCall
	// life is over when the bridge goes down.
	life context.Context
	die  context.CancelFunc

	// warming opens the model's connection while the caller is speaking.
	warming channel.Warmer

	ln  net.Listener
	srv *http.Server
	wg  sync.WaitGroup
}

func newBridge(token, language string, allow func(string) bool, publish func(bus.InboundMessage) bool) *bridge {
	if publish == nil {
		publish = func(bus.InboundMessage) bool { return false }
	}
	if allow == nil {
		allow = func(string) bool { return true }
	}
	life, die := context.WithCancel(context.Background())
	return &bridge{
		life:    life,
		die:     die,
		token:   token,
		allow:   allow,
		publish: publish,
		apology: apology(language),
		calls:   map[string]*callInfo{},
		aliases: map[string]string{},
		ended:   map[chat]endedCall{},
	}
}

func (b *bridge) bindRunner(run TurnFunc) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.run = run
}

func (b *bridge) runner() TurnFunc {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.run
}

func (b *bridge) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", b.handleChat)
	mux.HandleFunc("POST /v1/audio/speech", b.handleSpeech)
	mux.HandleFunc("POST /v1/audio/transcriptions", b.handleTranscription)
	mux.HandleFunc("POST /internal/call-event", b.handleCallEvent)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return mux
}

// listen binds eagerly so a port clash is reported by Start, not swallowed by
// a background goroutine.
func (b *bridge) listen(port int) error {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)))
	if err != nil {
		return fmt.Errorf("voice bridge listener on 127.0.0.1:%d: %w", port, err)
	}
	b.ln = ln
	b.srv = &http.Server{Handler: b.handler(), ReadHeaderTimeout: 5 * time.Second}
	return nil
}

func (b *bridge) serve() {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		if err := b.srv.Serve(b.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("voice bridge failed", "error", err)
		}
	}()
}

func (b *bridge) shutdown() {
	if b.srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = b.srv.Shutdown(ctx)
	b.die()
	b.wg.Wait()
}

// port reports the address the bridge actually bound (tests ask for :0).
func (b *bridge) port() int {
	if b.ln == nil {
		return 0
	}
	addr, ok := b.ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0
	}
	return addr.Port
}

// authorized checks the shared boot secret. The scheme is required: without
// it, a bare token in the header would authenticate, and so would a header
// that merely happened to equal the token.
func (b *bridge) authorized(r *http.Request) bool {
	got, hasScheme := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !hasScheme {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(b.token)) == 1
}

// ---- chat completions ------------------------------------------------------

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
	User     string        `json:"user"`
}

type chatChoice struct {
	Index        int          `json:"index"`
	Message      *chatMessage `json:"message,omitempty"`
	Delta        *chatMessage `json:"delta,omitempty"`
	FinishReason *string      `json:"finish_reason"`
}

type chatResponse struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []chatChoice `json:"choices"`
	Usage   *chatUsage   `json:"usage,omitempty"`
}

type chatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

const bridgeModel = "factor"

// statusHungUp is a completed call that Factor ended.
const statusHungUp = "hung-up"

// finishHangUp is the finish reason that has the shell end the call once the
// caller has heard the reply.
const finishHangUp = "hang_up"

// liveCall is the call a turn is speaking on, for the tool that ends it.
type liveCall struct{ over bool }

type liveCallKey struct{}

func (b *bridge) handleChat(w http.ResponseWriter, r *http.Request) {
	if !b.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req chatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	run := b.runner()
	if run == nil {
		http.Error(w, "the agent loop is not attached to this bridge", http.StatusServiceUnavailable)
		return
	}

	callID := b.resolveCallID(r.Header.Get("X-Factor-Call-Id"))
	info := b.lookupCall(callID)
	caller := b.resolveCaller(info, r, req)
	if caller == "" {
		http.Error(w, "no caller number on the request (X-Factor-Caller)", http.StatusBadRequest)
		return
	}
	// Second gate. The voice shell hangs up on callers who are not on the
	// allowlist; if that ever fails, the agent still never speaks to them.
	// Somebody Factor called is answered whether or not they may call in, but
	// as a guest: a stranger's voice must not reach the user's machine.
	guest := !b.allow(caller)
	if guest && !b.dialled(info, caller) {
		slog.Warn("refusing a voice turn from a caller outside the allowlist", "caller", caller, "call", callID)
		http.Error(w, "caller is not allowed", http.StatusForbidden)
		return
	}

	content := lastUserMessage(req.Messages)
	if strings.TrimSpace(content) == "" {
		http.Error(w, "no user message in the request", http.StatusBadRequest)
		return
	}
	// The goal is Factor's wording, and a yes in it is not the caller's.
	ctx := channel.WithSaid(r.Context(), content)
	if b.firstTurn(info) {
		ctx = channel.WithNewCall(ctx)
		content = brief(info, content, r.Header.Get("X-Factor-Opening") == "cut short")
	}

	// A turn that stops to use tools would otherwise be dead air on the line.
	// What the agent says before reaching for one goes down the wire the
	// moment it says it, as an ordinary content delta — the caller hears
	// "let me look that up" while the looking up happens.
	notice := func(string) {}
	var stream *sseStream
	if req.Stream {
		stream = &sseStream{w: w, id: completionID(callID), created: time.Now().Unix()}
		// The filler writes from a goroutine that can outlive this handler.
		defer stream.seal()
		notice = stream.say
		// And the answer itself goes down the wire as the model writes it,
		// so the shell starts speaking its first sentence while the rest is
		// still being written.
		ctx = channel.WithSpeech(ctx, stream)
	}

	call := &liveCall{}
	ctx = context.WithValue(ctx, liveCallKey{}, call)
	speaker, unheard := "", func() {}
	if b.voices != nil && info != nil {
		asking := b.voices.asked(ctx, &info.voices, strings.Fields(r.Header.Get("X-Factor-Voices")))
		asking.guest = guest
		speaker, unheard = asking.speaker(), asking.unheard
		ctx = channel.WithTalker(ctx, asking)
	}
	// Who else is in the room at the other end is not something the carrier
	// reports, so the audience stays private rather than guessed at.
	audience := ""
	if guest {
		audience = tools.AudienceGuest
		ctx = tools.WithWithheld(ctx, guestMayUse)
	}
	reply, err := run(ctx, content, "phone:"+caller, speaker, audience, notice)
	if r.Context().Err() != nil {
		// Barge-in or hang-up: the shell already abandoned this request.
		unheard()
		return
	}
	if err != nil {
		slog.Error("voice turn failed", "caller", caller, "call", callID, "error", err)
		reply = b.apology
	}
	if strings.TrimSpace(reply) == "" && !stream.spoke() {
		reply = "…"
	}
	reason := "stop"
	// A goodbye that asks something is owed an answer first.
	if call.over && !strings.ContainsAny(reply, "?？؟") {
		reason = finishHangUp
		b.saidGoodbye(info)
	}

	if stream != nil {
		stream.finish(reply, reason)
		return
	}
	writeJSON(w, http.StatusOK, chatResponse{
		ID:      completionID(callID),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   bridgeModel,
		Choices: []chatChoice{{
			Index:        0,
			Message:      &chatMessage{Role: "assistant", Content: reply},
			FinishReason: &reason,
		}},
		Usage: &chatUsage{},
	})
}

// guestMayUse names the tools of a turn with somebody Factor called: ending the
// call, and saving their own voice.
func guestMayUse(tool string) bool {
	return tool == "phone_hang_up" || tool == "voice_speakers"
}

// dialled reports whether this is a call Factor placed to that number.
func (b *bridge) dialled(info *callInfo, number string) bool {
	if info == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return info.placed && info.To == number
}

// resolveCallID maps the tag on a chat request back to the call it belongs to.
func (b *bridge) resolveCallID(header string) string {
	id := strings.TrimSpace(header)
	if id == "" {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if local, ok := b.aliases[id]; ok {
		return local
	}
	return id
}

// lookupCall finds the call a request belongs to. An untagged request while
// one call is up is that call. A tag nobody registered never is: it would put
// a caller who was turned away into the owner's conversation.
func (b *bridge) lookupCall(callID string) *callInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	if info, known := b.calls[callID]; known {
		return info
	}
	if callID == "" && len(b.calls) == 1 {
		for _, only := range b.calls {
			return only
		}
	}
	return nil
}

// resolveCaller identifies the person on the line. The call registry is the
// source of truth — the voice shell registers caller and callee the moment a
// call connects — and the number the shell stamps on each request stands in
// where that registration never arrived.
func (b *bridge) resolveCaller(info *callInfo, r *http.Request, req chatRequest) string {
	if info != nil {
		b.mu.Lock()
		to, from, direction := info.To, info.From, info.Direction
		b.mu.Unlock()
		if direction == directionOutbound && validNumber(to) {
			return to
		}
		if validNumber(from) {
			return from
		}
	}
	if n := normalizeNumber(r.Header.Get("X-Factor-Caller")); validNumber(n) {
		return n
	}
	if n := normalizeNumber(req.User); validNumber(n) {
		return n
	}
	return ""
}

// firstTurn begins a turn of a call and reports whether it is the first. A
// goodbye said before it was not the end.
func (b *bridge) firstTurn(info *callInfo) bool {
	if info == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	first := !info.begun
	info.begun, info.goodbye = true, false
	return first
}

// brief prefixes the first turn of a call Factor placed with why it called and
// what it has already said, so the model goes on from there instead of guessing
// or saying it again.
func brief(info *callInfo, content string, cutShort bool) string {
	if info.Direction != directionOutbound || info.Goal == "" {
		return content
	}
	opened := ""
	if info.Opening != "" {
		opened = fmt.Sprintf(". You opened it by saying: %q", info.Opening)
		if cutShort {
			opened += ", and they spoke before you had finished, so they may not have heard why you are calling"
		}
	}
	return fmt.Sprintf("[voice call you initiated: %s%s]\n%s", info.Goal, opened, content)
}

func lastUserMessage(messages []chatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messages[i].Content
		}
	}
	return ""
}

// sseStream emits one turn as a spec-shaped chat-completion stream. The
// answer goes out as the model writes it (sseStream is the turn's
// channel.Speech), and a note the agent makes mid-turn is a delta of its own,
// sent while the turn is still running — both are time the caller would
// otherwise spend listening to a silent line. A reply that could not stream
// still arrives as a single delta at the end.
//
// The header is written on the first delta rather than up front, so a turn
// that never says anything until it answers puts exactly the same bytes on
// the wire as it always did.
type sseStream struct {
	w       http.ResponseWriter
	id      string
	created int64

	// The turn's own notes used to arrive on the turn's goroutine and
	// nothing else wrote here. The filler writes from a goroutine of its
	// own, so two writers can reach one ResponseWriter — and interleaved
	// halves of two SSE frames are not a late line, they are a stream the
	// shell cannot parse at all.
	mu     sync.Mutex
	open   bool
	sealed bool
	notes  int
	// mid says a stretch of streamed speech has begun and not ended.
	mid bool
	// delivered says the answer has already gone out as it was written.
	delivered bool
}

var _ channel.Speech = (*sseStream)(nil)

// Say implements channel.Speech: a fragment of the answer, as written.
func (s *sseStream) Say(text string) {
	if text == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return
	}
	s.mid = true
	s.beginLocked()
	s.notes++
	s.chunkLocked(chatMessage{Content: text}, nil)
}

// Pause implements channel.Speech. The line break tells the shell the sentence
// is over, so "Ya lo busco." is said before the search and not after it.
func (s *sseStream) Pause() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed || !s.mid {
		return
	}
	s.mid = false
	s.chunkLocked(chatMessage{Content: "\n"}, nil)
}

// Delivered implements channel.Speech.
func (s *sseStream) Delivered() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delivered = true
}

// beginLocked opens the stream. Every caller already holds mu.
func (s *sseStream) beginLocked() {
	if s.open {
		return
	}
	s.open = true
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache")
	s.w.Header().Set("Connection", "keep-alive")
	s.w.WriteHeader(http.StatusOK)
	s.chunkLocked(chatMessage{Role: "assistant"}, nil)
}

func (s *sseStream) chunkLocked(delta chatMessage, reason *string) {
	payload, err := json.Marshal(chatResponse{
		ID:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   bridgeModel,
		Choices: []chatChoice{{Index: 0, Delta: &delta, FinishReason: reason}},
	})
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", payload)
	s.flush()
}

func (s *sseStream) flush() {
	if flusher, ok := s.w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// say speaks one mid-turn note into the live stream — the turn's own, or the
// filler's from a goroutine beside it.
func (s *sseStream) say(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The turn is over and the handler has let go of the ResponseWriter, or
	// is about to: a note arriving now is not late, it is a write to a dead
	// stream. And once the answer has begun it covers for nothing, and would
	// land in the middle of a sentence.
	if s.sealed || s.mid || s.delivered {
		return
	}
	s.beginLocked()
	s.notes++
	s.chunkLocked(chatMessage{Content: line + "\n"}, nil)
}

// spoke reports whether anything has already reached the caller, so an empty
// answer after a note is silence rather than a placeholder read aloud.
func (s *sseStream) spoke() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notes > 0
}

// seal refuses anything written from here on.
func (s *sseStream) seal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sealed = true
}

func (s *sseStream) finish(reply, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sealed = true
	s.beginLocked()
	if reply != "" && !s.delivered {
		s.chunkLocked(chatMessage{Content: reply}, nil)
	}
	s.chunkLocked(chatMessage{}, &reason)
	_, _ = fmt.Fprint(s.w, "data: [DONE]\n\n")
	s.flush()
}

func completionID(callID string) string {
	if callID == "" {
		return fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	return "chatcmpl-" + callID
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// ---- speech ----------------------------------------------------------------

// speechUpstream is the text-to-speech server behind the bridge.
type speechUpstream struct {
	baseURL string
	token   string // "" for a server the user runs, which is not handed ours
}

// maxSpeechBytes bounds one synthesized clip: about ten minutes of it.
const maxSpeechBytes = 30 << 20

func (b *bridge) bindSpeech(up speechUpstream) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.speech = up
}

// maxHeardBytes bounds one utterance: twice the longest the shell holds.
const maxHeardBytes = 60 * 2 * TranscriberRate

func (b *bridge) bindHearing(t Transcriber) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hearing = t
}

// handleTranscription reads what a caller said, given as headerless 16 kHz
// PCM, the way the microphone channel reads it: same transcribers, and the
// same lines nobody said left out.
func (b *bridge) handleTranscription(w http.ResponseWriter, r *http.Request) {
	if !b.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	pcm, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHeardBytes))
	if err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	b.mu.Lock()
	hearing := b.hearing
	b.mu.Unlock()
	// A question is on its way, and outlives this request.
	b.warming.Warm(context.WithoutCancel(r.Context()))
	heard := map[string]string{}
	info := b.lookupCall(b.resolveCallID(r.Header.Get("X-Factor-Call-Id")))
	tellVoice := func() { heard["voice"] = b.voices.listen(context.WithoutCancel(r.Context()), &info.voices, pcm) }
	recognizes := b.voices != nil && info != nil
	after := recognizes && b.voices.slow.Load()
	if recognizes && !after {
		tellVoice()
	}
	text, err := hearing.Transcribe(r.Context(), pcm)
	if err != nil {
		if r.Context().Err() == nil {
			slog.Warn("could not transcribe a caller", "error", err)
		}
		http.Error(w, "the transcriber did not answer", http.StatusBadGateway)
		return
	}
	if NoiseOnly(text) {
		text = ""
	}
	if after && text != "" {
		tellVoice()
	}
	heard["text"] = text
	writeJSON(w, http.StatusOK, heard)
}

// handleSpeech renders one sentence of a call on the local speech server and
// levels it on the way back. The voice shell fetches its audio here rather
// than from the server itself because a synthesizer renders each sentence at a
// loudness of its own, and a phone held to the ear is where that is heard most.
func (b *bridge) handleSpeech(w http.ResponseWriter, r *http.Request) {
	if !b.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	b.mu.Lock()
	up := b.speech
	b.mu.Unlock()
	if up.baseURL == "" {
		http.Error(w, "no local text-to-speech server is configured", http.StatusServiceUnavailable)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		up.baseURL+"/audio/speech", http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if up.token != "" {
		req.Header.Set("Authorization", "Bearer "+up.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// A caller who talks over a sentence leaves it unrendered.
		if r.Context().Err() == nil {
			slog.Warn("the text-to-speech server did not answer a call", "error", err)
		}
		http.Error(w, "the text-to-speech server did not answer", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	audio, err := io.ReadAll(io.LimitReader(resp.Body, maxSpeechBytes))
	if err != nil {
		if r.Context().Err() == nil {
			slog.Warn("the text-to-speech server stopped mid-sentence", "error", err)
		}
		http.Error(w, "the text-to-speech server stopped mid-sentence", http.StatusBadGateway)
		return
	}
	if resp.StatusCode == http.StatusOK {
		clarity.Speech(audio)
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(audio)
}

// ---- call lifecycle --------------------------------------------------------

type callEvent struct {
	Event  string `json:"event"` // call_started | call_ended
	CallID string `json:"call_id"`
	// SessionID is the voice shell's own id for the call, which is what it
	// tags chat requests with. An outbound call has both: the id
	// Factor was handed when it asked for the call, and the one the shell
	// learned when the carrier connected it.
	SessionID  string `json:"session_id"`
	From       string `json:"from"`
	To         string `json:"to"`
	Direction  string `json:"direction"`
	Status     string `json:"status"`
	Transcript string `json:"transcript"`
}

// registerOutbound records where an outbound call was asked for, before the
// shell reports anything, so its outcome lands in the right conversation.
func (b *bridge) registerOutbound(callID, to, goal, opening string, from origin) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls[callID] = &callInfo{
		To:        normalizeNumber(to),
		Direction: directionOutbound,
		Goal:      goal,
		Opening:   opening,
		Origin:    from,
		placed:    true,
		at:        time.Now(),
	}
}

func (b *bridge) handleCallEvent(w http.ResponseWriter, r *http.Request) {
	if !b.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var ev callEvent
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&ev); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	switch ev.Event {
	case "call_started":
		b.callStarted(ev)
	case "call_ended":
		b.callEnded(ev)
	default:
		http.Error(w, "unknown event "+ev.Event, http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (b *bridge) callStarted(ev callEvent) {
	b.warming.Warm(context.Background())
	b.mu.Lock()
	defer b.mu.Unlock()
	info, known := b.calls[ev.CallID]
	if !known {
		info = &callInfo{Origin: origin{}}
		b.calls[ev.CallID] = info
	}
	if ev.SessionID != "" && ev.SessionID != ev.CallID {
		b.aliases[ev.SessionID] = ev.CallID
	}
	info.From = normalizeNumber(ev.From)
	if to := normalizeNumber(ev.To); to != "" {
		info.To = to
	}
	if ev.Direction != "" {
		info.Direction = ev.Direction
	}
	if info.Direction == "" {
		info.Direction = directionInbound
	}
	slog.Info("call started", "call", ev.CallID, "direction", info.Direction, "from", info.From, "to", info.To)
}

// saidGoodbye notes that Factor is ending a call, which whoever asked for it is
// told: one it hung up on was reported as the other person's doing.
func (b *bridge) saidGoodbye(info *callInfo) {
	if info == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	info.goodbye = true
}

func (b *bridge) callEnded(ev callEvent) {
	b.mu.Lock()
	info := b.calls[ev.CallID]
	delete(b.calls, ev.CallID)
	delete(b.aliases, ev.SessionID)
	goodbye := info != nil && info.goodbye
	b.mu.Unlock()

	slog.Info("call ended", "call", ev.CallID, "status", ev.Status)
	if info == nil {
		return
	}
	report := func(voice string) {
		if ev.Status == "completed" && info.Origin.Channel == "phone" && normalizeNumber(info.Origin.ChatID) == info.To {
			return // called back: whoever asked for the call was on it
		}
		status := ev.Status
		if status == "completed" && goodbye {
			status = statusHungUp
		}
		b.report(info.Origin, ev.CallID, info.To, status, ev.Transcript, voice)
	}
	if b.voices == nil {
		report("")
		return
	}
	info.voices.hangUp(info.placed)
	kept := info.placed && info.Origin.Channel != "" && info.voices.anybody()
	if kept {
		b.mu.Lock()
		b.ended[info.Origin.chat()] = endedCall{voices: &info.voices, at: time.Now()}
		b.mu.Unlock()
	}
	settle := func() {
		voice, _ := b.voices.settle(b.life, &info.voices)
		if kept && info.voices.couldBeSaved() {
			voice = "Whoever answered did not have their voice saved. Only if that was asked for, voice_speakers action=introduce still saves it."
		}
		report(voice)
	}
	if info.voices.unread() {
		b.wg.Go(settle) // the shell is waiting for this event to be taken
		return
	}
	settle()
}

// afterCall is whose voice a conversation can still have saved from the last
// call it placed, or nil. While it has another one up, nobody's: that is the
// call it means.
func (b *bridge) afterCall(ctx context.Context) channel.Talker {
	tc := tools.ToolContextFrom(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	from := chat{tc.Channel, tc.ChatID}
	for _, info := range b.calls {
		if info.placed && info.Origin.chat() == from {
			return nil
		}
	}
	last, ok := b.ended[from]
	if !ok || time.Since(last.at) > endedCallKept {
		return nil
	}
	return &caller{voices: b.voices, line: last.voices}
}

// report tells whoever asked for a call how it went. An inbound call has
// nobody to tell: the conversation already happened.
func (b *bridge) report(asked origin, callID, to, status, transcript, voice string) {
	if to != b.owner {
		transcript = theirLine.ReplaceAllString(transcript, "them: ")
	}
	call, note := b.describe(to, callID), strings.TrimSpace(voice+"\n\n"+b.unreported(asked))
	if asked.outcome != nil {
		asked.outcome <- callOutcome(call, status, transcript, note)
		return
	}
	if asked.Channel == "" {
		return
	}
	content := outcomeReport(call, status, transcript, note)
	if asked.Channel == "phone" {
		content += "\nWhoever asked for it is off the line, and what you answer here may never reach them: " +
			"if they are waiting on this call, write to them with message_user."
	}
	b.publish(bus.InboundMessage{
		Channel: asked.Channel,
		ChatID:  asked.ChatID,
		Content: content,
		Time:    time.Now(),
		System:  true, // never the user speaking: must not answer a standing ask_user
	})
}

// theirLine is the shell's name for whoever is at the other end, who is the
// user only on the user's own phone.
var theirLine = regexp.MustCompile(`(?m)^user: `)

// describe names a call the way the model has to tell it from the next one: two
// numbers a digit apart are the same number to it.
func (b *bridge) describe(number, callID string) string {
	var about []string
	if number == b.owner {
		about = append(about, "the user's own phone")
	}
	if callID != "" {
		about = append(about, "call "+callID)
	}
	if len(about) == 0 {
		return number
	}
	return number + " (" + strings.Join(about, ", ") + ")"
}

// unreported names the other calls a conversation has placed and not heard the
// end of, or nothing. A voice shell that died took the end of its calls with it,
// so one is only waited for as long as a call can last.
func (b *bridge) unreported(asked origin) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var up []string
	for id, info := range b.calls {
		if info.placed && info.Origin.chat() == asked.chat() && (b.longest == 0 || time.Since(info.at) < b.longest) {
			up = append(up, b.describe(info.To, id))
		}
	}
	if len(up) == 0 {
		return ""
	}
	slices.Sort(up)
	return "None of this is about the call to " + strings.Join(up, ", or to ") +
		", which has not been reported yet: say nothing of how that one went."
}

// onLine reports whether a number is on a call with Factor.
func (b *bridge) onLine(number string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, info := range b.calls {
		if info.From == number || info.To == number {
			return true
		}
	}
	return false
}

// outcomeReport turns a finished outbound call into the message that re-enters
// the originating session — the background-jobs pattern, so the agent reports
// back wherever the user asked for the call.
func outcomeReport(call, status, transcript, note string) string {
	return "[system] " + callOutcome(call, status, transcript, note) + "\n\nReport the outcome to the user concisely."
}

func callOutcome(call, status, transcript, note string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Outbound call to %s ", call)
	switch status {
	case "completed":
		b.WriteString("finished: the conversation completed.")
	case statusHungUp:
		b.WriteString("finished: you said goodbye and ended it.")
	case "no-answer":
		b.WriteString("was not answered.")
	case "busy":
		b.WriteString("got a busy signal — the line was engaged.")
	case "voicemail":
		b.WriteString("reached voicemail instead of a person.")
	case "failed":
		b.WriteString("failed to connect (the carrier rejected it).")
	case "rejected":
		b.WriteString("was rejected: the number is not on the outbound allowlist.")
	default:
		fmt.Fprintf(&b, "ended with status %q.", status)
	}
	if tail := strings.TrimSpace(transcript); tail != "" {
		// Cut on runes, not bytes: a byte-slice through a multi-byte character
		// would put invalid UTF-8 in front of the model.
		if runes := []rune(tail); len(runes) > transcriptTailLimit {
			tail = "…" + string(runes[len(runes)-transcriptTailLimit:])
		}
		b.WriteString("\nTranscript tail:\n")
		b.WriteString(tail)
	}
	if note != "" {
		b.WriteString("\n\n" + note)
	}
	return b.String()
}

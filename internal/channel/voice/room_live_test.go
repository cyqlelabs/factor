package voice

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/speakers"
	"github.com/cyqlelabs/factor/internal/tools"
)

// The scenario the feature exists for: the owner talks alone, a second voice
// arrives, and from that moment the conversation runs in the room's own
// session under a shared audience — so the memory scope behind it can no
// longer reach what was said in private.
func TestASecondVoiceMovesTheConversationIntoTheRoom(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	alone := h.turn(10 * time.Second)
	if alone.session != sessionKey || alone.audience != "" {
		t.Fatalf("alone: session %q audience %q, want the private session", alone.session, alone.audience)
	}
	h.waitQuiet()

	// A guest speaks. Everything from here is audible to them.
	h.setEmbedding([]float64{0, 1, 0})
	h.say()
	guest := h.turn(10 * time.Second)
	if guest.session != sessionKey+":"+roomSessionSlug {
		t.Errorf("the guest's turn ran in %q, want the room session", guest.session)
	}
	if guest.audience != tools.AudienceShared {
		t.Errorf("the guest's turn ran with audience %q, want shared", guest.audience)
	}
	if guest.speaker != "speaker-2" {
		t.Errorf("the guest went unattributed: %q", guest.speaker)
	}
	h.waitQuiet()

	// And the owner's own next turn is in the room too — this is the leak a
	// per-speaker split cannot close, because the turn is entirely theirs.
	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	withCompany := h.turn(10 * time.Second)
	if withCompany.session != sessionKey+":"+roomSessionSlug {
		t.Errorf("the owner's turn with company ran in %q", withCompany.session)
	}
	if withCompany.audience != tools.AudienceShared {
		t.Errorf("the owner's turn with company ran with audience %q, want shared", withCompany.audience)
	}
}

// The user is told once, before the answer that depends on it. A silent
// switch is untrustworthy in both directions.
func TestTheRoomFlipIsSpokenOnce(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()

	h.setEmbedding([]float64{0, 1, 0})
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()
	announcement := roomChangeLine(roomState{Shared: true}, "")
	if !h.spoke(announcement) {
		t.Fatalf("the flip was never announced; said: %v", h.synthesized())
	}

	// A second guest turn is the same room: saying it again would be noise.
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()
	said := 0
	for _, line := range h.synthesized() {
		if line == announcement {
			said++
		}
	}
	if said != 1 {
		t.Errorf("the flip was announced %d times, want once", said)
	}
}

// Speech the gate turned away never becomes a turn, but it still says who is
// in the room — which is what covers the guest who is talking to the user
// rather than to Factor. Push-to-talk is the cleanest gate to prove it
// through: nothing is ever accepted unless it was armed for, so an utterance
// reaching the room can only have come from the presence path.
func TestUnaddressedSpeechFillsTheRoomWithoutRunningATurn(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) { c.Activation = activationPTT })
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	// The owner is already known; this machine has heard them before.
	h.v.speakers.Enroll(speakers.Reading{Embedding: []float64{1, 0, 0}})
	h.start()

	// A guest says something to the user. Nothing is armed: no turn.
	h.setTranscript("did you see the game last night")
	h.setEmbedding([]float64{0, 1, 0})
	h.say()
	h.noTurn(2 * time.Second)
	waitUntil(t, func() bool { return h.v.room.snapshot(time.Now()).Shared })

	// The very next thing the owner asks is already answered to the room.
	h.setTranscript("what is on my calendar")
	h.setEmbedding([]float64{1, 0, 0})
	h.v.ArmPTT()
	h.say()
	call := h.turn(10 * time.Second)
	if call.audience != tools.AudienceShared {
		t.Errorf("audience = %q, want shared before the guest ever addressed Factor", call.audience)
	}
	if call.session != sessionKey+":"+roomSessionSlug {
		t.Errorf("session = %q, want the room session", call.session)
	}
}

// Reading the room must not teach it: ambient chatter would otherwise mint
// profiles from a television and steal the name a short follow-up inherits.
func TestPresenceReadingHasNoSideEffects(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) { c.Activation = activationPTT })
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	h.v.speakers.Enroll(speakers.Reading{Embedding: []float64{1, 0, 0}})
	h.start()

	// One real turn, so there is a sticky speaker worth stealing.
	h.setEmbedding([]float64{1, 0, 0})
	h.v.ArmPTT()
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()

	before := len(h.v.speakers.List())
	lastBefore := h.v.lastSpeakerName()
	if lastBefore == "" {
		t.Fatal("the owner's turn left no sticky speaker to protect")
	}

	h.setEmbedding([]float64{0, 1, 0})
	h.say()
	h.noTurn(2 * time.Second)
	waitUntil(t, func() bool { return h.v.room.snapshot(time.Now()).Shared })

	if after := len(h.v.speakers.List()); after != before {
		t.Errorf("ambient speech enrolled a profile: %d → %d", before, after)
	}
	if got := h.v.lastSpeakerName(); got != lastBefore {
		t.Errorf("ambient speech moved the sticky speaker: %q → %q", lastBefore, got)
	}
}

// With the feature off, everything behaves exactly as it did before it existed.
func TestRoomOffKeepsPerSpeakerSessions(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()

	h.setEmbedding([]float64{0, 1, 0})
	h.say()
	guest := h.turn(10 * time.Second)
	if guest.session != sessionKey+":speaker-2" || guest.audience != "" {
		t.Errorf("with the room off: session %q audience %q", guest.session, guest.audience)
	}
}

func TestHealthAndStatusReportTheRoom(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	h.start()

	read := func() map[string]any {
		t.Helper()
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", h.v.cfg.ControlPort))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return body
	}

	if got := read()["room"]; got != "private" {
		t.Errorf("room = %v, want private", got)
	}
	h.v.room.declare(true, []string{"roxana"}, time.Now())
	body := read()
	if body["room"] != "shared" {
		t.Errorf("room = %v, want shared", body["room"])
	}
	present, _ := body["room_present"].([]any)
	if len(present) != 1 || present[0] != "roxana" {
		t.Errorf("room_present = %v", body["room_present"])
	}

	// Reading the endpoint must not eat the announcement the next turn owes.
	if st := h.v.room.assess(time.Now()); !st.Changed {
		t.Error("the health endpoint consumed the pending transition")
	}
}

// The feature is off unless the machine can tell one voice from another, and
// asking for it anyway is refused rather than silently ignored — a privacy
// setting that quietly does nothing is worse than one that errors.
func TestRoomIsolationNeedsSpeakerID(t *testing.T) {
	on, off := true, false

	cfg := validConfig()
	cfg.RoomIsolation = &on
	cfg.applyDefaults()
	if err := cfg.validate(); err == nil {
		t.Error("room_isolation without speaker_id was accepted")
	}

	if (&Config{}).roomIsolation() {
		t.Error("room isolation is on without speaker_id")
	}
	if !(&Config{SpeakerID: true}).roomIsolation() {
		t.Error("speaker_id alone should bring room isolation with it")
	}
	if (&Config{SpeakerID: true, RoomIsolation: &off}).roomIsolation() {
		t.Error("an explicit off was ignored")
	}
}

func TestRoomTimeoutDefaults(t *testing.T) {
	cfg := validConfig()
	cfg.applyDefaults()
	if cfg.RoomTimeoutMinutes != defaultRoomTimeoutMinutes {
		t.Errorf("room_timeout_minutes = %d, want %d", cfg.RoomTimeoutMinutes, defaultRoomTimeoutMinutes)
	}
}

// A speaker renamed into the room's slug would inherit the whole room's
// conversation.
func TestRoomSlugIsReservedAgainstSpeakerNames(t *testing.T) {
	s := speakers.Open(t.TempDir())
	name := s.Enroll(speakers.Reading{Embedding: vec(1, 0)})
	if err := s.Rename(name, "Room"); err == nil {
		t.Error("a speaker was renamed into the room session")
	}
	if err := s.Rename(name, "Roxana"); err != nil {
		t.Errorf("an ordinary rename was refused: %v", err)
	}
}

func TestRoomToolDrivesTheRoom(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	tool := &roomTool{voice: h.v}

	res := tool.Execute(context.Background(), map[string]any{"action": "status"})
	if res.IsError || !strings.Contains(res.ForLLM, "private") {
		t.Errorf("status on an empty room = %+v", res)
	}

	res = tool.Execute(context.Background(), map[string]any{
		"action": "company", "names": []any{"Roxana", 7, "  "},
	})
	if res.IsError || !strings.Contains(res.ForLLM, "Roxana") {
		t.Errorf("company = %+v", res)
	}
	// A shared reading must say how the user's word corrects it: the
	// microphone hears arrivals, never departures.
	if !strings.Contains(res.ForLLM, "action=alone") {
		t.Errorf("a shared room never offered the correction: %+v", res)
	}

	// Emptying the room takes the user's own words, said now.
	if res := tool.Execute(context.Background(), map[string]any{"action": "left", "names": []any{"Roxana"}}); !res.IsError {
		t.Errorf("left with no quote was accepted: %+v", res)
	}
	h.v.noteUtterance("Roxana just left, it's the two of us.")
	if res := tool.Execute(context.Background(), map[string]any{"action": "left", "names": []any{"Roxana"}, "quote": "she went home"}); !res.IsError {
		t.Errorf("left on words the user never said was accepted: %+v", res)
	}
	res = tool.Execute(context.Background(), map[string]any{"action": "left", "names": []any{"Roxana"}, "quote": "Roxana just left"})
	if res.IsError || !strings.Contains(res.ForLLM, "private") {
		t.Errorf("left = %+v", res)
	}

	if res := tool.Execute(context.Background(), map[string]any{"action": "left", "quote": "Roxana just left"}); !res.IsError {
		t.Error("left with nobody named was accepted")
	}

	tool.Execute(context.Background(), map[string]any{"action": "company"})
	if res := tool.Execute(context.Background(), map[string]any{"action": "alone", "quote": "poné otra canción"}); !res.IsError {
		t.Errorf("alone on a request for music was accepted: %+v", res)
	}
	h.v.noteUtterance("Bueno, ya estamos solos.")
	res = tool.Execute(context.Background(), map[string]any{"action": "alone", "quote": "ya estamos solos"})
	if res.IsError || !strings.Contains(res.ForLLM, "private") {
		t.Errorf("alone = %+v", res)
	}
	// Said, but not now: a line from two minutes ago is history, not evidence.
	tool.Execute(context.Background(), map[string]any{"action": "company"})
	h.v.mu.Lock()
	for i := range h.v.recent {
		h.v.recent[i].at = h.v.recent[i].at.Add(-recentWindow - time.Second)
	}
	h.v.mu.Unlock()
	if res := tool.Execute(context.Background(), map[string]any{"action": "alone", "quote": "ya estamos solos"}); !res.IsError {
		t.Errorf("alone on stale words was accepted: %+v", res)
	}

	if res := tool.Execute(context.Background(), map[string]any{"action": "sideways"}); !res.IsError {
		t.Error("an unknown action was accepted")
	}

	off := &roomTool{voice: &Voice{}}
	if res := off.Execute(context.Background(), map[string]any{"action": "status"}); !res.IsError {
		t.Error("the tool worked with room isolation off")
	}
}

func TestRoomToolIsOfferedOnlyWithTheRoomOn(t *testing.T) {
	h := newVoiceHarness(t, nil)
	if hasTool(h.v.Toolset(), "room") {
		t.Error("the room tool was offered with the feature off")
	}
	h.enableRoom(time.Hour)
	if !hasTool(h.v.Toolset(), "room") {
		t.Error("the room tool is missing with the feature on")
	}
}

func hasTool(set []tools.Tool, name string) bool {
	for _, tool := range set {
		if tool.Name() == name {
			return true
		}
	}
	return false
}

func TestStatusLineSaysWhenTheRoomIsShared(t *testing.T) {
	shared := Status{Configured: true, Enabled: true, Tier: "local", Activation: "always",
		Listening: true, Room: "shared"}
	if !strings.Contains(shared.Line(), "room shared") {
		t.Errorf("status line = %q", shared.Line())
	}
	private := shared
	private.Room = "private"
	if strings.Contains(private.Line(), "room") {
		t.Errorf("a private room was announced: %q", private.Line())
	}
}

// Declaring company cannot take effect by relabelling a turn that is already
// running: that turn was assembled for an empty room, its context holds
// whatever private memory was recalled into it, and the tool changing a flag
// does not take any of it back. So the turn ends where it stands and the same
// utterance is asked again under the shared session — which is the only
// version of "only shared memory is recalled" that is true when it is said.
func TestDeclaringCompanyMidTurnRunsTheTurnAgainUnderTheSharedRoom(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	tool := &roomTool{voice: h.v}

	calls := make(chan turnCall, 4)
	h.v.BindTurnRunner(func(ctx context.Context, content, session, speaker, audience string, notice func(string)) (string, error) {
		calls <- turnCall{content: content, session: session, audience: audience}
		if audience == "" {
			// The user says somebody just walked in, so the model records it
			// exactly as the tool's description tells it to: right away.
			res := tool.Execute(ctx, map[string]any{"action": "company", "names": []any{"Roxana"}})
			if res.IsError {
				return "", fmt.Errorf("room tool: %s", res.ForLLM)
			}
			if !strings.Contains(res.ForLLM, "say nothing more") {
				t.Errorf("the tool did not tell the model this turn is over: %q", res.ForLLM)
			}
			<-ctx.Done() // the turn was cancelled under it
			return "the answer nobody should hear", ctx.Err()
		}
		return "we have company", nil
	})

	st := h.v.room.assess(time.Now())
	if st.Shared {
		t.Fatal("the room did not start private")
	}
	h.v.turn(context.Background(), "what is my passport number", speakerIdentity{}, st, time.Time{})

	first := <-calls
	if first.audience != "" || first.session != sessionKey {
		t.Errorf("the first turn ran as %+v, want the private session", first)
	}
	select {
	case second := <-calls:
		if second.audience != tools.AudienceShared {
			t.Errorf("the re-run turn's audience = %q, want shared", second.audience)
		}
		if second.session != sessionKey+":"+roomSessionSlug {
			t.Errorf("the re-run turn's session = %q, want the room's", second.session)
		}
		if second.content != "what is my passport number" {
			t.Errorf("the re-run turn asked %q, want the user's own words", second.content)
		}
	default:
		t.Fatal("the turn was not run again under the shared room")
	}
	select {
	case extra := <-calls:
		t.Errorf("a third turn ran: %+v", extra)
	default:
	}
}

// The same tool call inside a turn that is already shared changes nothing:
// there is nothing to take back, and re-running would loop.
func TestDeclaringCompanyInASharedTurnDoesNotReRunIt(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	tool := &roomTool{voice: h.v}

	calls := make(chan turnCall, 4)
	h.v.BindTurnRunner(func(ctx context.Context, content, session, speaker, audience string, _ func(string)) (string, error) {
		calls <- turnCall{content: content, session: session, audience: audience}
		res := tool.Execute(ctx, map[string]any{"action": "company", "names": []any{"Ada"}})
		if strings.Contains(res.ForLLM, "say nothing more") {
			t.Error("a turn that was already shared was told to stop")
		}
		return "noted", nil
	})

	h.v.room.declare(true, []string{"Roxana"}, time.Now())
	st := h.v.room.assess(time.Now())
	if !st.Shared {
		t.Fatal("the room is not shared")
	}
	h.v.turn(context.Background(), "hello", speakerIdentity{}, st, time.Time{})

	if len(calls) != 1 {
		t.Errorf("%d turns ran, want the one", len(calls))
	}
}

// A background job that finished, or a scheduled task landing here, is
// composed for the room as it is at that moment — which is what Audiencer is
// asked for. Nothing else on this channel can answer that question.
func TestVoiceReportsTheRoomAsTheAudience(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)

	if got := h.v.Audience("local"); got != "" {
		t.Errorf("Audience() on an empty room = %q, want blank", got)
	}
	h.v.room.declare(true, []string{"Roxana"}, time.Now())
	if got := h.v.Audience("local"); got != tools.AudienceShared {
		t.Errorf("Audience() with company present = %q, want shared", got)
	}
	// And with the feature off there is nothing to report.
	off := &Voice{}
	if got := off.Audience("local"); got != "" {
		t.Errorf("Audience() with room isolation off = %q, want blank", got)
	}
}

// With company in the room, speech that skips the wake word is taken as a
// request only from a recognised voice. A barge-in cannot be read at all, and
// a stranger answering inside the follow-up window is somebody talking to
// somebody else; both need the wake word. The owner, recognised, still
// answers inside the window without it.
func TestWithCompanyBareSpeechNeedsARecognisedVoice(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) {
		c.Activation = "wake-word"
		c.FollowUpSeconds = 60
	})
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	h.setReplyPCM(clip(120000))
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.setTranscript("factor hello")
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return len(h.speaker.heard()) > 0 })
	h.v.room.declare(true, []string{"Roxana"}, time.Now())

	// Over the reply, unread: a child asking for another game.
	h.setTranscript("me puedes poner otro")
	h.mic.feed(repeat(toneFrame(16000), 12)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)
	h.noTurn(2 * time.Second)
	h.waitQuiet()

	// Inside the window, from a voice nobody knows.
	h.setEmbedding([]float64{0, 1, 0})
	h.setTranscript("and what about tomorrow")
	h.say()
	h.noTurn(2 * time.Second)

	// Inside the window, from the owner.
	h.setEmbedding([]float64{1, 0, 0})
	h.setTranscript("and the day after")
	h.say()
	if call := h.turn(10 * time.Second); !strings.Contains(call.content, "the day after") {
		t.Errorf("the owner's answer carried %q", call.content)
	}
	h.waitQuiet()

	// Named, the stranger is heard.
	h.setEmbedding([]float64{0, 1, 0})
	h.setTranscript("factor what about tomorrow")
	h.say()
	if call := h.turn(10 * time.Second); !strings.Contains(call.content, "what about tomorrow") {
		t.Errorf("the named request carried %q", call.content)
	}
}

// The floor belongs to whoever spoke last. A user who says something else
// while a turn is being re-scoped has replaced the question, so the pending
// re-run is dropped rather than answered beside the new one.
func TestABargeBeatsAPendingRescope(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	tool := &roomTool{voice: h.v}

	calls := make(chan turnCall, 4)
	h.v.BindTurnRunner(func(ctx context.Context, content, session, speaker, audience string, _ func(string)) (string, error) {
		calls <- turnCall{content: content, session: session, audience: audience}
		if audience == "" {
			tool.Execute(ctx, map[string]any{"action": "company", "names": []any{"Roxana"}})
			h.v.cancelTurn() // the user starts saying something else
			<-ctx.Done()
			return "", ctx.Err()
		}
		return "we have company", nil
	})

	st := h.v.room.assess(time.Now())
	h.v.turn(context.Background(), "what is my passport number", speakerIdentity{}, st, time.Time{})

	if len(calls) != 1 {
		t.Errorf("%d turns ran, want only the one the barge cut off", len(calls))
	}
}

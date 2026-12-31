package voice

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/channel/phone"
	"github.com/cyqlelabs/factor/internal/clarity"
	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/speakers"
	"github.com/cyqlelabs/factor/internal/tools"
)

func init() {
	channel.Register("voice", func(raw json.RawMessage, b *bus.MessageBus) (channel.Channel, error) {
		var cfg Config
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("voice config: %w", err)
		}
		return New(cfg, b)
	})
}

const (
	// sessionKey is the one conversation this channel holds: a machine has
	// one microphone and one user.
	sessionKey = "voice:local"

	// speechReadyWait is how long the first turn may wait for the managed
	// speech server to load its models.
	speechReadyWait = 3 * time.Minute

	// pttWindow is how long an armed push-to-talk waits for the utterance.
	pttWindow = 15 * time.Second

	// ttsChunkChars caps one synthesis call at a paragraph. See speechChunks
	// for how a reply is cut up to it.
	ttsChunkChars = 1200

	// echoSettleMargin is what echoSettle allows for transcription on top of
	// the silence that closes a segment.
	echoSettleMargin = 3 * time.Second

	// outboundQueue is how many bus messages may wait to be said. Deep
	// enough that a turn's notes and its reply never contend, shallow enough
	// that a channel minutes behind says so instead of hoarding.
	outboundQueue = 16

	// holdingGrace is how long a turn may run without a word before the
	// channel says something of its own, and holdingInterval how often it
	// says it again after that.
	//
	// This is the net under the net. A pair of speakers has no typing
	// indicator, so silence is the whole of what the channel can say and two
	// minutes of it reads as a crash — but a canned line is an on-hold
	// message, and the turn itself has two better answers first: what the
	// model says before its own tool call, and the filler the loop writes on
	// a fast model when the model says nothing (see agent.fillerGrace). Both
	// arrive as notices and both restart this clock.
	//
	// So the grace sits past the point where those two have failed rather
	// than past an ordinary answer: three seconds for the filler to fire,
	// fifteen more for its call to give up, and room after that so a line
	// that lands at the edge of its deadline is not chased by this one. What
	// is left over is a chain that is down or a Factor with no provider at
	// all, and there a word nobody wrote still beats the room going quiet.
	holdingGrace    = 25 * time.Second
	holdingInterval = 45 * time.Second
)

// floorWait is how long a message from outside a spoken turn waits for the
// speakers to fall quiet before it is given up on.
const floorWait = 2 * time.Minute

// Voice is the PC voice connector. Like the phone it does not publish inbound
// turns onto the bus: an utterance is synchronous — the user is standing
// there — so each one runs directly through the agent loop, and talking over
// the reply cancels the turn. The bus half carries the genuinely asynchronous
// traffic: proactive messages are spoken.
type Voice struct {
	cfg   Config
	home  string
	token string
	env   Env

	speech     *phone.SpeechServer // nil unless a local tier runs on Factor's own server
	speechWait time.Duration

	// How long a turn may run in silence before the channel fills it, and
	// how often it fills it after that. See holdingGrace.
	holdGrace time.Duration
	holdEvery time.Duration

	runner  channel.TurnFunc
	publish func(bus.OutboundMessage) bool

	player *player
	utts   chan capturedUtterance
	// floorHints carries what the transcriber made of a recording back to
	// the detector, which is the one thing it cannot hear for itself.
	floorHints chan floorHint
	// outbound is what the bus hands this channel, kept in the order it
	// arrived. A note from a turn still running and the reply that follows
	// it are two messages, and speaking them out of order is worse than
	// speaking neither — so Send queues here and one goroutine says them.
	outbound chan bus.OutboundMessage

	ctl    *http.Server
	ctlLn  net.Listener
	runCtx context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	ready atomic.Bool
	down  atomic.Value // string: why it cannot listen, "" when fine

	// Microphone gauges for the health endpoint, so "I spoke and nothing
	// happened" is answerable with one curl: the live level, the learned
	// noise floor, and whether the stream is digitally silent — the
	// signature of capturing the wrong device.
	micLevel  atomic.Uint64 // float64 bits
	micFloor  atomic.Uint64 // float64 bits
	micSilent atomic.Bool
	// lastTurn is the newest spoken turn's clock, for /health. See turnClock.
	lastTurn atomic.Pointer[turnLatency]
	// warming opens the model's connections as a sentence begins.
	warming channel.Warmer

	// speakMu keeps one voice in the room: a note from a turn still working,
	// the answer that follows it, and a proactive message all reach for the
	// same speakers, and they must queue rather than mix.
	speakMu sync.Mutex

	// echo remembers what was recently sent to the speakers, so a barged
	// utterance that is the agent's own voice off the walls is recognized
	// instead of answered.
	echo echoTracker

	// speakers is who this machine knows by voice; nil when speaker
	// identification is off. embedFailing keeps the embedding outage warning
	// to one line instead of one per utterance.
	speakers     *speakers.Store
	embedFailing atomic.Bool
	// owed is something about the saved voices that the next answer opens
	// with, and askedNames that everybody was asked for theirs again.
	owed       atomic.Pointer[string]
	askedNames atomic.Bool

	// room is who is within earshot; nil when room isolation is off. It is
	// fed by every utterance the microphone resolves, including the ones the
	// activation gate turns away — somebody talking to you rather than to
	// Factor is still somebody in the room.
	room *room

	// sound is what Factor is playing into the room besides its voice — the
	// media player — nil where nothing was bound. Music on the speakers is
	// sound the microphone hears like any other: it raises the detector's
	// bar the way the agent's own voice does, it is held down while anybody
	// talks, and audio it was in is never read for who is in the room.
	sound channel.Sound

	mu            sync.Mutex
	stopped       bool
	effective     Config
	client        *speechClient
	turnID        int
	turnCancel    context.CancelFunc
	turnShared    bool // the room the live turn was claimed for
	turnRescope   bool // that room filled up while it was running
	pttUntil      time.Time
	windowUntil   time.Time
	lastChime     time.Time
	lastSpeaker   string
	lastSpeakerAt time.Time
	// unknown is what the voice talking now has said, where it is nobody's yet.
	unknown []speakers.Reading
	// met is the turn that asked each voice without a name whose it is, by what
	// it is saved as, or by "" where it is not.
	met map[string]*talker
	// recent is what the user said on the microphone lately, the evidence
	// the room tool demands before it empties the room: an "everyone left"
	// has to be quoted from something said now, not remembered from history.
	recent []spokenLine
}

// spokenLine is one accepted utterance and when it was said.
type spokenLine struct {
	text string
	at   time.Time
}

// recentWindow is how long an utterance counts as "just said" for the room
// tool; recentKeep is how many are kept.
const (
	recentWindow = 2 * time.Minute
	recentKeep   = 4
)

// BindSound tells the channel what Factor plays into the room besides its
// own voice. Bound before Start.
func (v *Voice) BindSound(s channel.Sound) { v.sound = s }

// noteUtterance remembers something the user just said, for saidRecently.
func (v *Voice) noteUtterance(text string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.recent = append(v.recent, spokenLine{text: text, at: time.Now()})
	if len(v.recent) > recentKeep {
		v.recent = v.recent[len(v.recent)-recentKeep:]
	}
}

// saidRecently reports whether quote is a run of words the user said on the
// microphone within recentWindow. Punctuation and case do not count; the
// words do.
func (v *Voice) saidRecently(quote string) bool {
	want := normalizeWords(quote)
	if want == "" {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, line := range v.recent {
		if time.Since(line.at) > recentWindow {
			continue
		}
		if strings.Contains(" "+normalizeWords(line.text)+" ", " "+want+" ") {
			return true
		}
	}
	return false
}

// normalizeWords lowercases text and keeps only its letters and digits,
// single-spaced, so a quote survives a transcriber's punctuation.
func normalizeWords(text string) string {
	var b strings.Builder
	space := true
	for _, r := range strings.ToLower(text) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			space = false
		case !space:
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// New builds the connector from an already-decoded config section.
func New(cfg Config, b *bus.MessageBus) (*Voice, error) {
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("voice: %w", err)
	}
	publish := func(bus.OutboundMessage) bool { return false }
	if b != nil {
		publish = b.PublishOutbound
	}
	v := &Voice{
		cfg:        cfg,
		home:       config.Home(),
		token:      newToken(),
		env:        DefaultEnv(),
		publish:    publish,
		speechWait: speechReadyWait,
		holdGrace:  holdingGrace,
		holdEvery:  holdingInterval,
		utts:       make(chan capturedUtterance, 3),
		floorHints: make(chan floorHint, 1),
		outbound:   make(chan bus.OutboundMessage, outboundQueue),
		effective:  cfg,
	}
	if cfg.managedSpeech() {
		v.speech = phone.NewSpeechServer(cfg.SpeechServer, v.home, cfg.Language, v.token,
			cfg.localSTT(), cfg.localTTS(), cfg.SpeakerID)
	}
	if cfg.SpeakerID {
		v.openSpeakers()
	}
	if cfg.roomIsolation() {
		v.room = newRoom(v.home, time.Duration(cfg.RoomTimeoutMinutes)*time.Minute)
	}
	return v, nil
}

func (v *Voice) openSpeakers() {
	v.speakers = speakers.Open(v.home)
	v.speakers.OnRename(v.renameSticky)
}

// newToken mints the boot secret shared with the managed speech server. It
// only ever travels from Factor to its own child, through the environment.
func newToken() string {
	buf := make([]byte, 32)
	token := fmt.Sprintf("factor-%d", time.Now().UnixNano())
	if _, err := rand.Read(buf); err == nil {
		token = hex.EncodeToString(buf)
	}
	config.AddSecret(token)
	return token
}

func (v *Voice) Name() string          { return "voice" }
func (v *Voice) MaxMessageLength() int { return 0 }

// Language is the language the synthesized voice speaks (channel.Localized):
// a reply in any other one is read in its accent and cannot be understood.
func (v *Voice) Language() string { return v.cfg.Language }

// AcceptsSteering marks this channel as one whose replies also arrive through
// Send, so a spoken turn that lands on a busy session is folded into the turn
// already running rather than queued behind it. See channel.Steerable: on a
// microphone the alternative is silence the user cannot tell from a hang.
func (v *Voice) AcceptsSteering() {}

// BindTurnRunner attaches the agent loop; without it Start refuses to open
// the microphone, since nothing could answer.
func (v *Voice) BindTurnRunner(run channel.TurnFunc) { v.runner = run }

// Toolset is the tools that only exist where a microphone does.
func (v *Voice) Toolset() []tools.Tool {
	set := []tools.Tool{&sayTool{voice: v}}
	if v.speakers != nil {
		set = append(set, &speakers.Tool{Store: v.speakers})
	}
	if v.room != nil {
		set = append(set, &roomTool{voice: v})
	}
	return set
}

func (v *Voice) Start(ctx context.Context) error {
	if v.runner == nil {
		return fmt.Errorf("voice: the agent loop is not attached to this channel")
	}
	if _, err := captureCommand(v.env, v.cfg.InputDevice); err != nil {
		return fmt.Errorf("voice: %w", err)
	}
	playback, err := playbackCommand(v.env, v.cfg.OutputDevice)
	if err != nil {
		return fmt.Errorf("voice: %w", err)
	}
	v.player = newPlayer(v.env, playback)

	// The control endpoint is loopback-only and unauthenticated: it can arm
	// the microphone for a quarter of a minute and nothing else, and it is
	// how `factor talk` reaches a channel inside another process.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", v.cfg.ControlPort))
	if err != nil {
		return fmt.Errorf("voice: control endpoint: %w", err)
	}
	v.ctlLn = ln
	v.ctl = &http.Server{Handler: v.controlHandler(), ReadHeaderTimeout: 5 * time.Second}
	v.wg.Add(1)
	go func() {
		defer v.wg.Done()
		_ = v.ctl.Serve(ln)
	}()

	v.runCtx, v.cancel = context.WithCancel(ctx)
	if v.speech != nil {
		v.speech.Start(v.runCtx)
	}
	v.wg.Add(1)
	go v.run(v.runCtx)
	v.wg.Add(1)
	go v.speakOutbound(v.runCtx)

	slog.Info("voice channel ready",
		"activation", v.cfg.Activation, "tier", v.cfg.TierLabel(), "control_port", v.cfg.ControlPort,
		"speaker_id", v.speakers != nil)
	if v.speakers != nil {
		// Who this machine already knows, and the two knobs that decide what
		// it does with a voice it does not: enough to read the decisions that
		// follow without opening the profile file.
		slog.Info("speaker identification on", "known", v.speakers.Summary(),
			"threshold", v.cfg.SpeakerThreshold, "unknown_speaker", v.cfg.UnknownSpeaker)
	}
	return nil
}

func (v *Voice) Stop() error {
	v.mu.Lock()
	v.stopped = true
	v.mu.Unlock()
	if v.cancel != nil {
		v.cancel()
	}
	if v.ctl != nil {
		shutdownCtx, done := context.WithTimeout(context.Background(), 2*time.Second)
		_ = v.ctl.Shutdown(shutdownCtx)
		done()
	}
	if v.speech != nil {
		v.speech.Stop()
	}
	if v.player != nil {
		v.player.stop()
	}
	v.wg.Wait()
	return nil
}

// Send delivers a bus message — a cron result, a finished job, a heartbeat —
// by speaking it once the channel can speak and the floor is free.
func (v *Voice) Send(_ context.Context, msg bus.OutboundMessage) error {
	// An interim arriving here belongs to a turn nobody in this process is
	// running — a finished background job reporting back, a cron result — and
	// speaking it is the only progress that turn can make audible. The notes
	// of a turn this channel runs itself never come this way; they arrive
	// from the turn (see turn), in time to be worth saying.
	if v.runCtx == nil {
		return fmt.Errorf("the voice channel never started")
	}
	if v.runCtx.Err() != nil {
		return fmt.Errorf("the voice channel is stopping")
	}
	select {
	case v.outbound <- msg:
		return nil
	default:
		// The manager retries, which is the right answer: the queue is only
		// this deep behind because the speakers are, and dropping the message
		// here would lose it silently.
		return fmt.Errorf("the voice channel has too much waiting to be said")
	}
}

// speakOutbound says what the bus handed this channel, one message at a time
// and in the order it arrived.
func (v *Voice) speakOutbound(ctx context.Context) {
	defer v.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-v.outbound:
			_ = v.speakWhenIdle(ctx, msg.Content)
		}
	}
}

var _ channel.Warming = (*Voice)(nil)

// BindWarmup implements channel.Warming.
func (v *Voice) BindWarmup(warm func(context.Context)) { v.warming.Bind(warm) }

// spawn tracks a goroutine against shutdown; it refuses once Stop has begun.
func (v *Voice) spawn(f func()) bool {
	v.mu.Lock()
	if v.stopped {
		v.mu.Unlock()
		return false
	}
	v.wg.Add(1)
	v.mu.Unlock()
	go func() {
		defer v.wg.Done()
		f()
	}()
	return true
}

// run resolves the speech tier and keeps the microphone open for as long as
// the channel lives, reopening it with backoff when the helper dies.
func (v *Voice) run(ctx context.Context) {
	defer v.wg.Done()

	// The speech server loads its models first; probing earlier would demote
	// a working local tier to the cloud.
	if v.speech != nil {
		if !v.speech.WaitHealthy(ctx, v.speechWait) {
			slog.Warn("the local speech server is not ready yet", "reason", v.speech.Down())
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	effective, err := resolveAudioTier(probeCtx, v.cfg)
	cancel()
	if err != nil {
		v.setDown("%v", err)
		slog.Error("voice channel cannot listen", "error", err)
		return
	}
	v.mu.Lock()
	v.effective = effective
	v.client = newSpeechClient(effective, v.token)
	v.mu.Unlock()

	v.wg.Add(1)
	go v.utteranceWorker(ctx)

	backoff := 2 * time.Second
	for ctx.Err() == nil {
		opened := time.Now()
		err := v.captureLoop(ctx)
		v.ready.Store(false)
		if ctx.Err() != nil {
			return
		}
		if time.Since(opened) > time.Minute {
			// The stream that just failed had been healthy for a while: this
			// is a fresh incident, not the next retry of the last one, and it
			// should not inherit a backoff the last one ran up.
			backoff = 2 * time.Second
		}
		v.setDown("microphone capture failed: %v", err)
		slog.Warn("microphone capture failed; reopening", "error", err, "backoff", backoff)
		sleepCtx(ctx, backoff)
		if backoff *= 2; backoff > time.Minute {
			backoff = time.Minute
		}
	}
}

// captureLoop reads frames from the capture helper and walks them through the
// segmenter. It owns the barge-in choreography: speech opening during
// playback pauses the reply on the spot, and the utterance's fate — new turn
// or resume — is decided once it has been transcribed.
func (v *Voice) captureLoop(ctx context.Context) error {
	argv, err := captureCommand(v.env, v.cfg.InputDevice)
	if err != nil {
		return err
	}
	stream, err := v.env.Capture(ctx, argv)
	if err != nil {
		return err
	}
	defer stream.Close()

	v.ready.Store(true)
	v.down.Store("")
	slog.Info("listening on the microphone", "helper", argv[0], "activation", v.cfg.Activation)

	// A live microphone always carries noise; an unbroken run of exact-zero
	// samples means the signal path is dead — the wrong device, or a helper
	// whose device was re-enumerated under it, which keeps reading zeroes
	// without ever failing. Warning was not enough for the second case: the
	// reopen path a dead helper takes never ran, and the channel stayed deaf
	// until somebody restarted it. So a dead signal path is handed back as a
	// dead stream, and reopening resolves the device afresh. The silent flag
	// stays up across the reopen until sound actually returns.
	const silentStreamFrames = 10 * 1000 / frameMs
	zeroRun := 0

	seg := newSegmenter(v.cfg.VADRatio, v.cfg.BargeRatio, v.cfg.SilenceMs)
	var guard musicGuard
	var early earlyTracker
	readEarly := v.earlyTranscription()
	frame := make([]byte, frameBytes)
	barged, overlapped, musicIn, ducked := false, false, false, false
	defer func() {
		// A stream that dies mid-sentence must not leave the music held down,
		// nor a read of the sentence running.
		if ducked {
			v.sound.Duck(false)
		}
		early.drop()
	}()
	var utterStart time.Time
	for {
		if _, err := io.ReadFull(stream, frame); err != nil {
			return err
		}
		level := rms(frame)
		select {
		case hint := <-v.floorHints:
			seg.absorb(hint.level, hint.seconds)
		default:
		}
		v.micLevel.Store(math.Float64bits(level))
		v.micFloor.Store(math.Float64bits(seg.floor))
		if level == 0 {
			if zeroRun++; zeroRun >= silentStreamFrames {
				v.micSilent.Store(true)
				return errors.New("the stream carried ten seconds of pure digital silence — if this " +
					"repeats, the device is wrong: list sources and set channels.voice.input_device")
			}
		} else {
			zeroRun = 0
			v.micSilent.Store(false)
		}

		playing, speaking := v.player.sound()
		// Music is sound in the room like the agent's voice is: the
		// detector raises its bar against it rather than opening on every
		// chorus, and the floor is not taught a level the speakers set.
		music := v.sound != nil && v.sound.Sounding()
		volume := 0
		if music {
			volume = v.sound.Volume()
		}
		wasOpen := seg.inSpeech
		started, ended, utterance := seg.push(frame, playing || music, guard.bar(music, volume, time.Now()))
		if music && (wasOpen || started) {
			musicIn = true
		}
		if started && v.sound != nil {
			// Somebody is talking: hold the music down until they stop, so
			// what the transcriber gets is the words and not the record.
			v.sound.Duck(true)
			ducked = true
			if music && !playing {
				// Or the music opened it: see musicGuard.
				guard.start(seg.opened, volume, v.sound.Volume())
			}
		}
		if seg.inSpeech && !started && guard.step(level) == probeMusic {
			seg.drop()
			early.drop()
			v.sound.Duck(false)
			ducked = false
			barged, overlapped, musicIn = false, false, false
			slog.Info("the music opened the microphone; holding it as background from here",
				"level", round2(seg.opened), "volume", guard.volume)
			continue
		}
		if playing && (wasOpen || started) {
			// The agent's voice was in the air while this segment was
			// recording. That is the wider fact than a barge and the one
			// feedback turns on: a user who starts a sentence in the pause
			// before the reply lands still has the microphone open when the
			// speakers begin, and the whole reply goes into the recording
			// behind their words.
			overlapped = true
		}
		if started {
			// The activation windows are judged against this moment, not
			// against when transcription finishes: a long sentence must not
			// outlive the window it was begun in.
			utterStart = time.Now()
			v.warming.Warm(ctx)
		}
		if started && speaking {
			// A barge-in: hold the reply while the utterance is heard out,
			// and remember the context — its transcript will carry the
			// agent's own words from the speakers alongside the user's.
			barged = true
			v.player.pause()
		}
		if !ended {
			if seg.inSpeech && !started {
				// Whose voices it holds is not asked of a recording that has
				// Factor's own voice or the music in it.
				early.step(ctx, v, seg, readEarly, !overlapped && !musicIn)
			}
			continue
		}
		closed := time.Now()
		guard.cancel()
		if ducked {
			v.sound.Duck(false)
			ducked = false
		}
		wasBarge, wasOverlap, wasMusic := barged, overlapped, musicIn
		barged, overlapped, musicIn = false, false, false
		if utterance == nil {
			// Too short to hold a word — a cough. Let the reply go on.
			early.drop()
			slog.Debug("a sound opened the microphone but was too short to keep")
			v.player.resume(ctx)
			continue
		}
		read := early.take()
		slog.Debug("utterance captured", "ms", len(utterance)/2*1000/captureRate,
			"barge", wasBarge, "overlap", wasOverlap, "music", wasMusic, "read_early", read != nil)
		select {
		case v.utts <- capturedUtterance{pcm: utterance, started: utterStart, closed: closed,
			early: read, barged: wasBarge, overlapped: wasOverlap, music: wasMusic}:
		default:
			read.drop()
			slog.Warn("dropping an utterance: transcription is falling behind")
			v.player.resume(ctx)
		}
	}
}

// floorHint is one recording's level and length, handed from the
// transcription worker back to the capture loop once the transcriber has
// found nobody in it.
type floorHint struct {
	level   float64
	seconds float64
}

// hintFloor hands the capture loop a recording the transcriber heard no one
// in, so the detector learns its level as the room's. Only the newest counts:
// a hint the loop has not taken yet is stale the moment a later one exists.
func (v *Voice) hintFloor(pcm []byte) {
	hint := floorHint{level: rms(pcm), seconds: float64(len(pcm)) / 2 / captureRate}
	select {
	case <-v.floorHints:
	default:
	}
	v.floorHints <- hint
}

// capturedUtterance is one segment on its way to transcription; started is
// when its first frame opened the VAD.
type capturedUtterance struct {
	pcm     []byte
	started time.Time
	// closed is when the segmenter closed it, which is when the user is
	// waiting from: every latency the voice logs is measured against it.
	closed time.Time
	// early is its transcript read during the pause that closed it, or nil
	// (see early.go).
	early *earlyRead
	// barged marks one that opened while the agent was speaking: an
	// interruption, and so a turn in its own right even without the wake word.
	barged bool
	// overlapped marks one the agent's voice was in the air for at any point
	// of, a barge included. It is what says the recording holds two voices:
	// its transcript is matched against what was spoken, and its audio is
	// never learned as anybody's — a vector mixing the user with the agent
	// belongs to neither.
	overlapped bool
	// music marks one the media player was sounding during. Its audio holds
	// a record as well as a person and is not read for who is in the room —
	// a song's vocals once read as two guests — and a sentence the gate turns
	// away out of it is not chimed at, since it may well be the lyrics.
	music bool
}

// utteranceWorker transcribes and dispatches off the capture goroutine, so a
// slow transcription never blocks the microphone.
func (v *Voice) utteranceWorker(ctx context.Context) {
	defer v.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case utterance := <-v.utts:
			v.handleUtterance(ctx, utterance)
		}
	}
}

func (v *Voice) handleUtterance(ctx context.Context, utterance capturedUtterance) {
	text, early, waited, err := v.transcribeUtterance(ctx, utterance)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("transcription failed", "error", v.redact(err))
		}
		v.player.resume(ctx)
		return
	}
	dec := v.gate(text, utterance.started, utterance.barged, utterance.overlapped)
	if dec.noise && !utterance.overlapped && !utterance.music {
		// A sound nobody spoke in is what the room sounds like, and the
		// detector cannot learn that on its own — see segmenter.absorb. Not
		// one the agent's own voice was in: that level is the speakers'.
		v.hintFloor(utterance.pcm)
	}
	var heard heardVoices
	switch {
	case dec.accept && dec.bare && v.room.snapshot(utterance.started).Shared:
		// With company in the room, speech that did not name Factor is taken
		// as addressed to it only from a voice that was recognised. Talking
		// over the reply and answering inside the follow-up window are how
		// the owner speaks without the wake word, and how a room full of
		// people talking to each other reaches the agent by accident: of the
		// four such turns a month of shared-room logs held — "Halloween.",
		// "Lo va a ser.", a child asking for another game, and a "No." —
		// none was a request, and one cancelled the music being asked for.
		// The chime that answers a sentence turned away says what is
		// missing.
		heard = v.presenceOf(ctx, utterance)
		if heard.speaker.via == viaMatch {
			heard = v.identifySpeaker(ctx, utterance)
		} else {
			dec = decision{}
		}
	case dec.accept:
		heard = v.identifySpeaker(ctx, utterance)
	case v.room != nil && !dec.echo && !dec.noise:
		// Speech the gate turned away still says who is in the room. Reading
		// it costs one embedding and buys the case that matters most: a guest
		// who has been talking to the user for ten minutes is known to be
		// there before they ever address Factor, so the first private thing
		// asked after they walked in is already answered to the room.
		//
		// Speech is the word that matters: an utterance the transcriber
		// returned nothing for holds no person, and one that came back as a
		// subtitle credit holds a television. Reading either names somebody
		// out of a door slam — on this machine that has read as a voice at
		// 0.40 against the owner's own profile — and declares a room shared
		// on the strength of it. Nearly a fifth of what the detector opens
		// transcribes to nothing, so skipping it is also the cheapest
		// round-trip in the loop: the one not taken.
		heard = v.presenceOf(ctx, utterance)
	}
	who := heard.speaker
	pending := v.room.heard(heard.present, v.speakerProfilesExist(), utterance.started)
	st := v.room.snapshot(utterance.started)
	// "Stop", "next", "louder": said where they mean something, they are
	// done here rather than sent to the model. See instant.
	cmd := cmdNone
	if dec.accept {
		cmd = v.instantFor(dec.text)
	}
	if dec.accept && cmd == cmdNone {
		// Only a turn consumes the flip: the announcement is owed to somebody
		// who is listening, and the next reply is when it becomes true.
		st = v.room.assess(utterance.started)
	}
	// One line per detected utterance: what was heard and what became of it.
	// This is what turns "I spoke and nothing happened" into a diagnosis —
	// no line means the voice never reached the VAD, an empty text means the
	// transcriber filtered it, "ignored" means the gate did, and "echo" means
	// it was the agent's own voice back off the speakers.
	action := "ignored"
	switch {
	case dec.accept && cmd != cmdNone:
		action = "command"
	case dec.accept:
		action = "turn"
	case dec.acknowledge:
		action = "acknowledge"
	case dec.echo:
		action = "echo"
	case dec.noise && text != "":
		// Distinct from "ignored", which is the gate deciding a real sentence
		// was not addressed to Factor. This is the transcriber handing back
		// something nobody said.
		action = "noise"
	}
	fields := []any{"text", text, "action", action}
	if !utterance.closed.IsZero() {
		// How long the transcript kept the user waiting once they had
		// stopped, and whether it was read during the pause: the first
		// number to look at when a reply feels slow to start.
		fields = append(fields, "stt_ms", waited.Milliseconds())
		if early {
			fields = append(fields, "early", true)
		}
	}
	if cmd != cmdNone {
		fields = append(fields, "command", instantNames[cmd])
	}
	if utterance.music {
		fields = append(fields, "music", true)
	}
	if v.speakers != nil && (dec.accept || who.via != "") {
		fields = append(fields, who.logFields(sessionFor(who, st.Shared), dec.accept)...)
	}
	// How many distinct people were in this one recording. Worth a field only
	// when it is more than one, which is the case the split exists for and
	// the case a reader is trying to confirm.
	if len(heard.present) > 1 {
		fields = append(fields, "voices", len(heard.present))
	}
	if v.room != nil {
		fields = append(fields, "room", st.label(), "present", strings.Join(st.Present, ", "))
		// Unmatched speech still short of declaring anybody, so a guest the
		// room has not yet noticed reads as a count climbing, not as silence.
		if pending > 0 && !st.Shared {
			fields = append(fields, "stranger", round2(pending))
		}
	}
	slog.Info("voice heard", fields...)
	switch {
	case dec.accept && cmd != cmdNone:
		v.noteUtterance(text)
		v.runInstant(ctx, cmd, func() {
			// The player could not do it: the sentence is a request after
			// all, and goes to the model like any other.
			v.player.stop()
			v.cancelTurn()
			st := v.room.assess(time.Now())
			v.spawn(func() { v.turn(ctx, dec.text, who, st, utterance.closed) })
		})
	case dec.accept:
		v.noteUtterance(text)
		// The new utterance owns the floor: whatever was playing is over,
		// and a turn still thinking answers a question nobody is waiting on.
		v.player.stop()
		v.cancelTurn()
		v.spawn(func() { v.turn(ctx, dec.text, who, st, utterance.closed) })
	case dec.acknowledge:
		v.player.stop()
		v.spawn(func() { v.speak(ctx, ackLine(v.cfg.Language)) })
	default:
		if dec.turnedAway() && !utterance.music {
			v.chime(ctx)
		}
		v.player.resume(ctx)
	}
}

// decision is what the activation gate makes of one transcribed utterance.
type decision struct {
	accept      bool
	bare        bool // accepted without the wake word: a barge-in, or inside the follow-up window
	acknowledge bool // the bare wake word: attention, not a request
	echo        bool // the agent's own voice off the speakers, nothing else
	noise       bool // nothing a person said: no transcript, or a subtitle credit
	text        string
}

// turnedAway reports the gate refusing a sentence somebody really said: words,
// and not for Factor. Narrower than the log's "ignored", which also covers an
// utterance the transcriber returned nothing for.
func (d decision) turnedAway() bool {
	return !d.accept && !d.acknowledge && !d.echo && !d.noise
}

// gate decides an utterance's fate. started is when the user began the
// utterance — the windows are held against that moment, because the seconds
// the sentence itself and its transcription take are not the user hesitating.
// barged marks one that opened over the agent's own voice: speech deliberate
// enough to clear the raised barge thresholds is an interruption in its own
// right, so it is accepted without the wake word. overlapped is the wider
// fact — the agent was speaking at some point while this was recording,
// whether or not it had started yet — and it is what decides whether the
// transcript has to be cleaned of the agent's own words.
func (v *Voice) gate(text string, started time.Time, barged, overlapped bool) decision {
	text = strings.TrimSpace(text)
	if text == "" || phone.NoiseOnly(text) {
		return decision{noise: true}
	}
	if overlapped {
		// The speakers' own sound is in this recording. At high volume it
		// survives transcription, and an utterance that is nothing but the
		// agent's recent words is feedback — answering it is the agent
		// talking to itself.
		rest, echoOnly := v.echo.strip(text)
		if echoOnly || rest == "" {
			return decision{echo: true}
		}
		text = rest
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	// An armed push-to-talk admits the next utterance in any mode: it is the
	// rescue for a wake word that misfires.
	if started.Before(v.pttUntil) {
		v.pttUntil = time.Time{}
		return decision{accept: true, text: text}
	}
	switch v.cfg.Activation {
	case activationPTT:
		return decision{}
	case activationWakeWord:
		if stripped, ok := stripWakeWord(text, v.cfg.WakeWord, overlapped); ok {
			if stripped == "" {
				v.windowUntil = time.Now().Add(v.followUp())
				return decision{acknowledge: true}
			}
			return decision{accept: true, text: stripped}
		}
		if barged {
			// Talking over the reply is the interruption; the wake word
			// cannot be required of it, because it is spoken over the agent's
			// own voice — the one word transcription mangles most.
			return decision{accept: true, bare: true, text: text}
		}
		if started.Before(v.windowUntil) {
			return decision{accept: true, bare: true, text: text}
		}
		return decision{}
	default:
		return decision{accept: true, text: text}
	}
}

func (v *Voice) followUp() time.Duration {
	return time.Duration(v.cfg.FollowUpSeconds) * time.Second
}

// turn runs one utterance through the agent loop and speaks the reply.
//
// A turn is claimed for the room it started in, and the room can change while
// it runs — the whole point of the room tool is that somebody who walked in
// silently is announced by the user, mid-sentence. Declaring company cannot
// take effect by relabelling a turn that has already recalled private memory
// into its context: what is in the request is in the request. So the flip
// ends this turn and the same utterance is asked again under the shared
// session, which is the only version of "only shared memory is recalled" that
// is true when it is said.
//
// asked is when the utterance closed, which every latency the turn logs is
// measured from; zero means now.
func (v *Voice) turn(parent context.Context, text string, who speakerIdentity, st roomState, asked time.Time) {
	for {
		rescope := v.runTurn(parent, text, who, st, asked)
		if !rescope || parent.Err() != nil {
			return
		}
		// The room tool has already recorded the company; assess is what
		// turns that into the announcement this turn now owes the user.
		st = v.room.assess(time.Now())
		slog.Info("re-running a turn under the shared room", "session", sessionFor(who, st.Shared))
	}
}

// runTurn runs one utterance to a spoken answer, and reports whether the room
// filled up while it ran — in which case nothing was said and the caller asks
// again under the shared scope.
func (v *Voice) runTurn(parent context.Context, text string, who speakerIdentity, st roomState, asked time.Time) (rescope bool) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	clock := newTurnClock(asked)
	ctx = withClock(ctx, clock)
	outcome := outcomeCut
	defer func() { v.noteAnswered(clock, outcome) }()
	v.mu.Lock()
	v.turnID++
	id := v.turnID
	v.turnCancel = cancel
	v.turnShared = st.Shared
	v.turnRescope = false
	v.mu.Unlock()
	defer func() {
		v.mu.Lock()
		if v.turnID == id {
			v.turnCancel = nil
			rescope = v.turnRescope
			v.turnRescope = false
		}
		v.mu.Unlock()
	}()

	// The room's flip is said out loud before the answer that depends on it,
	// so a user who has just been made discreet knows why — a silent switch
	// is untrustworthy in both directions, and the one that goes quiet about
	// the user's own calendar reads as a fault rather than a courtesy.
	if st.Changed {
		v.speak(ctx, roomChangeLine(st, v.cfg.Language))
	}
	if line := v.owed.Swap(nil); line != nil {
		v.speak(ctx, *line)
	}
	// Whatever the turn does not say for itself, the channel says. See
	// holdingGrace.
	held := v.hold(ctx)
	// What the agent says before a tool call is spoken as it happens, on its
	// own goroutine: the point of a filler line is to fill the time the tools
	// take, not to be queued behind them. speak serialises it against the
	// answer, so the two arrive in the order they were written.
	var notes sync.WaitGroup
	notice := func(line string) {
		held.mark()
		notes.Add(1)
		if !v.spawn(func() { defer notes.Done(); v.speak(ctx, line) }) {
			notes.Done()
		}
	}
	// And what the model writes is spoken while it writes it. See liveSpeech.
	live := v.newLiveSpeech(ctx, held)
	asking := &talker{voice: v}
	defer func() {
		if ctx.Err() != nil {
			asking.unheard()
		}
	}()
	ctx = channel.WithTalker(channel.WithSpeech(ctx, live), asking)
	reply, err := v.runner(ctx, text, sessionFor(who, st.Shared), who.attributed(), st.audience(), notice)
	clock.replied = time.Now()
	// The turn has its answer; anything the channel adds now arrives after
	// the user has stopped waiting.
	held.stop()
	// A note may still be on the speakers, and this function's own
	// cancellation follows it out of here: every path below either speaks the
	// answer — which waits for the floor anyway — or returns, and returning
	// cuts the line mid-word. Waiting costs nothing on the paths that were
	// going to wait, and on the ones that were not it is the difference
	// between a sentence and half of one. A barge-in has already cancelled
	// the speaking, so this returns at once where it should.
	notes.Wait()
	// Likewise the stream: the answer it carried is heard out before the
	// turn is over, and if it carried the whole answer nothing is left to
	// say.
	delivered := live.finish(err == nil)
	if ctx.Err() != nil {
		// Barged in on — the next utterance owns the conversation — or cut
		// short by the room filling up, which the caller reads off the flag.
		return
	}
	switch {
	case err != nil:
		slog.Error("voice turn failed", "error", err)
		reply = spokenFailure(v.cfg.Language)
		outcome = outcomeFailed
	case delivered:
		outcome = outcomeStreamed
		return
	case strings.TrimSpace(reply) == "":
		outcome = outcomeSilent
		return
	default:
		outcome = outcomeSpoken
	}
	v.speak(ctx, reply)
	if ctx.Err() != nil {
		outcome = outcomeCut
	}
	return
}

// rescopeTurn is what the room tool calls when the user says company has
// arrived. A turn already running for an empty room is cancelled where it
// stands: it holds private recall in its context and anything it says next —
// a note on its way to the answer, the answer itself — is said in front of
// whoever just walked in. It reports whether there was such a turn to stop,
// which is what the tool tells the model.
func (v *Voice) rescopeTurn() bool {
	v.mu.Lock()
	cancel := v.turnCancel
	if cancel == nil || v.turnShared {
		v.mu.Unlock()
		return false
	}
	v.turnRescope = true
	v.turnCancel = nil
	v.mu.Unlock()
	cancel()
	return true
}

// Audience implements channel.Audiencer: who can hear a reply spoken here
// right now. It is asked of every message about to be answered on this
// channel, which is how a background job started alone and finished in
// company is composed for the room it actually lands in.
func (v *Voice) Audience(string) string {
	return v.room.snapshot(time.Now()).audience()
}

// speak synthesises and plays text, returning once the last chunk has been
// heard or the floor was taken. The wake-word follow-up window opens as it
// ends, so answering back does not need the wake word.
//
// The reply is cut at sentence boundaries with a short first piece
// (speechChunks), and each piece is synthesised while the one before it
// plays. Rendering a whole reply before its first word was the larger part
// of the pause after every question: a CPU voice renders at a few times real
// time, so a twenty-second answer sat silent for several of them. One
// sentence renders in a fraction of that, and the rest is in hand before the
// speakers need it. One request stays in flight at most — a barge cancels
// it with the reply, and anything past it would be paid for and thrown away.
func (v *Voice) speak(ctx context.Context, text string) { _ = v.speakHeard(ctx, text) }

// Why speakHeard did not get a message heard out.
var (
	errNoSpeech  = errors.New("the speech tier is not up")
	errCutOff    = errors.New("it was cut off before the end")
	errFloorBusy = errors.New("the speakers were taken for two minutes")
)

// speakHeard is speak for a caller that has to know how it went: nil once
// every word reached the speakers.
func (v *Voice) speakHeard(ctx context.Context, text string) error {
	return v.onFloor(ctx, func(client *speechClient) error {
		text = spokenText(text, v.cfg.Language)
		if text == "" {
			return nil
		}
		return v.playChunks(ctx, client, text)
	})
}

// onFloor runs play holding the speakers: one voice in the room, the music
// down while it talks, the follow-up window opening as it ends.
func (v *Voice) onFloor(ctx context.Context, play func(*speechClient) error) error {
	client := v.speechClient()
	if client == nil {
		return errNoSpeech
	}
	v.speakMu.Lock()
	defer v.speakMu.Unlock()
	if ctx.Err() != nil {
		return errCutOff // the floor was taken while this waited its turn
	}
	if v.sound != nil {
		// The music comes down for the answer and back up after it.
		v.sound.Duck(true)
		defer v.sound.Duck(false)
	}
	defer v.armWindow()
	// However this reply ends — heard out, or cut off by a barge partway —
	// what reached the speakers settles on the same delay. See echoSettle.
	defer v.echo.expire(v.echoSettle())
	return play(client)
}

// playChunks renders text a sentence at a time, each piece while the one
// before it plays, and returns once the last has been heard out.
func (v *Voice) playChunks(ctx context.Context, client *speechClient, text string) error {
	chunks := speechChunks(text, ttsChunkChars)
	return v.playStream(ctx, client, func(context.Context) (string, bool) {
		if len(chunks) == 0 {
			return "", false
		}
		next := chunks[0]
		chunks = chunks[1:]
		return next, true
	})
}

// playStream plays the pieces next hands it, in order, rendering each while
// the one before it plays, and returns once next has no more and the last
// has been heard out. next may wait for a piece that has not been written
// yet — a streamed reply — and must give up when its context ends. One
// synthesis request is in flight at most: a barge cancels it with the reply,
// and anything rendered past it would be paid for and thrown away.
func (v *Voice) playStream(ctx context.Context, client *speechClient, next func(context.Context) (string, bool)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type rendered struct {
		chunk string
		pcm   []byte
		err   error
	}
	// Unbuffered, so the renderer holds the piece it finished until the
	// player takes it: the piece after it is not started until then.
	out := make(chan rendered)
	go func() {
		defer close(out)
		for {
			chunk, ok := next(ctx)
			if !ok {
				return
			}
			pcm, err := client.synthesize(ctx, chunk)
			select {
			case out <- rendered{chunk, pcm, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	for r := range out {
		if r.err != nil {
			if ctx.Err() != nil {
				return errCutOff
			}
			err := v.redact(r.err)
			slog.Warn("speech synthesis failed", "error", err)
			return fmt.Errorf("speech synthesis failed: %w", err)
		}
		if len(r.pcm) == 0 {
			continue
		}
		if v.cfg.clearVoice() {
			clarity.Speech(r.pcm)
		}
		scalePCM(r.pcm, v.cfg.OutputVolume)
		v.echo.record(r.chunk)
		soundStarted(ctx)
		done := v.player.play(ctx, r.pcm)
		select {
		case <-ctx.Done():
			return errCutOff
		case result := <-done:
			if !result.completed {
				return errCutOff
			}
		}
	}
	if ctx.Err() != nil {
		return errCutOff
	}
	return nil
}

// echoSettle is how long a reply that has stopped sounding stays matchable as
// echo. The segment that captured the tail of it does not close until
// silence_ms of quiet has passed, and is transcribed only after that:
// forgetting the words the moment the speakers fall silent throws them away a
// beat before the echo carrying them arrives. Past the delay they are
// forgotten, so a user who quotes the reply later is not swallowed.
func (v *Voice) echoSettle() time.Duration {
	return time.Duration(v.cfg.SilenceMs)*time.Millisecond + echoSettleMargin
}

func (v *Voice) armWindow() {
	v.mu.Lock()
	v.windowUntil = time.Now().Add(v.followUp())
	v.mu.Unlock()
}

// speakWhenIdle waits for the channel to be able to speak, then for the floor,
// before a proactive message: it must not talk over a reply, or over the
// user's turn in progress. The startup wait matters most to the restart
// notice, which the gateway delivers the moment it boots — while the local
// speech server is still loading its models.
func (v *Voice) speakWhenIdle(ctx context.Context, text string) error {
	started := time.Now()
	for v.speechClient() == nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// run settles the tier within speechWait plus one probe, one way or
		// the other; past that the channel is down and has said so.
		if time.Since(started) > v.speechWait+30*time.Second {
			slog.Warn("dropping a spoken message: the speech tier never came up", "text", text)
			return errNoSpeech
		}
		sleepCtx(ctx, 500*time.Millisecond)
	}
	deadline := time.Now().Add(floorWait)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		if !v.player.busy() && !v.turnInFlight() {
			return v.speakHeard(ctx, text)
		}
		sleepCtx(ctx, 500*time.Millisecond)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	slog.Warn("dropping a spoken message: the floor was never free to say it", "text", text)
	return errFloorBusy
}

func (v *Voice) turnInFlight() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.turnCancel != nil
}

func (v *Voice) cancelTurn() {
	v.mu.Lock()
	cancel := v.turnCancel
	v.turnCancel = nil
	// A new utterance owns the floor, including over a turn the room tool
	// has just cancelled to re-run: the user is asking something else now,
	// and re-asking the old question beside it would run two turns at once.
	v.turnRescope = false
	v.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// ArmPTT arms push-to-talk: it admits the next utterance unconditionally. The reply being spoken is
// abandoned: the user pressed the button to say something else.
func (v *Voice) ArmPTT() {
	if v.player != nil {
		v.player.stop()
	}
	v.mu.Lock()
	v.pttUntil = time.Now().Add(pttWindow)
	v.mu.Unlock()
	slog.Info("push-to-talk armed", "window", pttWindow)
}

func (v *Voice) speechClient() *speechClient {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.client
}

func (v *Voice) setDown(format string, args ...any) {
	v.down.Store(fmt.Sprintf(format, args...))
}

// controlHandler is the loopback API `factor talk` and `factor status` use.
func (v *Voice) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		status := "starting"
		if v.ready.Load() {
			status = "ok"
		}
		reason, _ := v.down.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":     status,
			"reason":     reason,
			"activation": v.cfg.Activation,
			"tier":       v.tierLabel(),
			// The microphone gauges: what the mic delivers right now, the
			// noise floor the VAD learned, and whether the stream is
			// digitally silent (the wrong-device signature).
			"mic_level":  math.Round(math.Float64frombits(v.micLevel.Load())),
			"mic_floor":  math.Round(math.Float64frombits(v.micFloor.Load())),
			"mic_silent": v.micSilent.Load(),
			// Who speaker identification last heard; "" when off or unknown.
			"last_speaker": v.lastSpeakerName(),
			// Who is believed within earshot, and so whether replies and
			// recall are being scoped to a shared room. "off" when the
			// feature is not configured, so the endpoint distinguishes an
			// empty room from one nothing is watching.
			"room":         v.roomLabel(),
			"room_present": v.roomPresent(),
			// How long the newest spoken turn took to be heard, and to end,
			// from the close of the utterance that asked it. See turnClock.
			"last_turn": v.lastLatency(),
		})
	})
	mux.HandleFunc("POST /ptt", func(w http.ResponseWriter, _ *http.Request) {
		v.ArmPTT()
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// roomLabel and roomPresent report the room for status readouts, without
// consuming the transition announcement the next turn owes the user.
func (v *Voice) roomLabel() string {
	if v.room == nil {
		return "off"
	}
	return v.room.snapshot(time.Now()).label()
}

func (v *Voice) roomPresent() []string {
	return v.room.snapshot(time.Now()).Present
}

func (v *Voice) tierLabel() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.effective.TierLabel()
}

// Meter is a live reading of the channel's ears and mouth, for status UIs.
type Meter struct {
	Ready    bool    // the microphone is open
	Level    float64 // what the mic delivers right now (RMS)
	Floor    float64 // the noise floor the VAD learned
	Silent   bool    // digital silence: the wrong-device signature
	Speaking bool    // sound is coming out of the speakers
}

// Meter reports the channel's live state; safe from any goroutine.
func (v *Voice) Meter() Meter {
	m := Meter{
		Ready:  v.ready.Load(),
		Level:  math.Float64frombits(v.micLevel.Load()),
		Floor:  math.Float64frombits(v.micFloor.Load()),
		Silent: v.micSilent.Load(),
	}
	if v.player != nil {
		m.Speaking = v.player.playing()
	}
	return m
}

// redact keeps speech credentials out of anything a user or the model sees.
func (v *Voice) redact(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, secret := range []string{v.cfg.STTAPIKey, v.cfg.ElevenLabsAPIKey, v.token} {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "[redacted]")
		}
	}
	return fmt.Errorf("%s", msg)
}

// stripWakeWord reports whether text carries the wake word and returns what
// follows it. Normally it must open the utterance — one filler word allowed,
// so "hey factor" works. With anywhere, it counts at any position: a barge-in
// transcript opens with whatever the speakers were saying when the user
// talked over them.
func stripWakeWord(text, wake string, anywhere bool) (string, bool) {
	var wakeWords []string
	for _, w := range strings.Fields(wake) {
		if n := normalizeWord(w); n != "" {
			wakeWords = append(wakeWords, n)
		}
	}
	if len(wakeWords) == 0 {
		return "", false
	}
	tokens := tokenizeWords(text)

	maxPos := 1
	if anywhere {
		maxPos = len(tokens)
	}
	for pos := 0; pos <= maxPos && pos+len(wakeWords) <= len(tokens); pos++ {
		match := true
		for j, w := range wakeWords {
			if tokens[pos+j].norm != w {
				match = false
				break
			}
		}
		if match {
			rest := text[tokens[pos+len(wakeWords)-1].end:]
			rest = strings.TrimLeft(rest, " \t\n,.;:!?¡¿-—")
			return strings.TrimSpace(rest), true
		}
	}
	return "", false
}

// normalizeWord lowers a word and strips everything that is not a letter or
// digit, so "Factor," matches "factor".
func normalizeWord(w string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(w) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// holder fills a running turn's silence. A turn says nothing until its first
// model response comes back, which on a slow provider is half a minute, and
// says nothing at all on an iteration the model spent entirely on tool calls.
type holder struct {
	said chan struct{}
	done chan struct{}
}

// mark restarts the clock: the turn has just said something of its own, so
// the channel owes nothing for another interval.
func (h *holder) mark() {
	select {
	case h.said <- struct{}{}:
	default:
	}
}

// stop ends the filler, and is called once: the turn's own cancellation ends
// the goroutine on every other path out.
func (h *holder) stop() { close(h.done) }

// hold starts the filler for one turn: nothing for holdingGrace, then a short
// line every holdingInterval for as long as the turn runs. speak takes the
// floor for the length of the line, so a holding line and the answer behind
// it can never overlap.
func (v *Voice) hold(ctx context.Context) *holder {
	h := &holder{said: make(chan struct{}, 1), done: make(chan struct{})}
	v.spawn(func() {
		wait, spoken := v.holdGrace, 0
		for {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-h.done:
				timer.Stop()
				return
			case <-h.said:
				timer.Stop()
			case <-timer.C:
				v.speak(ctx, holdingLine(spoken, v.cfg.Language))
				spoken++
			}
			wait = v.holdEvery
		}
	})
	return h
}

// holdingLine is what the channel says while a turn runs long. The lines
// rotate so a turn that runs for minutes is not a metronome, and every one of
// them says only that the work is still happening: the channel does not know
// what the answer is, and a filler that guesses is worse than the silence.
func holdingLine(n int, language string) string {
	lines := []string{"Give me a moment.", "Still on it.", "One moment more."}
	if isSpanish(language) {
		lines = []string{"Dame un momento.", "Sigo en eso.", "Un momento más."}
	}
	return lines[n%len(lines)]
}

func spokenFailure(language string) string {
	if isSpanish(language) {
		return "Perdón — algo salió mal aquí. ¿Me lo repites?"
	}
	return "Sorry — something went wrong on my end. Could you say that again?"
}

func ackLine(language string) string {
	if isSpanish(language) {
		return "¿Sí?"
	}
	return "Yes?"
}

func isSpanish(language string) bool {
	return strings.HasPrefix(strings.ToLower(language), "es")
}

// sleepCtx waits out d, or returns the moment ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

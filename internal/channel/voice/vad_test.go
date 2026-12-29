package voice

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cyqlelabs/factor/internal/channel/phone"
)

// silence and tone build one 30 ms frame each; the segmenter sees the world
// only through RMS levels, so a square wave is as good as speech.
func silenceFrame() []byte { return make([]byte, frameBytes) }

func toneFrame(amplitude int16) []byte {
	frame := make([]byte, frameBytes)
	for i := 0; i+1 < len(frame); i += 2 {
		binary.LittleEndian.PutUint16(frame[i:], uint16(amplitude))
	}
	return frame
}

func feed(seg *segmenter, frames [][]byte, playing bool) (started int, utterances [][]byte) {
	for _, frame := range frames {
		s, _, utterance := seg.push(frame, playing, 0)
		if s {
			started++
		}
		if utterance != nil {
			utterances = append(utterances, utterance)
		}
	}
	return started, utterances
}

func repeat(frame []byte, n int) [][]byte {
	frames := make([][]byte, n)
	for i := range frames {
		frames[i] = frame
	}
	return frames
}

const silenceEndFrames = defaultSilenceMs/frameMs + 1

func TestSegmenterCutsAnUtteranceOutOfSpeechBetweenSilences(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)

	var frames [][]byte
	frames = append(frames, repeat(silenceFrame(), 20)...)
	frames = append(frames, repeat(toneFrame(5000), 30)...) // ~900 ms of speech
	frames = append(frames, repeat(silenceFrame(), silenceEndFrames)...)

	started, utterances := feed(seg, frames, false)
	if started != 1 {
		t.Fatalf("speech opened %d times, want once", started)
	}
	if len(utterances) != 1 {
		t.Fatalf("got %d utterances, want 1", len(utterances))
	}
	// The pre-roll must be included: detection latency cannot eat a syllable.
	if len(utterances[0]) < 30*frameBytes {
		t.Errorf("utterance is %d bytes, shorter than the speech it heard", len(utterances[0]))
	}
	if !bytes.Contains(utterances[0], toneFrame(5000)) {
		t.Error("the utterance does not contain the speech frames")
	}
}

func TestSegmenterDiscardsACough(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)

	var frames [][]byte
	frames = append(frames, repeat(silenceFrame(), 20)...)
	frames = append(frames, repeat(toneFrame(5000), 4)...) // 120 ms: opens, but too short
	frames = append(frames, repeat(silenceFrame(), silenceEndFrames)...)

	started, utterances := feed(seg, frames, false)
	if started != 1 {
		t.Fatalf("speech opened %d times, want once", started)
	}
	if len(utterances) != 0 {
		t.Fatalf("a 120 ms burst produced an utterance")
	}

	// The segmenter must be reusable after a discard.
	var again [][]byte
	again = append(again, repeat(toneFrame(5000), 30)...)
	again = append(again, repeat(silenceFrame(), silenceEndFrames)...)
	if _, utterances := feed(seg, again, false); len(utterances) != 1 {
		t.Errorf("got %d utterances after a discard, want 1", len(utterances))
	}
}

func TestSegmenterIgnoresNoiseBelowTheThreshold(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	// Steady room noise around the floor: never three times above it.
	started, utterances := feed(seg, repeat(toneFrame(200), 100), false)
	if started != 0 || len(utterances) != 0 {
		t.Errorf("background noise opened speech (started=%d, utterances=%d)", started, len(utterances))
	}
}

func TestSegmenterAdaptsItsFloorToTheRoom(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	// A noisy room: the floor learns 1000, so 2000 is no longer speech...
	feed(seg, repeat(toneFrame(1000), 200), false)
	if started, _ := feed(seg, repeat(toneFrame(2000), 10), false); started != 0 {
		t.Error("a level twice the learned floor opened speech")
	}
	// ...but well above it still is.
	if started, _ := feed(seg, repeat(toneFrame(8000), 10), false); started != 1 {
		t.Error("a level far above the learned floor did not open speech")
	}
}

// During playback the bar is higher and slower: the speakers' own sound must
// not interrupt the reply, and a real interruption should take a word.
func TestSegmenterHoldsAHigherBarWhilePlaying(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	feed(seg, repeat(silenceFrame(), 20), false) // settle the floor at the minimum

	// Loud enough to open speech when idle (>3× floor), not loud enough to
	// barge in (<6× floor).
	echo := toneFrame(int16(minFloor * 4))
	if started, _ := feed(seg, repeat(echo, 20), true); started != 0 {
		t.Error("playback echo barged in on the reply")
	}

	// A genuinely loud voice does, after more frames than the idle threshold.
	loud := repeat(toneFrame(8000), startFramesPlaying)
	started, _ := feed(seg, loud[:startFramesIdle], true)
	if started != 0 {
		t.Error("a barge-in opened as fast as idle speech; it should take longer")
	}
	if started, _ := feed(seg, loud[startFramesIdle:], true); started != 1 {
		t.Error("a loud voice never barged in")
	}
}

func TestSegmenterFreezesTheFloorWhilePlaying(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	feed(seg, repeat(silenceFrame(), 20), false)
	floor := seg.floor
	// A minute of the agent's own voice must not teach the floor that this
	// is what the room sounds like.
	feed(seg, repeat(toneFrame(600), 2000), true)
	if seg.floor != floor {
		t.Errorf("the floor drifted from %v to %v during playback", floor, seg.floor)
	}
}

func TestSegmenterForcesAnEndOnAnEndlessUtterance(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	feed(seg, repeat(silenceFrame(), 20), false)

	// Speech that never stops — a stuck alarm — must still produce segments
	// rather than an unbounded buffer.
	frames := maxUtteranceSeconds*1000/frameMs + 100
	_, utterances := feed(seg, repeat(toneFrame(5000), frames), false)
	if len(utterances) == 0 {
		t.Fatal("an endless utterance never closed")
	}
	if len(utterances[0]) > maxUtteranceSeconds*captureRate*2+frameBytes {
		t.Errorf("utterance grew to %d bytes, past the cap", len(utterances[0]))
	}
}

func TestRMS(t *testing.T) {
	if got := rms(silenceFrame()); got != 0 {
		t.Errorf("rms(silence) = %v", got)
	}
	if got := rms(toneFrame(1000)); got < 999 || got > 1001 {
		t.Errorf("rms(constant 1000) = %v", got)
	}
	if got := rms(nil); got != 0 {
		t.Errorf("rms(nil) = %v", got)
	}
}

func TestWavPCMWrapsAPlayableHeader(t *testing.T) {
	pcm := toneFrame(1000)
	wav := phone.WAV(pcm, captureRate)
	if len(wav) != 44+len(pcm) {
		t.Fatalf("wav length = %d", len(wav))
	}
	if string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		t.Error("missing RIFF/WAVE magic")
	}
	if rate := binary.LittleEndian.Uint32(wav[24:]); rate != captureRate {
		t.Errorf("sample rate = %d", rate)
	}
	if size := binary.LittleEndian.Uint32(wav[40:]); int(size) != len(pcm) {
		t.Errorf("data size = %d", size)
	}
	if !bytes.Equal(wav[44:], pcm) {
		t.Error("payload does not round-trip")
	}
}

func TestScalePCMLowersEverySample(t *testing.T) {
	pcm := toneFrame(1000)
	scalePCM(pcm, 50)
	for i := 0; i+1 < len(pcm); i += 2 {
		if v := int16(binary.LittleEndian.Uint16(pcm[i:])); v != 500 {
			t.Fatalf("sample %d = %d, want 500", i/2, v)
		}
	}
	// Full volume touches nothing.
	full := toneFrame(1000)
	scalePCM(full, 100)
	if !bytes.Equal(full, toneFrame(1000)) {
		t.Error("scalePCM at 100 changed the audio")
	}
}

// A sustained noise above the threshold — a fan starting up — is speech to
// the detector and never teaches the floor, because the floor learns only
// from idle frames under it. The transcriber's verdict is what settles it:
// a recording nobody spoke in is absorbed as the room's level, in proportion
// to how long it lasted.
func TestSegmenterLearnsTheFloorFromASoundNobodySpokeIn(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	feed(seg, repeat(silenceFrame(), 20), false)
	fan := repeat(toneFrame(1000), maxUtteranceSeconds*1000/frameMs+10)
	if started, _ := feed(seg, fan, false); started == 0 {
		t.Fatal("the fan never opened a segment; the scenario is wrong")
	}
	before := seg.floor
	seg.absorb(1000, 30)
	if seg.floor < 950 {
		t.Errorf("after half a minute of fan the floor is %v (was %v), want the fan's level", seg.floor, before)
	}
	// Now the fan is the room: it opens nothing, and a voice over it does.
	seg = newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	feed(seg, repeat(silenceFrame(), 20), false)
	seg.absorb(1000, 30)
	if started, _ := feed(seg, repeat(toneFrame(1000), 20), false); started != 0 {
		t.Error("the fan still opens segments after the floor learned it")
	}
	if started, _ := feed(seg, repeat(toneFrame(8000), 10), false); started != 1 {
		t.Error("a voice over the fan did not open speech")
	}

	// A door — loud, but half a second — barely moves it.
	seg = newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	feed(seg, repeat(silenceFrame(), 20), false)
	seg.absorb(8000, 0.5)
	if seg.floor > 600 {
		t.Errorf("half a second of a door moved the floor to %v", seg.floor)
	}
}

// speechLike alternates loud and soft frames the way syllables do: far wider
// than the noise band from one frame to the next.
func speechLike(n int) [][]byte {
	frames := make([][]byte, n)
	for i := range frames {
		if i%3 == 2 {
			frames[i] = toneFrame(1200)
		} else {
			frames[i] = toneFrame(8000)
		}
	}
	return frames
}

// endsAfter feeds frames and reports after how many the segment closed, or -1.
func endsAfter(seg *segmenter, frames [][]byte) int {
	for i, frame := range frames {
		if _, ended, _ := seg.push(frame, false, 0); ended {
			return i + 1
		}
	}
	return -1
}

// A fan that comes on while the user is talking clears the threshold the old
// floor set, so it never read as silence and every utterance ran to the
// thirty-second cap. A steady sound well under the voice counts as silence.
func TestSegmenterClosesOnASteadyNoiseUnderTheVoice(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	feed(seg, repeat(silenceFrame(), 20), false)
	feed(seg, speechLike(40), false)
	if !seg.inSpeech {
		t.Fatal("speech did not open a segment")
	}
	fan := toneFrame(1500) // ~15 dB under the voice, and far over the old floor
	n := endsAfter(seg, repeat(fan, maxUtteranceSeconds*1000/frameMs))
	if n < 0 {
		t.Fatal("the segment never closed")
	}
	// It is still patient: the noise is silence, not an end of its own.
	if ms := n * frameMs; ms < defaultSilenceMs || ms > defaultSilenceMs+2*frameMs {
		t.Errorf("closed after %d ms of noise, want silence_ms", ms)
	}
	// The room is louder now, and the next segment must not open on it.
	if seg.floor < rms(fan)*0.99 {
		t.Errorf("floor %.0f was not raised to the noise at %.0f", seg.floor, rms(fan))
	}
	if started, _ := feed(seg, repeat(fan, 50), false); started != 0 {
		t.Error("the noise opened a new segment")
	}
}

func TestSegmenterDoesNotMistakeSpeechForNoise(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	feed(seg, repeat(silenceFrame(), 20), false)
	feed(seg, speechLike(10), false)
	// Ten seconds of syllables: soft ones sit well under the loud, but they
	// never hold steady.
	if n := endsAfter(seg, speechLike(10*1000/frameMs)); n >= 0 {
		t.Errorf("speech was cut after %d ms", n*frameMs)
	}
}

func TestSegmenterNoiseLouderThanTheVoiceIsNotTheRoom(t *testing.T) {
	seg := newSegmenter(defaultVADRatio, defaultBargeRatio, defaultSilenceMs)
	feed(seg, repeat(silenceFrame(), 20), false)
	feed(seg, repeat(toneFrame(3000), 10), false)
	// Something as loud as the speaker is not well under them, however
	// steady: it runs to silence or the cap as before.
	if n := endsAfter(seg, repeat(toneFrame(2000), 5*1000/frameMs)); n >= 0 {
		t.Errorf("closed after %d ms on a sound within 10 dB of the voice", n*frameMs)
	}
}

package voice

import (
	"encoding/binary"
	"math"
)

// Voice activity detection, done the plain way: the RMS energy of each frame
// against an adaptive noise floor. It is not a speech model — it does not need
// to be, because everything it admits still has to survive transcription, and
// the transcriber returning nothing is how a slammed door gets dropped. What
// it must get right is timing: open fast enough to keep the first syllable
// (the pre-roll), close late enough to survive a mid-sentence pause, and hold
// a higher bar while the agent is speaking so the speakers cannot barge in on
// themselves.

const (
	frameMs    = 30
	frameBytes = captureRate * 2 * frameMs / 1000 // 16-bit mono

	// preRollFrames of context are kept before speech opens, so detection
	// latency does not eat the first syllable.
	preRollFrames = 10

	// Frames of consecutive speech that open an utterance: three when idle,
	// more during playback — interrupting the agent should take a word, not
	// a cough (the same reasoning as Patter's 300 ms barge-in threshold).
	startFramesIdle    = 3
	startFramesPlaying = 8

	// defaultSilenceMs is how much silence closes an utterance. Two seconds
	// is deliberately patient: a thinking pause mid-sentence must not hand
	// half a thought to the agent, which then talks over the rest. The cost
	// is a beat of latency before every reply; silence_ms tunes it.
	defaultSilenceMs    = 2000
	maxUtteranceSeconds = 30
	// minUtteranceMs of speech below which the segment is discarded unheard.
	minUtteranceMs = 300

	defaultVADRatio   = 3.0
	defaultBargeRatio = 6.0

	// floorAlpha is the noise-floor EMA weight; minFloor keeps the threshold
	// meaningful on digitally silent inputs.
	floorAlpha = 0.05
	minFloor   = 120.0

	// noiseLearnSeconds is how long a sound the transcriber heard nobody in
	// has to last before absorb takes its level as the room's floor
	// outright; shorter sounds move the floor in proportion.
	noiseLearnSeconds = 10.0

	// A steady sound well under the voice that opened a segment is the room,
	// not the speaker: a fan that came on, a television in the next room,
	// rain. It clears the threshold the floor set before it started, so
	// without this it never counts as silence and every utterance runs on to
	// the thirty-second cap — half a minute between the user's last word and
	// the agent hearing it. noiseQuietRatio is how far under the segment's
	// loudest speech a frame must sit to be a candidate (10 dB), and
	// noiseBandRatio how little a run of them may vary (6 dB): speech
	// swings far wider than that from one syllable to the next, so a run
	// that holds inside the band for noiseSteadyMs is a noise and counts as
	// silence.
	noiseQuietRatio = 0.316
	noiseBandRatio  = 1.995
	noiseSteadyMs   = 750
)

// segmenter turns a stream of PCM frames into utterances.
type segmenter struct {
	ratio      float64
	bargeRatio float64
	silenceMs  int

	floor        float64
	inSpeech     bool
	run          int     // consecutive speech frames while idle
	runLevel     float64 // the sum of their levels
	opened       float64 // the mean level of the run that opened the segment
	silence      int     // consecutive silence frames while in speech
	quiet        int     // the frames of quiet the open segment ends on: silence, or steady noise
	speechFrames int     // frames of actual speech in the open segment
	buf          []byte
	preroll      [][]byte

	// The open segment's loudest speech frame, and the run of steady sound
	// well under it that is the room rather than the speaker. See
	// noiseQuietRatio.
	peak                 float64
	steady               int
	steadyMin, steadyMax float64
	steadySum            float64
}

func newSegmenter(ratio, bargeRatio float64, silenceMs int) *segmenter {
	return &segmenter{ratio: ratio, bargeRatio: bargeRatio, silenceMs: silenceMs}
}

// push consumes one frame. started reports the frame that opened an
// utterance (the caller pauses playback there); ended reports an utterance
// boundary, with utterance nil when the segment was too short to mean
// anything. playing raises the bar and freezes the noise floor, which would
// otherwise learn the agent's own voice as background. bar is a level the
// frame has to reach on top of that — the music's, once it is known — or 0.
func (s *segmenter) push(frame []byte, playing bool, bar float64) (started bool, ended bool, utterance []byte) {
	level := rms(frame)
	if s.floor == 0 {
		s.floor = math.Max(level, minFloor)
		return false, false, nil
	}

	threshold := s.floor * s.ratio
	if playing {
		threshold = s.floor * s.bargeRatio
	}
	speech := level >= math.Max(threshold, bar)

	if !s.inSpeech {
		s.preroll = append(s.preroll, append([]byte(nil), frame...))
		if len(s.preroll) > preRollFrames {
			s.preroll = s.preroll[1:]
		}
		if !speech {
			s.run, s.runLevel = 0, 0
			if !playing {
				s.floor += floorAlpha * (level - s.floor)
				s.floor = math.Max(s.floor, minFloor)
			}
			return false, false, nil
		}
		s.run++
		s.runLevel += level
		need := startFramesIdle
		if playing {
			need = startFramesPlaying
		}
		if s.run < need {
			return false, false, nil
		}
		s.inSpeech, s.silence, s.speechFrames = true, 0, s.run
		s.opened = s.runLevel / float64(s.run)
		s.peak, s.steady, s.quiet = s.opened, 0, 0
		s.run, s.runLevel = 0, 0
		s.buf = s.buf[:0]
		for _, kept := range s.preroll {
			s.buf = append(s.buf, kept...)
		}
		s.preroll = s.preroll[:0]
		return true, false, nil
	}

	s.buf = append(s.buf, frame...)
	if speech {
		s.silence = 0
		s.speechFrames++
	} else {
		s.silence++
	}
	quiet := s.silence
	if noise := s.noteSteady(level, speech); noise > quiet {
		quiet = noise
	}
	s.quiet = quiet
	if quiet*frameMs >= s.silenceMs {
		if quiet > s.silence {
			// The room got louder while the user spoke. Its new level is
			// the floor now, or the next segment opens on it at once.
			s.floor = math.Max(s.floor, s.steadySum/float64(s.steady))
		}
		return false, true, s.take()
	}
	if len(s.buf) >= maxUtteranceSeconds*captureRate*2 {
		return false, true, s.take()
	}
	return false, false, nil
}

// noteSteady follows the run of steady sound well under the segment's
// loudest speech, and returns how many frames of it count as silence: none
// until it has held for noiseSteadyMs, all of it once it has.
func (s *segmenter) noteSteady(level float64, speech bool) int {
	if speech && level > s.peak {
		s.peak = level
	}
	if level > s.peak*noiseQuietRatio {
		s.steady = 0
		return 0
	}
	switch {
	case s.steady == 0:
		s.steady, s.steadyMin, s.steadyMax, s.steadySum = 1, level, level, level
	case math.Max(s.steadyMax, level) > noiseBandRatio*math.Min(s.steadyMin, level):
		// Out of the band: whatever this is, it is not one steady sound, and
		// the run starts again from here.
		s.steady, s.steadyMin, s.steadyMax, s.steadySum = 1, level, level, level
	default:
		s.steady++
		s.steadyMin = math.Min(s.steadyMin, level)
		s.steadyMax = math.Max(s.steadyMax, level)
		s.steadySum += level
	}
	if s.steady*frameMs < noiseSteadyMs {
		return 0
	}
	return s.steady
}

// absorb learns the floor from a segment the transcriber found no one in.
//
// The floor is otherwise learned only from idle frames under the threshold,
// which is the one place a sustained noise cannot teach it: a fan or a
// compressor that starts up at three times the floor is speech to the
// detector, opens a segment, runs it to the cap, and opens the next one the
// moment it closes — for as long as the noise lasts, with every segment sent
// to the transcriber to be found empty. The transcriber's verdict is the
// signal the detector lacks, and its level over the recording is what the
// room sounds like now. How far the floor moves follows how long the sound
// lasted: half a minute of it is the room, half a second is a door.
func (s *segmenter) absorb(level, seconds float64) {
	weight := math.Min(1, seconds/noiseLearnSeconds)
	s.floor = math.Max(s.floor+weight*(level-s.floor), minFloor)
}

// drop abandons the open segment unheard: the caller found out what opened it
// was not a person.
func (s *segmenter) drop() {
	s.inSpeech, s.buf, s.silence, s.speechFrames, s.quiet = false, nil, 0, 0, 0
	s.preroll = s.preroll[:0]
}

// take closes the current segment, dropping one too short to hold a word.
func (s *segmenter) take() []byte {
	utterance := s.buf
	spoken := s.speechFrames * frameMs
	s.inSpeech, s.buf, s.silence, s.speechFrames, s.quiet = false, nil, 0, 0, 0
	if spoken < minUtteranceMs {
		return nil
	}
	return utterance
}

// rms is the root-mean-square level of one s16le frame.
func rms(frame []byte) float64 {
	n := len(frame) / 2
	if n == 0 {
		return 0
	}
	var sum float64
	for i := 0; i+1 < len(frame); i += 2 {
		v := float64(int16(binary.LittleEndian.Uint16(frame[i:])))
		sum += v * v
	}
	return math.Sqrt(sum / float64(n))
}

// scalePCM lowers s16le audio to a percentage of full volume, in place. 100
// or more leaves the samples untouched.
func scalePCM(pcm []byte, percent int) {
	if percent >= 100 {
		return
	}
	gain := float64(percent) / 100
	for i := 0; i+1 < len(pcm); i += 2 {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i:]))) * gain
		binary.LittleEndian.PutUint16(pcm[i:], uint16(int16(math.Round(v))))
	}
}

// wavPCM wraps raw s16le mono PCM in the 44-byte RIFF header the
// transcription APIs expect.
func wavPCM(pcm []byte, rate int) []byte {
	out := make([]byte, 44+len(pcm))
	copy(out, "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(36+len(pcm)))
	copy(out[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(out[16:], 16)             // fmt chunk size
	binary.LittleEndian.PutUint16(out[20:], 1)              // PCM
	binary.LittleEndian.PutUint16(out[22:], 1)              // mono
	binary.LittleEndian.PutUint32(out[24:], uint32(rate))   // sample rate
	binary.LittleEndian.PutUint32(out[28:], uint32(rate*2)) // byte rate
	binary.LittleEndian.PutUint16(out[32:], 2)              // block align
	binary.LittleEndian.PutUint16(out[34:], 16)             // bits per sample
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(len(pcm)))
	copy(out[44:], pcm)
	return out
}

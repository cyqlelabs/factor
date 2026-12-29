package clarity

import (
	"math"
	"testing"
)

// tone is seconds of a sine at hz with the given peak (0–1).
func tone(hz, peak, seconds float64) []float64 {
	out := make([]float64, int(seconds*rate))
	for i := range out {
		out[i] = peak * math.Sin(2*math.Pi*hz*float64(i)/rate)
	}
	return out
}

func rmsDB(samples []float64) float64 {
	var sum float64
	for _, x := range samples {
		sum += x * x
	}
	return 10 * math.Log10(sum/float64(len(samples)))
}

func peak(samples []float64) float64 {
	var top float64
	for _, x := range samples {
		top = math.Max(top, math.Abs(x))
	}
	return top
}

func join(parts ...[]float64) []float64 {
	var out []float64
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// The band pass keeps the voice and drops what is under and over it.
func TestFilterKeepsTheVoiceBandOnly(t *testing.T) {
	settled := func(hz float64) float64 {
		s := tone(hz, 0.5, 1)
		filter(s)
		return rmsDB(s[len(s)/2:])
	}
	voice := settled(1000)
	if moved := voice - rmsDB(tone(1000, 0.5, 1)); math.Abs(moved) > 1 {
		t.Errorf("1 kHz moved by %.1f dB; the voice band must pass untouched", moved)
	}
	for hz, what := range map[float64]string{30: "rumble", 11000: "hiss"} {
		if drop := voice - settled(hz); drop < 12 {
			t.Errorf("%s at %.0f Hz was only cut by %.1f dB", what, hz, drop)
		}
	}
}

// BS.1770's own calibration: a full-scale 997 Hz sine reads -3.01 LUFS.
func TestLoudnessAgreesWithTheStandard(t *testing.T) {
	if got := loudness(tone(997, 1, 2)); math.Abs(got+3.01) > 0.1 {
		t.Errorf("a full-scale 997 Hz sine reads %.2f LUFS, want -3.01", got)
	}
	if got := loudness(make([]float64, 1000)); !math.IsInf(got, -1) {
		t.Errorf("silence reads %.1f LUFS, want none at all", got)
	}
}

// The case a plain average gets wrong: one short word with silence around it
// has to come out as loud as a long sentence, not louder. The blocks the word
// only partly fills cost it under 2 dB; averaging the silence in costs it 4.
func TestAShortAnswerIsAsLoudAsALongOne(t *testing.T) {
	hush := make([]float64, int(0.12*rate))
	word := join(hush, tone(440, 0.6, 0.15), hush)
	sentence := join(hush, tone(440, 0.3, 2), hush, tone(440, 0.3, 2), hush)
	level(word)
	level(sentence)

	spokenWord := rmsDB(word[len(hush) : len(word)-len(hush)])
	spokenSentence := rmsDB(sentence[len(hush) : len(hush)+int(2*rate)])
	if gap := math.Abs(spokenWord - spokenSentence); gap > 2 {
		t.Errorf("the word came out at %.1f dBFS and the sentence at %.1f: %.1f dB apart",
			spokenWord, spokenSentence, gap)
	}
}

// Quiet comes up and loud comes down to one loudness, and a clip with no
// voice in it is left where it was.
func TestLevelLandsOnTheTarget(t *testing.T) {
	for _, in := range []float64{0.07, 0.2, 0.6} {
		s := tone(440, in, 1)
		level(s)
		if got := loudness(s); math.Abs(got-targetLUFS) > 0.5 {
			t.Errorf("a %.2f peak tone came out at %.1f LUFS, want %.0f", in, got, targetLUFS)
		}
	}
	noise := tone(440, 0.0005, 1)
	before := rmsDB(noise)
	level(noise)
	if got := rmsDB(noise); got != before {
		t.Errorf("the noise floor was moved from %.1f to %.1f dBFS", before, got)
	}
}

// The gain is bounded, so a murmur is not raised all the way into a voice.
func TestLevelBoundsTheBoost(t *testing.T) {
	s := tone(440, 0.01, 1)
	before := rmsDB(s)
	level(s)
	if raised := rmsDB(s) - before; math.Abs(raised-maxBoost) > 0.1 {
		t.Errorf("raised by %.1f dB, want the %.0f dB bound", raised, maxBoost)
	}
}

// A peak is held under the ceiling by easing the gain around it: nothing goes
// over, the gain never jumps, and audio out of the peak's reach is untouched.
func TestLimitEasesAroundAPeak(t *testing.T) {
	const reach = 120
	ceiling := fromDB(ceilingDB)
	in := make([]float64, 2000)
	for i := range in {
		in[i] = 0.5
	}
	in[1000] = 1.6
	in[3] = -1.2
	out := append([]float64(nil), in...)
	limit(out, ceiling, reach)

	if top := peak(out); top > ceiling+1e-9 {
		t.Errorf("a sample came out at %.3f, over the ceiling of %.3f", top, ceiling)
	}
	for i := 1; i < len(in); i++ {
		if step := math.Abs(out[i]/in[i] - out[i-1]/in[i-1]); step > 0.01 {
			t.Fatalf("the gain jumped by %.3f at sample %d", step, i)
		}
	}
	if math.Abs(out[1500]-in[1500]) > 1e-9 {
		t.Errorf("a sample far from any peak was turned down to %.3f", out[1500])
	}

	quiet := tone(440, 0.5, 0.1)
	same := append([]float64(nil), quiet...)
	limit(same, ceiling, reach)
	for i := range quiet {
		if same[i] != quiet[i] {
			t.Fatal("a clip with nothing over the ceiling was changed")
		}
	}
}

// The byte form does the same work, and leaves a clip too short to hold a
// sample pair alone.
func TestSpeechWorksOnBytes(t *testing.T) {
	Speech(nil)
	short := []byte{1, 2}
	Speech(short)
	if short[0] != 1 || short[1] != 2 {
		t.Error("a one-sample clip was changed")
	}
	pcm := make([]byte, 2*int(rate/2))
	fromFloat(tone(300, 0.08, 0.5), pcm)
	Speech(pcm)
	if got := loudness(toFloat(pcm)); math.Abs(got-targetLUFS) > 0.5 {
		t.Errorf("a quiet voice came out at %.1f LUFS, want %.0f", got, targetLUFS)
	}
}

func BenchmarkSpeech(b *testing.B) {
	pcm := make([]byte, 2*int(rate))
	fromFloat(tone(300, 0.9, 1), pcm)
	clip := make([]byte, len(pcm))
	for b.Loop() {
		copy(clip, pcm)
		Speech(clip)
	}
}

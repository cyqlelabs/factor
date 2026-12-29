// Package clarity cleans and levels synthesized speech, so Factor's voice is
// the same voice at the same loudness on the speakers and on a phone call,
// whatever the synthesizer, the sentence or the machine.
package clarity

import (
	"encoding/binary"
	"math"
)

// The work is done in Go, before the audio leaves Factor, because the sound
// server's own effects differ per machine and the user's mixer state is not
// something a spoken answer should depend on. Four passes, in this order, on
// s16le mono:
//
//   - a high-pass at highPassHz removes rumble and DC a synthesizer leaves
//     under the voice, which is what muddies it on small speakers;
//   - a low-pass at lowPassHz removes the hiss above the speech band, which
//     is where a neural vocoder's artifacts live and where a compressed music
//     stream under the voice fights it hardest;
//   - the clip is brought to targetLUFS by one gain over the whole of it, so
//     every sentence lands at the same loudness and keeps its own dynamics;
//   - a look-ahead limiter holds the peaks under ceilingDB by turning the
//     gain down around them, where clipping or a waveshaper would distort.
const (
	// rate is what every synthesizer Factor speaks through renders PCM at.
	rate = 24000.0

	highPassHz = 80.0
	lowPassHz  = 7500.0

	// targetLUFS is loud without being harsh, and leaves room for the peaks
	// of voiced consonants.
	targetLUFS = -18.0
	// maxBoost and maxCut bound the gain, in dB: a clip that is mostly noise
	// is not raised into a voice. The cut is the deeper of the two, because a
	// one-word clip from a synthesizer that normalizes its peaks arrives as
	// much as 7 dB over the target.
	maxBoost = 12.0
	maxCut   = -12.0

	// ceilingDB is the peak nothing passes, in dBFS. The room above it is for
	// the peaks between samples, which the speakers' converter reconstructs
	// and the resampler on the way to a phone does too.
	ceilingDB = -2.0
	// limiterReach is how far around a peak the limiter eases its gain, in
	// seconds: long enough not to be heard as distortion, short enough not to
	// be heard as a dip.
	limiterReach = 0.005
)

// The loudness is ITU-R BS.1770's: K-weighted power, averaged over the blocks
// that hold speech. The gates are the standard's, and they are the point of
// using it. A plain average counts the silence around a word, so "No." read
// quieter than it is and came out 4 dB louder than the sentence after it.
//
// The blocks are the one departure. The standard's 400 ms is longer than most
// one-word answers, which would leave them unmeasured or diluted again.
const (
	blockSeconds = 0.1
	hopSeconds   = 0.025
	// absoluteGate is the level, in LUFS, under which a block is not speech.
	// It is above the standard's -70 because a clip with nothing louder in it
	// holds no voice to level, only a noise floor to leave alone.
	absoluteGate = -50.0
	// relativeGate is how far under the average a block may be and still
	// count, in LU.
	relativeGate = -10.0
)

// Speech cleans and levels one clip of s16le mono PCM in place. It is a no-op
// on a clip too short to hold a sample pair.
func Speech(pcm []byte) {
	if len(pcm) < 4 {
		return
	}
	samples := toFloat(pcm)
	filter(samples)
	level(samples)
	fromFloat(samples, pcm)
}

// filter is the band pass: a second-order high-pass and a fourth-order (two
// cascaded second-order) low-pass, Butterworth both.
func filter(samples []float64) {
	hp, lp1, lp2 := highPass(highPassHz), lowPass(lowPassHz), lowPass(lowPassHz)
	for i, x := range samples {
		samples[i] = lp2.next(lp1.next(hp.next(x)))
	}
}

// level brings the clip to the target within the boost and cut bounds, then
// limits its peaks.
func level(samples []float64) {
	measured := loudness(samples)
	if math.IsInf(measured, -1) {
		return
	}
	gain := fromDB(math.Max(maxCut, math.Min(maxBoost, targetLUFS-measured)))
	for i := range samples {
		samples[i] *= gain
	}
	limit(samples, fromDB(ceilingDB), int(limiterReach*rate))
}

// loudness is the gated loudness of a clip in LUFS, or -Inf when no part of it
// is loud enough to be speech.
func loudness(samples []float64) float64 {
	shelf, rlb := kWeighting()
	// sums[i] is the K-weighted energy of everything before sample i, so any
	// block's energy is one subtraction.
	sums := make([]float64, len(samples)+1)
	for i, x := range samples {
		y := rlb.next(shelf.next(x))
		sums[i+1] = sums[i] + y*y
	}
	block := min(len(samples), int(blockSeconds*rate))
	hop := int(hopSeconds * rate)
	var powers []float64
	for start := 0; start+block <= len(samples); start += hop {
		powers = append(powers, (sums[start+block]-sums[start])/float64(block))
	}
	mean := meanAbove(powers, fromLUFS(absoluteGate))
	return toLUFS(meanAbove(powers, math.Max(fromLUFS(absoluteGate), mean*math.Pow(10, relativeGate/10))))
}

// meanAbove averages the powers over a floor, and is 0 when there are none.
func meanAbove(powers []float64, floor float64) float64 {
	var sum float64
	var n int
	for _, p := range powers {
		if p > floor {
			sum += p
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// limit holds every sample under the ceiling. Each sample's gain is the lowest
// any peak within reach asks for, averaged over that same reach, so the gain
// is already down when a peak arrives and comes back up smoothly behind it.
func limit(samples []float64, ceiling float64, reach int) {
	over := false
	need := make([]float64, len(samples))
	for i, x := range samples {
		need[i] = 1
		if a := math.Abs(x); a > ceiling {
			need[i] = ceiling / a
			over = true
		}
	}
	if !over {
		return
	}
	held := slidingMin(need, reach)
	var sum float64
	at := func(i int) float64 { return held[min(max(i, 0), len(held)-1)] }
	for i := -reach; i <= reach; i++ {
		sum += at(i)
	}
	width := float64(2*reach + 1)
	for i := range samples {
		samples[i] *= sum / width
		sum += at(i+reach+1) - at(i-reach)
	}
}

// slidingMin is the minimum of the values within reach of each index, kept
// with a queue of candidates so the cost does not grow with the reach.
func slidingMin(values []float64, reach int) []float64 {
	out := make([]float64, len(values))
	queue := make([]int, 0, 2*reach+1)
	next := 0
	for i := range values {
		for ; next < len(values) && next <= i+reach; next++ {
			for len(queue) > 0 && values[queue[len(queue)-1]] >= values[next] {
				queue = queue[:len(queue)-1]
			}
			queue = append(queue, next)
		}
		for queue[0] < i-reach {
			queue = queue[1:]
		}
		out[i] = values[queue[0]]
	}
	return out
}

func fromDB(db float64) float64 { return math.Pow(10, db/20) }

// lufsOffset is BS.1770's, which makes a 1 kHz tone read the same in LUFS as
// its RMS does in dBFS.
const lufsOffset = -0.691

func toLUFS(power float64) float64 { return lufsOffset + 10*math.Log10(power) }
func fromLUFS(l float64) float64   { return math.Pow(10, (l-lufsOffset)/10) }

// biquad is one second-order IIR section in direct form I.
type biquad struct {
	b0, b1, b2, a1, a2 float64
	x1, x2, y1, y2     float64
}

func (f *biquad) next(x float64) float64 {
	y := f.b0*x + f.b1*f.x1 + f.b2*f.x2 - f.a1*f.y1 - f.a2*f.y2
	f.x2, f.x1 = f.x1, x
	f.y2, f.y1 = f.y1, y
	return y
}

// lowPass and highPass are the Audio EQ Cookbook Butterworth sections
// (Q = 1/sqrt 2).
func lowPass(cutoff float64) *biquad {
	w := 2 * math.Pi * cutoff / rate
	alpha := math.Sin(w) / (2 * math.Sqrt2)
	cw := math.Cos(w)
	a0 := 1 + alpha
	return &biquad{
		b0: (1 - cw) / 2 / a0, b1: (1 - cw) / a0, b2: (1 - cw) / 2 / a0,
		a1: -2 * cw / a0, a2: (1 - alpha) / a0,
	}
}

func highPass(cutoff float64) *biquad {
	w := 2 * math.Pi * cutoff / rate
	alpha := math.Sin(w) / (2 * math.Sqrt2)
	cw := math.Cos(w)
	a0 := 1 + alpha
	return &biquad{
		b0: (1 + cw) / 2 / a0, b1: -(1 + cw) / a0, b2: (1 + cw) / 2 / a0,
		a1: -2 * cw / a0, a2: (1 - alpha) / a0,
	}
}

// kWeighting is BS.1770's pair of filters: a high shelf for the head in front
// of the ear, then a high-pass for how little the ear makes of the lows. The
// standard tabulates them at 48 kHz only; these are the analog prototypes
// behind that table, taken to this package's rate.
func kWeighting() (shelf, rlb *biquad) {
	const (
		shelfHz, shelfGain, shelfQ = 1681.974450955533, 3.999843853973347, 0.7071752369554196
		rlbHz, rlbQ                = 38.13547087602444, 0.5003270373238773
	)
	k := math.Tan(math.Pi * shelfHz / rate)
	vh := fromDB(shelfGain)
	vb := math.Pow(vh, 0.4996667741545416)
	a0 := 1 + k/shelfQ + k*k
	shelf = &biquad{
		b0: (vh + vb*k/shelfQ + k*k) / a0, b1: 2 * (k*k - vh) / a0, b2: (vh - vb*k/shelfQ + k*k) / a0,
		a1: 2 * (k*k - 1) / a0, a2: (1 - k/shelfQ + k*k) / a0,
	}
	k = math.Tan(math.Pi * rlbHz / rate)
	a0 = 1 + k/rlbQ + k*k
	rlb = &biquad{
		b0: 1, b1: -2, b2: 1,
		a1: 2 * (k*k - 1) / a0, a2: (1 - k/rlbQ + k*k) / a0,
	}
	return shelf, rlb
}

func toFloat(pcm []byte) []float64 {
	n := len(pcm) / 2
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		out[i] = float64(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) / 32768
	}
	return out
}

func fromFloat(samples []float64, pcm []byte) {
	for i, x := range samples {
		v := math.Round(x * 32767)
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(v)))
	}
}

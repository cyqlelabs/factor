//go:build e2e && linux

package e2e

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// speechClip is two seconds of somebody talking, as a phone line carries it.
// The detectors that decide a person is speaking are Factor's own and run for
// real, so it has to be a voice; what it says is up to the test.
//
//go:embed testdata/speech.ulaw
var speechClip []byte

// speech is both speech engines behind the OpenAI protocol. It hears whatever
// the test last had somebody say, and the voice it makes is a tone that lasts
// as long as the sentence would.
type speech struct {
	*httptest.Server
	journal // what it was asked to say aloud

	mu         sync.Mutex
	words      string
	deaf       atomic.Int32 // how many more recordings it fails on
	understood atomic.Int32 // the recordings it found words in
}

const (
	speechRate  = 24000 // what a synthesizer answers in
	letterTime  = 30 * time.Millisecond
	shortestSay = 300 * time.Millisecond
)

func newSpeech(t *testing.T) *speech {
	s := &speech{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	})
	mux.HandleFunc("POST /v1/audio/transcriptions", s.transcribe)
	mux.HandleFunc("POST /v1/audio/speech", s.synthesize)
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *speech) hear(words string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.words = words
}

func (s *speech) transcribe(w http.ResponseWriter, r *http.Request) {
	file, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	wav, _ := io.ReadAll(file)
	if s.deaf.Load() > 0 {
		s.deaf.Add(-1)
		http.Error(w, "out of memory", http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	words := s.words
	s.mu.Unlock()
	if len(wav) < 44 || loudness(wav[44:]) < 100 {
		words = ""
	}
	if words != "" {
		defer s.understood.Add(1)
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"text": words})
}

func (s *speech) synthesize(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Input string `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.add(req.Input)
	_, _ = w.Write(tone(saidIn(req.Input)))
}

// saidIn is how long a sentence takes to say.
func saidIn(text string) time.Duration {
	return max(shortestSay, time.Duration(len([]rune(text)))*letterTime)
}

func tone(length time.Duration) []byte {
	var pcm bytes.Buffer
	for i := range int(length.Seconds() * speechRate) {
		_ = binary.Write(&pcm, binary.LittleEndian,
			int16(8000*math.Sin(2*math.Pi*440*float64(i)/speechRate)))
	}
	return pcm.Bytes()
}

func loudness(pcm []byte) float64 {
	sum := 0.0
	for i := 0; i+1 < len(pcm); i += 2 {
		sample := float64(int16(binary.LittleEndian.Uint16(pcm[i:])))
		sum += sample * sample
	}
	return math.Sqrt(sum / math.Max(1, float64(len(pcm)/2)))
}

// ulaw is one sample of the line's own encoding, as PCM.
func ulaw(code byte) int16 {
	code = ^code
	size := (int(code&0x0F)<<3+0x84)<<(code>>4&7) - 0x84
	if code&0x80 != 0 {
		return int16(-size)
	}
	return int16(size)
}

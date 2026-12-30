package phone

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

// TranscriberRate is the sample rate every transcriber is fed.
const TranscriberRate = 16000

const (
	deepgramAPIBase = "https://api.deepgram.com"
	openaiAPIBase   = "https://api.openai.com/v1"

	transcribeTimeout = 30 * time.Second
	// callVoiceTimeout is for telling whose voice a caller's sentence is. No
	// question waits for it, and an old processor with other work to do takes
	// several times as long over the longest sentence as it took to say.
	callVoiceTimeout = 2 * time.Minute

	// maxSpeechResponse bounds what a speech API may hand back: minutes of
	// PCM, never gigabytes.
	maxSpeechResponse = 32 << 20
)

// speechHTTP outlasts the longest synthesis; each request sets a shorter
// deadline of its own.
var speechHTTP = &http.Client{Timeout: callVoiceTimeout + time.Minute}

// Transcriber turns what was said on a microphone or a phone line into text,
// over the two dialects the speech tiers speak: the OpenAI transcription
// protocol (Factor's own server, any local server, and OpenAI) and Deepgram's.
type Transcriber struct {
	Endpoint AudioEndpoint
	Language string
	APIKey   string // the cloud tier's; never sent to a local server
	APIBase  string // overrides the cloud tier's address
	Token    string // this boot's secret, set only for the server Factor runs
}

// Transcribe reads one utterance of 16 kHz mono s16le PCM.
func (t Transcriber) Transcribe(ctx context.Context, pcm []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, transcribeTimeout)
	defer cancel()
	switch t.Endpoint.Provider {
	case providerDeepgram:
		return t.transcribeDeepgram(ctx, pcm)
	case providerWhisper:
		base := t.APIBase
		if base == "" {
			base = openaiAPIBase
		}
		model := t.Endpoint.Model
		if model == "" {
			model = whisperModel
		}
		// Only Whisper scores its segments: OpenAI's gpt-4o transcribers
		// refuse the format that carries the scores.
		return t.transcribeOpenAI(ctx, base, model, t.APIKey, pcm, strings.HasPrefix(model, "whisper"))
	default: // local-openai
		// Plain text on purpose. Factor's own server defends its answer
		// before it gives it — Whisper's scored against these bars, the
		// transducer's gated by a speech detector — and a server the user
		// pointed us at is theirs: asking an unknown implementation for a
		// response format it may not implement would trade a defence for an
		// outage.
		return t.transcribeOpenAI(ctx, t.Endpoint.BaseURL, t.Endpoint.Model, t.Token, pcm, plainText)
	}
}

// What the managed server drops before it answers (is_hallucination, in
// speechserver.py), held here against the scores a cloud tier reports.
// Without this the fallback in resolveAudioTier silently gives up every
// defence the local tier had — and it fires exactly when things have already
// gone wrong, which is the worst moment to start answering questions nobody
// asked.
const (
	maxNoSpeechProb = 0.6
	minAvgLogprob   = -1.0

	// minDeepgramConfidence is a floor against a transcript squeezed out of
	// noise, not a quality bar. Deepgram scores ordinary speech far above it,
	// and quiet or heavily accented speech has to survive.
	minDeepgramConfidence = 0.5

	// plainText asks a transcriber for no scores.
	plainText = false
)

// transcribeOpenAI speaks the OpenAI transcription protocol, which the
// managed server, user-run local servers, and OpenAI itself all accept.
func (t Transcriber) transcribeOpenAI(ctx context.Context, base, model, key string, pcm []byte, scored bool) (string, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "utterance.wav")
	if err != nil {
		return "", err
	}
	if _, err := part.Write(WAV(pcm, TranscriberRate)); err != nil {
		return "", err
	}
	if model != "" {
		if err := form.WriteField("model", model); err != nil {
			return "", err
		}
	}
	// The protocol names a language and not a region: "es", never "es-AR".
	language, _, _ := strings.Cut(t.Language, "-")
	if err := form.WriteField("language", language); err != nil {
		return "", err
	}
	if scored {
		if err := form.WriteField("response_format", "verbose_json"); err != nil {
			return "", err
		}
	}
	if err := form.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	raw, err := DoSpeech(req)
	if err != nil {
		return "", fmt.Errorf("transcription: %w", err)
	}
	var reply struct {
		Text     string `json:"text"`
		Segments []struct {
			Text         string  `json:"text"`
			AvgLogprob   float64 `json:"avg_logprob"`
			NoSpeechProb float64 `json:"no_speech_prob"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return "", fmt.Errorf("transcription reply: %w", err)
	}
	// No segments is not an empty answer: a server that ignored the request
	// for them is taken at its word rather than silenced.
	if !scored || len(reply.Segments) == 0 {
		return strings.TrimSpace(reply.Text), nil
	}
	var kept []string
	for _, segment := range reply.Segments {
		if segment.NoSpeechProb > maxNoSpeechProb || segment.AvgLogprob < minAvgLogprob {
			continue
		}
		if text := strings.TrimSpace(segment.Text); text != "" {
			kept = append(kept, text)
		}
	}
	return strings.Join(kept, " "), nil
}

func (t Transcriber) transcribeDeepgram(ctx context.Context, pcm []byte) (string, error) {
	base := t.APIBase
	if base == "" {
		base = deepgramAPIBase
	}
	model := t.Endpoint.Model
	if model == "" {
		model = deepgramModel
	}
	url := fmt.Sprintf("%s/v1/listen?model=%s&language=%s", base, model, t.Language)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url,
		bytes.NewReader(WAV(pcm, TranscriberRate)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Token "+t.APIKey)
	req.Header.Set("Content-Type", "audio/wav")
	raw, err := DoSpeech(req)
	if err != nil {
		return "", fmt.Errorf("transcription: %w", err)
	}
	var reply struct {
		Results struct {
			Channels []struct {
				Alternatives []struct {
					Transcript string `json:"transcript"`
					// A pointer, so a carrier that does not score its answer
					// is taken at its word instead of read as zero and
					// thrown away.
					Confidence *float64 `json:"confidence"`
				} `json:"alternatives"`
			} `json:"channels"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return "", fmt.Errorf("transcription reply: %w", err)
	}
	if len(reply.Results.Channels) == 0 || len(reply.Results.Channels[0].Alternatives) == 0 {
		return "", nil
	}
	best := reply.Results.Channels[0].Alternatives[0]
	if best.Confidence != nil && *best.Confidence < minDeepgramConfidence {
		return "", nil
	}
	return strings.TrimSpace(best.Transcript), nil
}

// DoSpeech runs one speech request, folding a non-2xx status and the start of its
// body into the error.
func DoSpeech(req *http.Request) ([]byte, error) {
	resp, err := speechHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSpeechResponse))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(body))
		if len(detail) > 300 {
			detail = detail[:300]
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, detail)
	}
	return body, nil
}

// WAV wraps raw s16le mono PCM in the 44-byte RIFF header the
// transcription APIs expect.
func WAV(pcm []byte, rate int) []byte {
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

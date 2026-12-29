package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"mime/multipart"
	"net/http"
	"time"

	"github.com/cyqlelabs/factor/internal/channel/phone"
)

// The speech clients. Transcription is the phone channel's Transcriber; what
// is here speaks to the synthesizers: the OpenAI speech protocol (the managed
// server and any local one) and ElevenLabs' REST API. Every one is asked for
// headerless 24 kHz s16le mono, so one playback pipeline serves all of them.

const (
	elevenLabsAPIBase = "https://api.elevenlabs.io"

	elevenLabsModel = "eleven_flash_v2_5"

	// localTTSModel names the protocol rather than the weights, exactly as on
	// the phone tier: the voice is chosen on the speech server.
	localTTSModel = "tts-1"

	// defaultElevenLabsVoice is ElevenLabs' stock "Rachel" voice, used when no
	// voice id is configured — the REST endpoint, unlike Patter, has no
	// default of its own.
	defaultElevenLabsVoice = "21m00Tcm4TlvDq8ikWAM"

	sttTimeout = 30 * time.Second
	ttsTimeout = 60 * time.Second
)

// speechClient runs both halves of the pipeline for one resolved config.
type speechClient struct {
	cfg   Config
	token string // this boot's secret, sent only to the managed server
}

func newSpeechClient(cfg Config, token string) *speechClient {
	return &speechClient{cfg: cfg, token: token}
}

// transcribe turns one utterance of 16 kHz PCM into text.
func (s *speechClient) transcribe(ctx context.Context, pcm []byte) (string, error) {
	return phone.Transcriber{Endpoint: s.cfg.STT, Language: s.cfg.Language,
		APIKey: s.cfg.STTAPIKey, APIBase: s.cfg.STTAPIBase, Token: s.secretFor(s.cfg.STT)}.Transcribe(ctx, pcm)
}

// secretFor is this boot's secret for the server Factor runs, and nothing for
// one the user pointed a tier at.
func (s *speechClient) secretFor(e phone.AudioEndpoint) string {
	if e.BaseURL == phone.SpeechBaseURL(s.cfg.SpeechServer) {
		return s.token
	}
	return ""
}

// voiceReading is one person's speech inside an utterance, as the speech
// server heard it. Seconds is what the embedding was actually computed over —
// this person's speech with the gaps between their sentences and anything
// somebody else was talking over taken out — which is not End-Start, and is
// the number the length bars belong against.
type voiceReading struct {
	Start     float64   `json:"start"`
	End       float64   `json:"end"`
	Seconds   float64   `json:"seconds"`
	Embedding []float64 `json:"embedding"`
}

// voices asks the managed speech server who is in an utterance: one reading
// per distinct voice, in the order they first spoke, each with its own
// embedding. It always speaks to Factor's own server — the cloud tiers have
// no such endpoint, which is why speaker_id requires the managed server in
// the first place.
//
// Asking for the people rather than for "the embedding of this clip" is the
// whole point. A clip is whatever the voice-activity detector kept open, and
// a detector patient enough not to cut a thinking pause holds one segment
// across an entire exchange between two people; one vector over that is a
// blend belonging to neither, and answering with it gives both speakers the
// same name. The second return is the model that produced the vectors, which
// the profile store checks its own against.
func (s *speechClient) voices(ctx context.Context, pcm []byte) ([]voiceReading, string, error) {
	ctx, cancel := context.WithTimeout(ctx, sttTimeout)
	defer cancel()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "utterance.wav")
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(phone.WAV(pcm, captureRate)); err != nil {
		return nil, "", err
	}
	if err := form.Close(); err != nil {
		return nil, "", err
	}
	base := phone.SpeechBaseURL(s.cfg.SpeechServer)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/audio/voices", &body)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+s.token)
	raw, err := phone.DoSpeech(req)
	if err != nil {
		return nil, "", fmt.Errorf("speaker voices: %w", err)
	}
	var reply struct {
		Voices []voiceReading `json:"voices"`
		Model  string         `json:"model"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, "", fmt.Errorf("speaker voices reply: %w", err)
	}
	return reply.Voices, reply.Model, nil
}

// synthesize turns text into 24 kHz s16le mono PCM.
func (s *speechClient) synthesize(ctx context.Context, text string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, ttsTimeout)
	defer cancel()
	if s.cfg.TTS.Provider == providerElevenLabs {
		return s.synthesizeElevenLabs(ctx, text)
	}
	return s.synthesizeOpenAI(ctx, text)
}

func (s *speechClient) synthesizeOpenAI(ctx context.Context, text string) ([]byte, error) {
	model := s.cfg.TTS.Model
	if model == "" {
		model = localTTSModel
	}
	payload, err := json.Marshal(map[string]string{
		"model": model, "input": text, "voice": s.cfg.TTS.Voice, "response_format": "pcm",
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.cfg.TTS.BaseURL+"/audio/speech", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if secret := s.secretFor(s.cfg.TTS); secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	pcm, err := phone.DoSpeech(req)
	if err != nil {
		return nil, fmt.Errorf("synthesis: %w", err)
	}
	return pcm, nil
}

func (s *speechClient) synthesizeElevenLabs(ctx context.Context, text string) ([]byte, error) {
	base := s.cfg.TTSAPIBase
	if base == "" {
		base = elevenLabsAPIBase
	}
	voice := s.cfg.TTS.Voice
	if voice == "" {
		voice = s.cfg.VoiceID
	}
	if voice == "" {
		voice = defaultElevenLabsVoice
	}
	model := s.cfg.TTS.Model
	if model == "" {
		model = elevenLabsModel
	}
	payload, err := json.Marshal(map[string]string{"text": text, "model_id": model})
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/v1/text-to-speech/%s?output_format=pcm_24000", base, voice)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("xi-api-key", s.cfg.ElevenLabsAPIKey)
	pcm, err := phone.DoSpeech(req)
	if err != nil {
		return nil, fmt.Errorf("synthesis: %w", err)
	}
	return pcm, nil
}

// resolveAudioTier checks the local speech servers a config asks for, exactly
// as the phone does: an unreachable one falls back to the cloud tier when
// allowed and credentialed, and takes the channel down otherwise.
func resolveAudioTier(ctx context.Context, cfg Config) (Config, error) {
	if cfg.localSTT() {
		if err := phone.ProbeSpeechServer(ctx, cfg.STT.BaseURL); err != nil {
			if !cfg.localAudioFallback() {
				return cfg, fmt.Errorf("local speech-to-text server at %s is unreachable: %w", cfg.STT.BaseURL, err)
			}
			if cfg.STTAPIKey == "" {
				return cfg, fmt.Errorf("local speech-to-text server at %s is unreachable and there is no stt_api_key to fall back to the cloud with: %w",
					cfg.STT.BaseURL, err)
			}
			slog.Warn("local speech-to-text server unreachable; falling back to the cloud tier",
				"base_url", cfg.STT.BaseURL, "error", err)
			cfg.STT = phone.AudioEndpoint{Provider: providerDeepgram}
		}
	}
	if cfg.localTTS() {
		if err := phone.ProbeSpeechServer(ctx, cfg.TTS.BaseURL); err != nil {
			if !cfg.localAudioFallback() {
				return cfg, fmt.Errorf("local text-to-speech server at %s is unreachable: %w", cfg.TTS.BaseURL, err)
			}
			if cfg.ElevenLabsAPIKey == "" {
				return cfg, fmt.Errorf("local text-to-speech server at %s is unreachable and there is no elevenlabs_api_key to fall back to the cloud with: %w",
					cfg.TTS.BaseURL, err)
			}
			slog.Warn("local text-to-speech server unreachable; falling back to the cloud tier",
				"base_url", cfg.TTS.BaseURL, "error", err)
			cfg.TTS = phone.AudioEndpoint{Provider: providerElevenLabs, Voice: cfg.VoiceID}
		}
	}
	return cfg, nil
}

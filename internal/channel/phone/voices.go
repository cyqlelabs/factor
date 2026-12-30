package phone

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"

	"github.com/cyqlelabs/factor/internal/speakers"
)

// The lines a recording can come from, which the speech server reads voices
// off differently.
const (
	LineMicrophone = "microphone"
	LinePhone      = "phone"
)

// ReadVoices asks the managed speech server at base who is in a recording of
// 16 kHz mono PCM: one reading per distinct voice, in the order they first
// spoke, each with its own embedding.
//
// Asking for the people rather than for "the embedding of this clip" is the
// whole point. A clip is whatever the voice-activity detector kept open, and
// a detector patient enough not to cut a thinking pause holds one segment
// across an entire exchange between two people; one vector over that is a
// blend belonging to neither, and answering with it gives both speakers the
// same name. The second return is the model that produced the vectors, which
// the profile store checks its own against.
func ReadVoices(ctx context.Context, base, token string, pcm []byte, line string) ([]speakers.Reading, string, error) {
	timeout := transcribeTimeout
	if line == LinePhone {
		timeout = callVoiceTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("line", line); err != nil {
		return nil, "", err
	}
	part, err := form.CreateFormFile("file", "utterance.wav")
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(WAV(pcm, TranscriberRate)); err != nil {
		return nil, "", err
	}
	if err := form.Close(); err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/audio/voices", &body)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	raw, err := DoSpeech(req)
	if err != nil {
		return nil, "", fmt.Errorf("speaker voices: %w", err)
	}
	var reply struct {
		Voices []speakers.Reading `json:"voices"`
		Model  string             `json:"model"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, "", fmt.Errorf("speaker voices reply: %w", err)
	}
	return reply.Voices, reply.Model, nil
}

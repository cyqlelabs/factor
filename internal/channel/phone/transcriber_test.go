package phone

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Each cloud transcriber is asked in its own dialect, with its own key and a
// model where none was named.
func TestTranscriberSpeaksEachCloudsDialect(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/transcriptions") {
			_ = r.ParseMultipartForm(1 << 20)
			_, _ = io.WriteString(w, `{"text":"hello there"}`)
		} else {
			_, _ = io.WriteString(w, `{"results":{"channels":[{"alternatives":[{"transcript":"hello there"}]}]}}`)
		}
		got = r
	}))
	defer srv.Close()

	for _, provider := range []string{providerDeepgram, providerWhisper} {
		text, err := Transcriber{Endpoint: AudioEndpoint{Provider: provider}, Language: "es-AR", APIKey: "key", APIBase: srv.URL}.
			Transcribe(context.Background(), []byte("pcm!"))
		if err != nil || text != "hello there" {
			t.Fatalf("%s: %q, %v", provider, text, err)
		}
		switch auth := got.Header.Get("Authorization"); provider {
		case providerDeepgram:
			query := got.URL.Query()
			if auth != "Token key" || got.Header.Get("Content-Type") != "audio/wav" ||
				query.Get("model") != deepgramModel || query.Get("language") != "es-AR" {
				t.Errorf("deepgram was asked with %q, %v", auth, query)
			}
		case providerWhisper:
			if auth != "Bearer key" || got.FormValue("model") != whisperModel || got.FormValue("language") != "es" ||
				got.FormValue("response_format") != "verbose_json" {
				t.Errorf("whisper was asked with %q, %v", auth, got.Form)
			}
		}
	}

	// OpenAI's newer transcribers score nothing and refuse to be asked to.
	if _, err := (Transcriber{Endpoint: AudioEndpoint{Provider: providerWhisper, Model: "gpt-4o-transcribe"}, APIBase: srv.URL}).
		Transcribe(context.Background(), nil); err != nil || got.FormValue("response_format") != "" {
		t.Errorf("gpt-4o-transcribe was asked for %q, %v", got.FormValue("response_format"), err)
	}

	srv.Close()
	if _, err := (Transcriber{Endpoint: AudioEndpoint{Provider: providerDeepgram}, APIBase: srv.URL}).Transcribe(context.Background(), nil); err == nil {
		t.Error("a transcriber that is gone reported no error")
	}
}

// The bars the cloud tiers are held to are the managed server's own,
// restated in Go because the two cannot share a constant. Restated is how
// they drift, and a drift here is silent: the local tier would keep filtering
// while the fallback quietly stopped agreeing with it.
func TestCloudBarsMatchTheManagedServersOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "speechserver.py")
	if err := WriteSpeechScript(path); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		constant string
		want     float64
	}{
		{"MAX_NO_SPEECH_PROB", maxNoSpeechProb},
		{"MIN_AVG_LOGPROB", minAvgLogprob},
	} {
		found := regexp.MustCompile(tc.constant + ` = (-?[0-9.]+)`).FindSubmatch(script)
		if found == nil {
			t.Errorf("speechserver.py no longer defines %s", tc.constant)
			continue
		}
		got, err := strconv.ParseFloat(string(found[1]), 64)
		if err != nil {
			t.Errorf("%s = %q, which is not a number", tc.constant, found[1])
			continue
		}
		if got != tc.want {
			t.Errorf("%s = %v in the script but %v in the cloud tiers", tc.constant, got, tc.want)
		}
	}
}

// stubSTT answers every transcription request with one canned body.
func stubSTT(t *testing.T, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// The cloud tier is what resolveAudioTier falls back to when the local server
// stops answering — the moment the machine can least afford to start
// answering questions nobody asked. It reports the same scores the managed
// server filters on, so the same bars are held against them here.
func TestTranscribeWhisperDropsWhatTheDecoderDidNotHear(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{
			name: "the confident phrase invented over silence",
			body: `{"text":"Thanks for watching!","segments":[
				{"text":"Thanks for watching!","avg_logprob":-0.2,"no_speech_prob":0.95}]}`,
			want: "",
		},
		{
			name: "the mumbling read out of line noise",
			body: `{"text":"mm hm","segments":[
				{"text":"mm hm","avg_logprob":-1.8,"no_speech_prob":0.1}]}`,
			want: "",
		},
		{
			name: "a real sentence with one bad segment in it",
			body: `{"text":"open the door mm","segments":[
				{"text":"open the door","avg_logprob":-0.3,"no_speech_prob":0.05},
				{"text":" mm","avg_logprob":-2.0,"no_speech_prob":0.1}]}`,
			want: "open the door",
		},
		{
			// A server that ignored the request for scores is taken at its
			// word: silencing it would be worse than not filtering it.
			name: "a server that reported no segments",
			body: `{"text":"open the door"}`,
			want: "open the door",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := stubSTT(t, tc.body)
			whisper := Transcriber{Endpoint: AudioEndpoint{Provider: providerWhisper}, APIKey: "sk-openai", APIBase: base}
			got, err := whisper.Transcribe(context.Background(), []byte("pcm!"))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("text = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTranscribeDeepgramHoldsAConfidenceFloor(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"scored well", `{"results":{"channels":[{"alternatives":[
			{"transcript":"open the door","confidence":0.98}]}]}}`, "open the door"},
		{"squeezed out of noise", `{"results":{"channels":[{"alternatives":[
			{"transcript":"uh","confidence":0.11}]}]}}`, ""},
		// Nothing to judge it by, so it stands.
		{"unscored", `{"results":{"channels":[{"alternatives":[
			{"transcript":"open the door"}]}]}}`, "open the door"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := stubSTT(t, tc.body)
			deepgram := Transcriber{Endpoint: AudioEndpoint{Provider: providerDeepgram}, APIBase: base}
			got, err := deepgram.Transcribe(context.Background(), []byte("pcm!"))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("text = %q, want %q", got, tc.want)
			}
		})
	}
}

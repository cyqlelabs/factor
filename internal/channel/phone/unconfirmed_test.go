package phone

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
)

// silent is a server that takes every request and answers none, or only the
// start of an answer.
func silent(t *testing.T, started bool) *httptest.Server {
	t.Helper()
	over := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if started {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"sid":`))
			w.(http.Flusher).Flush()
		}
		select {
		case <-over:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(over); srv.Close() })
	return srv
}

// What the carrier was given and did not answer may have been sent, and a
// second try by the model or the pump is a second text on somebody's phone.
func TestATextTheCarrierDidNotConfirmIsNotCalledUnsent(t *testing.T) {
	for _, carrier := range []string{carrierTwilio, carrierTelnyx} {
		for name, started := range map[string]bool{"no answer": false, "half an answer": true} {
			t.Run(carrier+", "+name, func(t *testing.T) {
				srv := silent(t, started)
				p, _, _ := newTestPhone(t, func(cfg *Config) {
					cfg.Carrier, cfg.APIBase = carrier, srv.URL
					cfg.TelnyxAPIKey, cfg.TelnyxConnectionID, cfg.TelnyxPublicKey = "KEY-secret", "1", "key"
				})
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				defer cancel()
				res := (&smsTool{p}).Execute(ctx, map[string]any{"to": "owner", "message": "hi"})
				if !res.IsError || !strings.Contains(res.ForLLM, "may or may not have arrived") || strings.Contains(res.ForLLM, "could not send") {
					t.Errorf("the model was told %q", res.ForLLM)
				}
			})
		}
	}
}

// A gateway in front of the carrier gives up before Factor does.
func TestATextThatAGatewayGaveUpOnIsNotCalledUnsent(t *testing.T) {
	for _, carrier := range []string{carrierTwilio, carrierTelnyx} {
		for status, unconfirmed := range map[int]bool{502: true, 504: true, 500: false, 503: false, 429: false} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "upstream", status)
			}))
			p, _, _ := newTestPhone(t, func(cfg *Config) {
				cfg.Carrier, cfg.APIBase = carrier, srv.URL
				cfg.TelnyxAPIKey, cfg.TelnyxConnectionID, cfg.TelnyxPublicKey = "KEY-secret", "1", "key"
			})
			err := p.sendSMS(context.Background(), "+15550001111", "hi")
			srv.Close()
			if err == nil || errors.Is(err, channel.ErrUnconfirmed) != unconfirmed {
				t.Errorf("%s, HTTP %d: %v", carrier, status, err)
			}
		}
	}
}

// The shell heard the carrier refuse, so nothing is ringing.
func TestACallTheCarrierRefusedIsNotCalledUnconfirmed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"the carrier refused the call"}`, http.StatusBadGateway)
	}))
	defer srv.Close()
	p, _, _ := newTestPhone(t, nil)
	p.shell.control.base = srv.URL
	p.shell.healthy.Store(true)
	res := (&callTool{p}).Execute(context.Background(), map[string]any{"to": "owner", "goal": "say hi"})
	if !res.IsError || !strings.Contains(res.ForLLM, "could not place the call") {
		t.Errorf("the model was told %q", res.ForLLM)
	}
}

func TestATextThatNeverLeftMayBeSentAgain(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"no credit"}`, http.StatusPaymentRequired)
	}))
	defer refuses.Close()
	for name, base := range map[string]string{"nobody there": gone.URL, "refused": refuses.URL} {
		p, _, _ := newTestPhone(t, func(cfg *Config) { cfg.APIBase = base })
		if err := p.sendSMS(context.Background(), "+15550001111", "hi"); err == nil || errors.Is(err, channel.ErrUnconfirmed) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestACallTheShellDidNotConfirmIsNotDialledAgain(t *testing.T) {
	srv := silent(t, false)
	p, _, _ := newTestPhone(t, nil)
	p.shell.control.base = srv.URL
	p.shell.healthy.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	res := (&callTool{p}).Execute(ctx, map[string]any{"to": "owner", "goal": "say hi"})
	if !res.IsError || !strings.Contains(res.ForLLM, "may be ringing") {
		t.Errorf("the model was told %q", res.ForLLM)
	}
}

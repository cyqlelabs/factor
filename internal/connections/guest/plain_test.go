package guest

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"

	"github.com/cyqlelabs/factor/internal/swarm/wire"
)

type line func(*http.Request) (*http.Response, error)

func (l line) RoundTrip(r *http.Request) (*http.Response, error) { return l(r) }

// Whether the Factor may have a request is known from how far it got here, whatever the
// rendezvous says.
func TestWhatMayHaveArrived(t *testing.T) {
	broken := errors.New("closed: " + wire.NotOnline)
	send := func(method string, l line) error {
		req, _ := http.NewRequest(method, "https://x.swarm/", strings.NewReader("pay the rent"))
		resp, err := plain{l, func() {}}.RoundTrip(req)
		if err == nil {
			_, err = io.ReadAll(resp.Body)
		}
		return err
	}
	connected := func(r *http.Request) { httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{}) }
	cut := line(func(r *http.Request) (*http.Response, error) { connected(r); return nil, broken })
	for name, c := range map[string]struct {
		method string
		line   line
		unsure bool
	}{
		"no connection": {http.MethodPost, func(*http.Request) (*http.Response, error) { return nil, broken }, false},
		"cut off":       {http.MethodPost, cut, true},
		"only asked":    {http.MethodGet, cut, false},
		"broke off in the answer": {http.MethodPost, func(r *http.Request) (*http.Response, error) {
			connected(r)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(io.MultiReader(strings.NewReader("data: "), failing{broken}))}, nil
		}, true},
	} {
		err := send(c.method, c.line)
		if !errors.Is(err, ErrAway) || errors.As(err, new(Unsure)) != c.unsure {
			t.Errorf("%s: %v, unsure %v", name, err, errors.As(err, new(Unsure)))
		}
	}
}

type failing struct{ error }

func (f failing) Read([]byte) (int, error) { return 0, f.error }

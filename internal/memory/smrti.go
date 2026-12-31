package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Client talks to a smrti REST server. apiKey authenticates to smrti via
// X-Api-Key; extractKey rides in Authorization: Bearer so smrti can forward
// it to the LLM used for entity extraction (the middleware accepts either
// header for its own auth, by design).
type Client struct {
	baseURL    string
	apiKey     string
	extractKey string
	http       *http.Client
	healthy    atomic.Bool
	// Data calls in flight, and when the last one finished (unix nanos).
	// Restarting the engine is only safe in the gap between them, so the
	// upgrade path reads both through Idle.
	inflight   atomic.Int64
	lastActive atomic.Int64
	// routing is refreshed by every /status response: a `spaces` key is the
	// engine advertising per-request space routing. Old engines silently drop
	// unknown fields — the memory would land in the wrong space, not error —
	// so space fields are only ever sent once the engine has proved support.
	routing atomic.Pointer[spaceRouting]
	// attends is refreshed by the same probe, from the version the engine
	// reports. It stays false until an engine has said it is new enough,
	// because an older one ignores boost:false and recalls with the boost on.
	attends atomic.Bool
}

// spaceRouting is what the last status probe said about spaces: whether the
// engine routes them, and the space it writes to when a request stays silent.
type spaceRouting struct {
	ok    bool
	space string
}

func NewClient(baseURL, apiKey, extractKey string) *Client {
	return &Client{
		baseURL:    baseURL,
		apiKey:     apiKey,
		extractKey: extractKey,
		http:       &http.Client{Timeout: 30 * time.Second},
	}
}

// SetTimeout bounds one HTTP call to the engine. The constructor's 30s is
// what a loopback sidecar needs and then some; an engine reached over a
// network may need more. It is not a dial for waiting out a slow recall —
// a recall that takes tens of seconds is a broken recall, and the turn it
// belongs to is one the user is sitting through.
func (c *Client) SetTimeout(d time.Duration) {
	if d > 0 {
		c.http.Timeout = d
	}
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	return c.doWith(ctx, c.http, method, path, body, out)
}

// warmQuery is what the warm-up asks. Any text does: the point is the
// embedding model it makes the engine load, not the answer.
const warmQuery = "warm-up"

// Warm makes a freshly started engine load its models now rather than on the
// first turn. Measured on a 3.5 GB box, the first recall after a start took
// 29 s — the embedding model coming off disk — against the 10 s a turn waits
// for its memory, so every engine restart cost the next turn its recall. The
// call is bounded by ctx alone rather than by the request timeout, which is
// sized for a warm engine and is exactly what a cold one cannot meet.
func (c *Client) Warm(ctx context.Context) error {
	defer c.activity()()
	// A read that leaves no trace: an ordinary recall raises the attention of
	// whatever best matches "warm-up" on every engine start, and spends the
	// decision deadline judging candidates for a question nobody asked. An
	// engine too old to know the flags ignores them.
	body := map[string]any{"query": warmQuery, "top_k": 1, "boost": false, "rerank": false}
	return c.doWith(ctx, &http.Client{}, http.MethodPost, "/recall", body, nil)
}

func (c *Client) doWith(ctx context.Context, client *http.Client, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("X-Api-Key", c.apiKey)
	}
	if c.extractKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.extractKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		c.healthy.Store(false)
		// A deadline is an engine that is up and slow: called unreachable,
		// the agent went looking for one that was down.
		if isTimeout(err) {
			return fmt.Errorf("smrti did not answer %s %s in time: %w", method, path, err)
		}
		return fmt.Errorf("smrti unreachable: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode >= 500 {
			c.healthy.Store(false) // server up but failing; don't act on stale health
		}
		msg := string(data)
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("smrti %s %s: HTTP %d: %s", method, path, resp.StatusCode, msg)
	}
	c.healthy.Store(true)
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// activity marks one data request in flight; the returned call ends it. Only
// the calls that touch the graph are tracked: the supervisor probes /status
// every 30 seconds, so counting probes would leave the engine never idle and
// never upgradable.
func (c *Client) activity() func() {
	c.inflight.Add(1)
	return func() {
		c.lastActive.Store(time.Now().UnixNano())
		c.inflight.Add(-1)
	}
}

// Idle reports that nothing is reading or writing the graph right now and
// nothing has for quiet. Swapping the engine out from under a live request
// loses that memory, so the upgrade waits for this to be true.
func (c *Client) Idle(quiet time.Duration) bool {
	if c.inflight.Load() > 0 {
		return false
	}
	last := c.lastActive.Load()
	return last == 0 || time.Since(time.Unix(0, last)) >= quiet
}

func (c *Client) Remember(ctx context.Context, req RememberRequest) (string, error) {
	defer c.activity()()
	if req.Type == "" {
		req.Type = "episode"
	}
	if req.Probability == 0 {
		req.Probability = 0.8
	}
	var out struct {
		Status string `json:"status"`
		AtomID string `json:"atom_id"`
	}
	if req.Type == "belief" && req.Evidence != "" {
		body := map[string]any{"statement": req.Content, "probability": req.Probability, "evidence": req.Evidence}
		// Same rule as /remember below: sent only when set, so an engine too
		// old to read it sees the payload it always saw. Without it a belief
		// the agent asserted about its own work was filed with user standing.
		if req.Source != "" {
			body["source"] = req.Source
		}
		c.addSpace(body, req.Space)
		if err := c.do(ctx, http.MethodPost, "/believe", body, &out); err != nil {
			return "", err
		}
		return out.AtomID, nil
	}
	body := map[string]any{"content": req.Content, "type": req.Type, "probability": req.Probability}
	if req.Valence != nil {
		body["valence"] = *req.Valence
	}
	// Omitted when empty so the payload is byte-identical to what earlier
	// builds sent; older smrti versions ignore the field, newer ones default
	// it to "user", so either way an unset source behaves as before.
	if req.Source != "" {
		body["source"] = req.Source
	}
	// An engine that predates the field ignores it and stores the repeat, as
	// it always did.
	if req.UnlessStored {
		body["unless_stored"] = true
	}
	c.addSpace(body, req.Space)
	if err := c.do(ctx, http.MethodPost, "/remember", body, &out); err != nil {
		return "", err
	}
	return out.AtomID, nil
}

// addSpace attaches a space to a request body — only when one is asked for
// and the engine has advertised space routing, so payloads to older engines
// stay byte-identical to pre-space builds.
func (c *Client) addSpace(body map[string]any, space string) {
	if ok, _ := c.SpaceSupport(); space != "" && ok {
		body["space"] = space
	}
}

// SpaceSupport reports what the last status probe said about space routing.
func (c *Client) SpaceSupport() (bool, string) {
	r := c.routing.Load()
	if r == nil {
		return false, ""
	}
	return r.ok, r.space
}

func (c *Client) Recall(ctx context.Context, query string, topK int, minConfidence float64, scope Scope) ([]Memory, error) {
	return c.recall(ctx, query, topK, minConfidence, scope, true)
}

// RecallQuiet recalls without raising the attention of what comes back; the
// caller boosts what it actually used with Attend. Only meaningful when
// Attends reports true: an older engine ignores the flag and boosts anyway.
func (c *Client) RecallQuiet(ctx context.Context, query string, topK int, minConfidence float64, scope Scope) ([]Memory, error) {
	return c.recall(ctx, query, topK, minConfidence, scope, false)
}

func (c *Client) recall(ctx context.Context, query string, topK int, minConfidence float64, scope Scope, boost bool) ([]Memory, error) {
	if query == "" {
		return nil, nil
	}
	defer c.activity()()
	if topK <= 0 {
		topK = 10
	}
	var out struct {
		Memories []Memory `json:"memories"`
	}
	body := map[string]any{"query": query, "top_k": topK, "min_confidence": minConfidence}
	// Sent only to turn the boost off, so a boosting recall is the payload
	// it always was.
	if !boost {
		body["boost"] = false
	}
	c.addSpace(body, scope.Space)
	if ok, _ := c.SpaceSupport(); len(scope.ReadSpaces) > 0 && ok {
		body["read_spaces"] = scope.ReadSpaces
	}
	if err := c.do(ctx, http.MethodPost, "/recall", body, &out); err != nil {
		return nil, err
	}
	return out.Memories, nil
}

// attendBatch is the most ids the engine takes in one /attend.
const attendBatch = 64

// Attend gives ids the access boost a recall would have given them, in the
// space the turn writes to. That is where a recall's own boost lands too:
// atoms read from an overlay space are left alone, so a private turn cannot
// move the attention of the shared graph.
func (c *Client) Attend(ctx context.Context, ids []string, space string) error {
	defer c.activity()()
	for len(ids) > 0 {
		n := min(len(ids), attendBatch)
		body := map[string]any{"atom_ids": ids[:n]}
		c.addSpace(body, space)
		if err := c.do(ctx, http.MethodPost, "/attend", body, nil); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

// Attends reports whether the engine can recall without boosting and then
// boost what the caller kept. Both arrived over two releases — /attend in
// smrti 0.19.1, a recall that honours boost:false in 0.21.4 — and an engine
// between them would boost every candidate on the recall and the kept ones
// again on the attend, so only the second release counts.
func (c *Client) Attends() bool { return c.attends.Load() }

// quietRecallSince is the first smrti release whose recall honours boost:false.
var quietRecallSince = [3]int{0, 21, 4}

// versionAtLeast compares a reported release version against want. Anything
// that does not parse as one — "dev", an empty field — is not new enough,
// which keeps the engine on the recall it has always had.
func versionAtLeast(v string, want [3]int) bool {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return false
	}
	var have [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return false
		}
		have[i] = n
	}
	for i := range have {
		if have[i] != want[i] {
			return have[i] > want[i]
		}
	}
	return true
}

func (c *Client) Forget(ctx context.Context, query, reason, space string) error {
	defer c.activity()()
	body := map[string]any{"query": query}
	if reason != "" {
		body["reason"] = reason
	}
	c.addSpace(body, space)
	return c.do(ctx, http.MethodPost, "/forget", body, nil)
}

// MergeSpaces grows the bridge between two spaces and reports how many atoms
// it materialized. The engine names the bridge itself, commutatively, so the
// same pair always lands in the same space however the call is ordered.
func (c *Client) MergeSpaces(ctx context.Context, space, other string, minJaccard float64) (int, error) {
	defer c.activity()()
	if ok, _ := c.SpaceSupport(); !ok {
		return 0, fmt.Errorf("this memory engine does not route spaces")
	}
	body := map[string]any{"space": space, "other_space": other, "min_jaccard": minJaccard}
	var out struct {
		Created int `json:"bridges_created"`
	}
	if err := c.do(ctx, http.MethodPost, "/space_merge", body, &out); err != nil {
		return 0, err
	}
	return out.Created, nil
}

// reflectTimeout bounds one consolidation epoch, which is not a request like
// the others: its cost is the graph and the disk under it. Measured on the
// 3.5 GB box against smrti 0.22.4, an epoch over 4,850 atoms took 124 s on its
// disk — every neighbour update a commit of its own — and a call waits behind
// the epoch the engine runs on its own every minute, so the 30 s the other
// calls get failed every /reflect there.
const reflectTimeout = 5 * time.Minute

func (c *Client) Reflect(ctx context.Context) (map[string]any, error) {
	defer c.activity()()
	ctx, cancel := context.WithTimeout(ctx, reflectTimeout)
	defer cancel()
	out := map[string]any{}
	if err := c.doWith(ctx, &http.Client{}, http.MethodPost, "/reflect", struct{}{}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) Status(ctx context.Context) (map[string]any, error) {
	out := map[string]any{}
	if err := c.do(ctx, http.MethodGet, "/status", nil, &out); err != nil {
		return nil, err
	}
	_, ok := out["spaces"]
	space, _ := out["space"].(string)
	c.routing.Store(&spaceRouting{ok: ok, space: space})
	version, _ := out["version"].(string)
	c.attends.Store(versionAtLeast(version, quietRecallSince))
	return out, nil
}

// CheckHealth probes /status with a short deadline and updates Healthy().
func (c *Client) CheckHealth(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := c.Status(ctx)
	return err
}

// isTimeout reports a request that ran out of time rather than one that could
// not reach the engine.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (c *Client) Enabled() bool { return true }
func (c *Client) Healthy() bool { return c.healthy.Load() }
func (c *Client) Close() error  { return nil }

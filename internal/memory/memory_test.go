package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/provider"
)

// fakeSmrti implements just enough of the smrti REST surface.
func fakeSmrti(t *testing.T) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var remembered []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/remember", "/believe":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			body["_path"] = r.URL.Path
			body["_auth"] = r.Header.Get("Authorization")
			body["_apikey"] = r.Header.Get("X-Api-Key")
			remembered = append(remembered, body)
			_, _ = w.Write([]byte(`{"status":"ok","atom_id":"atom-1"}`))
		case "/recall":
			_, _ = w.Write([]byte(`{"memories":[
				{"id":"m1","content":"The deploy pipeline broke after force-push","type":"episode","confidence":0.9,"severity":"critical_warning","salience":0.8,"valence":-0.7},
				{"id":"m2","content":"Nico prefers Go for system tools","type":"belief","confidence":0.75,"severity":"context","salience":0.6}
			]}`))
		case "/forget":
			_, _ = w.Write([]byte(`{"status":"ok","softened":2}`))
		case "/reflect":
			_, _ = w.Write([]byte(`{"beliefs_updated":3,"atoms_pruned":1}`))
		case "/status":
			_, _ = w.Write([]byte(`{"total_atoms":42,"spaces":["main"]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &remembered
}

func TestClientRememberRoutesBeliefs(t *testing.T) {
	srv, remembered := fakeSmrti(t)
	c := NewClient(srv.URL, "smrti-key", "llm-key")

	id, err := c.Remember(context.Background(), RememberRequest{Content: "plain episode"})
	if err != nil || id != "atom-1" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	_, err = c.Remember(context.Background(), RememberRequest{
		Content: "Python is best for ML", Type: "belief", Probability: 0.9, Evidence: "team survey", Source: "agent",
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(*remembered) != 2 {
		t.Fatalf("recorded %d calls", len(*remembered))
	}
	first, second := (*remembered)[0], (*remembered)[1]
	if first["_path"] != "/remember" || first["content"] != "plain episode" {
		t.Errorf("first = %v", first)
	}
	if second["_path"] != "/believe" || second["statement"] != "Python is best for ML" || second["evidence"] != "team survey" {
		t.Errorf("belief with evidence must use /believe: %v", second)
	}
	// Who asserted it travels with the belief too: without it the engine
	// gives an agent's own conclusion the standing of something the user said.
	if second["source"] != "agent" {
		t.Errorf("believe must carry source: %v", second)
	}
	// auth split: smrti key in X-Api-Key, LLM extraction key in Authorization
	if first["_apikey"] != "smrti-key" || first["_auth"] != "Bearer llm-key" {
		t.Errorf("auth headers = %v / %v", first["_apikey"], first["_auth"])
	}
}

func TestClientRecallParsesMemories(t *testing.T) {
	srv, _ := fakeSmrti(t)
	c := NewClient(srv.URL, "", "")
	mems, err := c.Recall(context.Background(), "deploys", 5, 0.1, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if len(mems) != 2 || mems[0].Severity != SeverityCriticalWarning || mems[0].Valence != -0.7 {
		t.Fatalf("mems = %+v", mems)
	}
	if !c.Healthy() {
		t.Error("client should be healthy after success")
	}
}

func TestClientUnreachableMarksUnhealthy(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "", "")
	if _, err := c.Recall(context.Background(), "x", 5, 0.1, Scope{}); err == nil {
		t.Fatal("expected error")
	}
	if c.Healthy() {
		t.Error("client should be unhealthy after failure")
	}
}

// A slow engine is not called unreachable: on the box that sent the agent
// looking for an engine that was down.
func TestClientSlowAnswerSaysSo(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	c := NewClient(srv.URL, "", "")
	c.SetTimeout(20 * time.Millisecond)
	_, err := c.Recall(context.Background(), "x", 5, 0.1, Scope{})
	if err == nil || !strings.Contains(err.Error(), "did not answer POST /recall in time") {
		t.Fatalf("err = %v", err)
	}
}

// An epoch outlasts the deadline every other call gets: measured at 124 s on
// the 3.5 GB box's disk, against 30 s.
func TestClientReflectOutlastsRequestTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		_, _ = w.Write([]byte(`{"beliefs_updated":1}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "", "")
	c.SetTimeout(20 * time.Millisecond)
	report, err := c.Reflect(context.Background())
	if err != nil || report["beliefs_updated"] != float64(1) {
		t.Fatalf("reflect = %v, %v", report, err)
	}
}

func TestBuildRecallQuery(t *testing.T) {
	history := []provider.Message{
		{Role: "user", Content: "first message"},
		{Role: "tool", Content: "tool noise"},
		{Role: "assistant", Content: "second"},
		{Role: "user", Content: "third"},
	}
	q := BuildRecallQuery(history, "current question", 2, 500)
	if strings.Contains(q, "first") || strings.Contains(q, "tool noise") {
		t.Errorf("query kept excluded content: %q", q)
	}
	for _, want := range []string{"second", "third", "current question"} {
		if !strings.Contains(q, want) {
			t.Errorf("query missing %q: %q", want, q)
		}
	}
	long := BuildRecallQuery(nil, strings.Repeat("a", 600)+"TAIL", 5, 100)
	if len(long) != 100 || !strings.HasSuffix(long, "TAIL") {
		t.Errorf("truncation must keep the tail: len=%d", len(long))
	}
}

func TestFormatMemoriesSections(t *testing.T) {
	out := FormatMemories([]Memory{
		{Content: "force-pushed to main and broke CI", Severity: SeverityCriticalWarning, Confidence: 0.92},
		{Content: "polling is fine here", Severity: SeverityKnownAntipattern, Confidence: 0.8},
		{Content: "user timezone is UTC-3", Severity: SeverityContext, Confidence: 0.7},
	}, 500)
	if !strings.Contains(out, "YOU MUST NOT repeat this past mistake (92% confidence): force-pushed") {
		t.Errorf("constraint missing: %s", out)
	}
	if !strings.Contains(out, "AVOID this known antipattern") {
		t.Errorf("antipattern missing: %s", out)
	}
	if !strings.Contains(out, "Note (70% confidence): user timezone") {
		t.Errorf("background missing: %s", out)
	}
	if FormatMemories(nil, 100) != "" {
		t.Error("no memories must produce empty prompt section")
	}
}

func TestAmbientSkipsIgnoredAndUnhealthy(t *testing.T) {
	srv, remembered := fakeSmrti(t)
	c := NewClient(srv.URL, "", "")
	_ = c.CheckHealth(context.Background())
	a := NewAmbient(c, 5, 0.3, 5, 500, 500, []string{"^HEARTBEAT_OK$"}, SpacePolicy{})

	a.StoreExchange("cli", "", "", "", "HEARTBEAT_OK", "real reply")
	if len(*remembered) != 1 || !strings.Contains((*remembered)[0]["content"].(string), "real reply") {
		t.Errorf("ignore patterns not applied: %v", *remembered)
	}

	prompt := a.MemoryPrompt(context.Background(), nil, "what about deploys?")
	if !strings.Contains(prompt, "YOU MUST NOT") {
		t.Errorf("prompt = %q", prompt)
	}

	// An engine that is configured but not answering: no recall, no panic,
	// and the turn told so rather than handed an empty past.
	dead := NewClient("http://127.0.0.1:1", "", "")
	deadAmbient := NewAmbient(dead, 5, 0.3, 5, 500, 500, nil, SpacePolicy{})
	if p := deadAmbient.MemoryPrompt(context.Background(), nil, "q"); !strings.Contains(p, "could not be consulted") {
		t.Errorf("unhealthy engine injected: %q, want the turn told", p)
	}
	// Memory switched off entirely says nothing at all.
	if p := NewAmbient(Noop{}, 5, 0.3, 5, 500, 500, nil, SpacePolicy{}).MemoryPrompt(context.Background(), nil, "q"); p != "" {
		t.Errorf("memory that is off injected: %q", p)
	}
}

func TestDeriveExtract(t *testing.T) {
	prov := config.ProviderConfig{Type: "openrouter", APIKey: "sk-or", Model: "meta/llama"}
	es := DeriveExtract(config.MemoryConfig{}, prov)
	if es.Mode != "hybrid" || es.URL != "https://openrouter.ai/api" || es.Key != "sk-or" || es.Model != "meta/llama" {
		t.Errorf("derived = %+v", es)
	}

	es = DeriveExtract(config.MemoryConfig{ExtractMode: "local"}, prov)
	if es.Mode != "local" || es.URL != "" {
		t.Errorf("local = %+v", es)
	}

	anthOnly := config.ProviderConfig{Type: "anthropic", APIKey: "ak", Model: "claude"}
	es = DeriveExtract(config.MemoryConfig{}, anthOnly)
	if es.Mode != "local" {
		t.Errorf("anthropic-only should fall back to local extraction: %+v", es)
	}

	es = DeriveExtract(config.MemoryConfig{ExtractURL: "http://127.0.0.1:11434/v1", ExtractModel: "qwen3"}, prov)
	if es.URL != "http://127.0.0.1:11434" || es.Model != "qwen3" {
		t.Errorf("explicit = %+v", es)
	}
	// An explicit endpoint must never be handed the provider's key.
	if es.Key != "" {
		t.Errorf("explicit endpoint got key %q, want the provider's key withheld", es.Key)
	}
	es = DeriveExtract(config.MemoryConfig{
		ExtractURL: "https://extract.example/v1", ExtractModel: "m", ExtractAPIKey: "sk-extract",
	}, prov)
	if es.Key != "sk-extract" {
		t.Errorf("explicit endpoint key = %q, want its own configured key", es.Key)
	}

	// Only the model is overridden: the inherited endpoint keeps its key, so
	// extraction can run on a cheaper model than the agent itself.
	es = DeriveExtract(config.MemoryConfig{ExtractMode: "llm", ExtractModel: "google/gemini-3.1-flash-lite"}, prov)
	if es.Mode != "llm" || es.URL != "https://openrouter.ai/api" || es.Key != "sk-or" ||
		es.Model != "google/gemini-3.1-flash-lite" {
		t.Errorf("model-only override = %+v", es)
	}
}

func TestSidecarAdoptsRunningServer(t *testing.T) {
	srv, _ := fakeSmrti(t)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	cfg := config.Default().Memory
	cfg.Host, cfg.Port = u.Hostname(), port
	cfg.Command = "/nonexistent-binary-that-must-not-run"
	cfg.AutoInstall = false // a test must never install or spawn the real smrti

	eng, err := NewEngine(context.Background(), cfg, ExtractSettings{Mode: "local"}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	deadline := time.Now().Add(3 * time.Second)
	for !eng.Healthy() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !eng.Healthy() {
		t.Fatal("engine did not adopt the running server")
	}
	if _, err := eng.Recall(context.Background(), "anything", 3, 0.1, Scope{}); err != nil {
		t.Fatal(err)
	}
}

func TestSidecarDegradedWhenBinaryMissing(t *testing.T) {
	cfg := config.Default().Memory
	cfg.Host, cfg.Port = "127.0.0.1", 1 // nothing listens here
	cfg.Command = "/nonexistent-binary-that-must-not-run"
	cfg.AutoInstall = false // the point here is the missing binary, not the installer
	cfg.StartupTimeoutSecs = 1

	eng, err := NewEngine(context.Background(), cfg, ExtractSettings{Mode: "local"}, "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if eng.Healthy() {
		t.Error("engine cannot be healthy without a server")
	}
	done := make(chan struct{})
	go func() { _ = eng.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung")
	}
}

// A missing smrti is no longer a dead end: the sidecar installs it. That must
// happen at most once per process, though — a machine with no usable Python
// installer must not re-run a multi-minute install on every restart.
func TestSidecarAutoInstallsOnceThenGivesUp(t *testing.T) {
	f := newFakeEnv(t, "uv") // uv is present, but every install fails
	f.fail("uv tool install smrti", "resolution impossible")

	cfg := config.Default().Memory
	cfg.Host, cfg.Port = "127.0.0.1", 1
	s := &Sidecar{client: NewClient("http://127.0.0.1:1", "", ""), cfg: cfg}

	if _, err := s.resolveCommand(context.Background()); err == nil {
		t.Fatal("expected the failing install to surface")
	}
	if f.installs != 1 {
		t.Fatalf("ran %d install commands, want 1", f.installs)
	}
	if _, err := s.resolveCommand(context.Background()); err == nil {
		t.Fatal("expected the second attempt to fail too")
	}
	if f.installs != 1 {
		t.Errorf("the installer ran again (%d attempts) after failing once", f.installs)
	}

	cfg.AutoInstall = false
	off := &Sidecar{client: NewClient("http://127.0.0.1:1", "", ""), cfg: cfg}
	if _, err := off.resolveCommand(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "auto_install is off") {
		t.Errorf("error = %v", err)
	}
	if f.installs != 1 {
		t.Error("auto_install=false still ran the installer")
	}
}

func TestNewEngineModes(t *testing.T) {
	eng, err := NewEngine(context.Background(), config.MemoryConfig{Mode: "off"}, ExtractSettings{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := eng.(Noop); !ok {
		t.Errorf("off mode = %T", eng)
	}
	if _, err := NewEngine(context.Background(), config.MemoryConfig{Mode: "bogus"}, ExtractSettings{}, ""); err == nil {
		t.Error("bogus mode accepted")
	}
}

// Answering is what stops the wizard offering to install an engine on top of
// a working one: a smrti in Docker, in a venv, or on another box is a working
// memory whatever this filesystem holds.
func TestAnsweringRecognizesALiveEngine(t *testing.T) {
	srv, _ := fakeSmrti(t)
	cfg := config.Default().Memory
	cfg.Mode = "external"
	cfg.URL = srv.URL
	if !Answering(context.Background(), cfg) {
		t.Error("a live engine was not recognized; setup would offer to install over it")
	}
}

func TestAnsweringReportsNothingListening(t *testing.T) {
	cfg := config.Default().Memory
	cfg.Mode = "external"
	cfg.URL = fmt.Sprintf("http://127.0.0.1:%d", freePort(t))
	if Answering(context.Background(), cfg) {
		t.Error("nothing is listening, yet an engine was reported answering")
	}
}

// Space routing is only claimed when the engine confirmed it. Noop is the
// memory-off engine, and claiming support it does not have would route writes
// to a space nothing reads.
func TestNoopReportsNoSpaceSupport(t *testing.T) {
	ok, space := Noop{}.SpaceSupport()
	if ok || space != "" {
		t.Errorf("Noop.SpaceSupport() = (%v, %q), want (false, \"\")", ok, space)
	}
}

// The sidecar owns no routing state of its own: it answers with what the
// client learned from the engine's last status, or the space warning would
// contradict where writes actually land.
func TestSidecarSpaceSupportComesFromTheClient(t *testing.T) {
	srv, _ := fakeSmrti(t) // its /status advertises a "spaces" key
	cfg := config.Default().Memory
	cfg.URL = srv.URL
	s := &Sidecar{client: NewClient(srv.URL, "", ""), cfg: cfg, external: true}

	// Nothing has been asked of the engine yet, so nothing is known about it:
	// an unprobed engine must not be reported as routing-capable.
	if ok, space := s.SpaceSupport(); ok || space != "" {
		t.Errorf("unprobed engine reports (%v, %q); routing was claimed on nothing", ok, space)
	}

	if _, err := s.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	ok, space := s.SpaceSupport()
	if !ok {
		t.Error("the engine advertised spaces, but the sidecar does not report support")
	}
	if space != "" {
		t.Errorf("engine space = %q; this engine names none", space)
	}
}

func TestWarmOutlivesTheRequestTimeout(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/recall" {
			t.Errorf("warm-up hit %s, want /recall", r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		queries = append(queries, body["query"].(string))
		mu.Unlock()
		if body["query"] == warmQuery && (body["boost"] != false || body["rerank"] != false) {
			t.Errorf("warm-up body = %v; it must neither boost nor judge", body)
		}
		time.Sleep(60 * time.Millisecond) // a cold engine loading its model
		_, _ = w.Write([]byte(`{"memories":[]}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "", "")
	c.SetTimeout(10 * time.Millisecond) // sized for a warm engine

	if _, err := c.Recall(context.Background(), "q", 1, 0, Scope{}); err == nil {
		t.Fatal("a recall slower than the request timeout should fail; the warm-up is what must not")
	}
	if err := c.Warm(context.Background()); err != nil {
		t.Fatalf("warm-up bound by the request timeout: %v", err)
	}
	mu.Lock()
	seen := append([]string(nil), queries...)
	mu.Unlock()
	if want := []string{"q", warmQuery}; !slices.Equal(seen, want) {
		t.Errorf("recall queries = %q, want %q", seen, want)
	}
	if c.Idle(time.Hour) {
		t.Error("a warm-up is graph activity; the engine must not read as idle right after it")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := c.Warm(ctx); err == nil {
		t.Error("the caller's context is the one bound the warm-up honours")
	}
}

package neutral

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	events "github.com/mercadoalex/titanops/shared/titanops-events"
)

func goodEvent() events.Event {
	return events.Event{
		SchemaVersion: events.SchemaVersion,
		ID:            "0190a0a0-0000-7000-8000-000000000001",
		Time:          time.Now().UTC(),
		Type:          "earthworm.heartbeat.gap",
		Severity:      events.SeverityMedium,
		Source:        events.Source{Module: "earthworm"},
		TrustLevel:    events.TrustUnauthenticated,
		Subject:       events.Subject{Node: "node-1"},
		Evidence:      []events.Evidence{{Kind: "heartbeat_gap", Attributes: map[string]string{"gap_seconds": "12.000"}}},
	}
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConfigDefaultIsDisabled(t *testing.T) {
	cfg, err := ConfigFromEnv(env(nil))
	if err != nil || cfg.Mode != ModeDisabled {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	em, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := em.(Nop); !ok {
		t.Fatalf("default emitter is %T, want Nop", em)
	}
}

func TestConfigUnknownModeFailsClosed(t *testing.T) {
	for _, m := range []string{"on", "HTTP", "true", "dry-run", "disable"} {
		if _, err := ConfigFromEnv(env(map[string]string{EnvMode: m})); err == nil {
			t.Errorf("mode %q accepted", m)
		}
	}
}

func TestDisabledStartsNoGoroutine(t *testing.T) {
	before := goroutines()
	cfg, _ := ConfigFromEnv(env(nil))
	for i := 0; i < 5; i++ {
		em, _ := New(cfg, nil)
		_ = em.Emit(context.Background(), goodEvent())
	}
	if after := goroutines(); after > before {
		t.Fatalf("goroutines grew %d -> %d", before, after)
	}
}

func TestGuardRefusesTrustInternal(t *testing.T) {
	e := goodEvent()
	e.TrustLevel = events.TrustInternal
	if Guard(e) == nil {
		t.Fatal("trust internal accepted")
	}
	e.TrustLevel = events.TrustChannelAuthenticated
	if Guard(e) == nil {
		t.Fatal("channel_authenticated accepted")
	}
	if err := Guard(goodEvent()); err != nil {
		t.Fatal(err)
	}
}

func TestGuardRunsEventsCheck(t *testing.T) {
	e := goodEvent()
	e.Type = "BAD TYPE"
	if Guard(e) == nil {
		t.Fatal("invalid event passed the guard")
	}
	e = goodEvent()
	e.Evidence[0].Attributes["api_token"] = "x"
	if Guard(e) == nil {
		t.Fatal("secret-looking key passed the guard")
	}
}

type recorder struct {
	mu sync.Mutex
	es []events.Event
}

func (r *recorder) Emit(_ context.Context, e events.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.es = append(r.es, e)
	return nil
}

func TestAsyncNeverEmitsInvalidOrInternal(t *testing.T) {
	r := &recorder{}
	a := NewAsync(r, 4, nil)
	bad := goodEvent()
	bad.Type = "x"
	internal := goodEvent()
	internal.TrustLevel = events.TrustInternal
	if a.Submit(bad) || a.Submit(internal) {
		t.Fatal("rejected event was queued")
	}
	if !a.Submit(goodEvent()) {
		t.Fatal("good event not queued")
	}
	a.Close()
	if len(r.es) != 1 {
		t.Fatalf("emitter saw %d events, want 1", len(r.es))
	}
	if st := a.Stats(); st.Rejected != 2 || st.Sent != 1 {
		t.Fatalf("stats %+v", st)
	}
	for _, e := range r.es {
		if e.TrustLevel == events.TrustInternal {
			t.Fatal("internal trust reached the emitter")
		}
	}
}

type blocker struct{ release chan struct{} }

func (b blocker) Emit(context.Context, events.Event) error { <-b.release; return nil }

func TestAsyncDropsOnOverflowWithoutBlocking(t *testing.T) {
	b := blocker{release: make(chan struct{})}
	a := NewAsync(b, 2, nil)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 50; i++ {
			a.Submit(goodEvent())
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Submit blocked")
	}
	if a.Stats().Dropped == 0 {
		t.Fatal("no drop counted")
	}
	close(b.release)
	a.Close()
	if a.Submit(goodEvent()) {
		t.Fatal("submit after close succeeded")
	}
}

type failing struct{}

func (failing) Emit(context.Context, events.Event) error { return http.ErrHandlerTimeout }

func TestAsyncCountsFailuresAndLogsNoPayload(t *testing.T) {
	var logs []string
	var mu sync.Mutex
	a := NewAsync(failing{}, 2, func(f string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		logs = append(logs, f)
	})
	e := goodEvent()
	e.Subject.Node = "very-private-node"
	a.Submit(e)
	a.Close()
	if a.Stats().Failed != 1 {
		t.Fatalf("stats %+v", a.Stats())
	}
	for _, l := range logs {
		if strings.Contains(l, "very-private-node") {
			t.Fatal("payload logged")
		}
	}
}

func TestLogEmitterWritesOneLine(t *testing.T) {
	var buf bytes.Buffer
	if err := NewLog(&buf).Emit(context.Background(), goodEvent()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") || !strings.Contains(out, `"specversion":"1.0"`) {
		t.Fatalf("unexpected output %q", out)
	}
	if _, err := events.ParseCloudEvent([]byte(strings.TrimSpace(out))); err != nil {
		t.Fatal(err)
	}
}

func TestLogEmitterRefusesInternal(t *testing.T) {
	var buf bytes.Buffer
	e := goodEvent()
	e.TrustLevel = events.TrustInternal
	if NewLog(&buf).Emit(context.Background(), e) == nil || buf.Len() != 0 {
		t.Fatal("internal event written")
	}
}

func writeToken(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const testToken = "unit-test-bearer-value"

func newTestServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *int32) {
	t.Helper()
	var n int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		h(w, r)
	}))
	t.Cleanup(s.Close)
	return s, &n
}

func TestHTTPSendsBearerAndCloudEvent(t *testing.T) {
	var gotAuth, gotCT string
	var body []byte
	s, n := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotCT = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(r.Body)
		body = buf.Bytes()
		w.WriteHeader(http.StatusAccepted)
	})
	h, err := NewHTTP(s.URL, writeToken(t, "  "+testToken+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Emit(context.Background(), goodEvent()); err != nil {
		t.Fatal(err)
	}
	if *n != 1 || gotAuth != "Bearer "+testToken || gotCT != "application/cloudevents+json" {
		t.Fatalf("n=%d auth=%q ct=%q", *n, gotAuth, gotCT)
	}
	if _, err := events.ParseCloudEvent(body); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPTokenReadAtSendTime(t *testing.T) {
	var got string
	s, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") })
	p := writeToken(t, "first-token-value-1")
	h, _ := NewHTTP(s.URL, p)
	_ = os.WriteFile(p, []byte("second-token-value-2"), 0o600)
	if err := h.Emit(context.Background(), goodEvent()); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer second-token-value-2" {
		t.Fatalf("auth %q", got)
	}
}

func TestHTTPNoTokenNoRequest(t *testing.T) {
	s, n := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {})
	dir := t.TempDir()
	cases := map[string]string{
		"missing":    filepath.Join(dir, "nope"),
		"empty":      writeToken(t, ""),
		"blank":      writeToken(t, " \n\t "),
		"control":    writeToken(t, "abc\x01def-ghi-jkl-mno"),
		"inner-line": writeToken(t, "abc\ndef"),
		"oversize":   writeToken(t, strings.Repeat("a", MaxTokenBytes+1)),
	}
	for name, p := range cases {
		h, err := NewHTTP(s.URL, p)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Emit(context.Background(), goodEvent()); err == nil {
			t.Errorf("%s: emit succeeded", name)
		}
	}
	if *n != 0 {
		t.Fatalf("%d requests were made without a valid token", *n)
	}
	if _, err := NewHTTP(s.URL, ""); err == nil {
		t.Fatal("empty token file path accepted")
	}
}

func TestHTTPURLRules(t *testing.T) {
	tok := writeToken(t, testToken)
	ok := []string{"https://example.com/ingest", "http://127.0.0.1:9/x", "http://localhost/x", "http://[::1]:8/x"}
	bad := []string{"", "http://example.com/x", "http://10.0.0.1/x", "ftp://localhost/x", "https://user:pw@example.com/", "https:///x", "example.com", "http://localhost.evil.com/"}
	for _, u := range ok {
		if _, err := NewHTTP(u, tok); err != nil {
			t.Errorf("%q refused: %v", u, err)
		}
	}
	for _, u := range bad {
		if _, err := NewHTTP(u, tok); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestHTTPRedirectNotFollowed(t *testing.T) {
	target, tn := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {})
	s, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	})
	h, _ := NewHTTP(s.URL, writeToken(t, testToken))
	if err := h.Emit(context.Background(), goodEvent()); err == nil {
		t.Fatal("redirect treated as success")
	}
	if *tn != 0 {
		t.Fatal("redirect was followed")
	}
}

func TestHTTPNon2xxIsErrorWithoutToken(t *testing.T) {
	s, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("echo " + r.Header.Get("Authorization")))
	})
	h, _ := NewHTTP(s.URL, writeToken(t, testToken))
	err := h.Emit(context.Background(), goodEvent())
	if err == nil || strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), s.URL) {
		t.Fatalf("err=%v", err)
	}
}

func TestHTTPConnectionErrorHasNoTokenOrURL(t *testing.T) {
	s, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {})
	u := s.URL
	s.Close()
	h, _ := NewHTTP(u, writeToken(t, testToken))
	err := h.Emit(context.Background(), goodEvent())
	if err == nil || strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), u) {
		t.Fatalf("err=%v", err)
	}
}

func TestHTTPRespectsContextTimeout(t *testing.T) {
	release := make(chan struct{})
	s, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	h, _ := NewHTTP(s.URL, writeToken(t, testToken))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := h.Emit(ctx, goodEvent()); err == nil {
		t.Fatal("slow server did not fail the emit")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("emit did not honour the deadline")
	}
}

func TestHTTPRefusesInvalidAndInternal(t *testing.T) {
	s, n := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {})
	h, _ := NewHTTP(s.URL, writeToken(t, testToken))
	e := goodEvent()
	e.TrustLevel = events.TrustInternal
	if h.Emit(context.Background(), e) == nil {
		t.Fatal("internal sent")
	}
	e = goodEvent()
	e.Evidence[0].Attributes["note"] = "password=hunter2hunter2"
	if h.Emit(context.Background(), e) == nil {
		t.Fatal("secret sent")
	}
	if *n != 0 {
		t.Fatal("request made")
	}
}

func TestDryRunFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ev.jsonl")
	em, err := New(Config{Mode: ModeDryRun, File: p}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := em.Emit(context.Background(), goodEvent()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), `"type":"io.titanops.event.v1"`) && !strings.Contains(string(b), "specversion") {
		t.Fatalf("file content %q", b)
	}
	if _, err := New(Config{Mode: ModeHTTP}, nil); err == nil {
		t.Fatal("http without url accepted")
	}
}

func TestCleanTextTruncatesOnRuneBoundary(t *testing.T) {
	in := strings.Repeat("é", 20) // 2 bytes each
	for max := 1; max < 30; max++ {
		out := CleanText(in, max)
		if len(out) > max {
			t.Fatalf("max=%d len=%d", max, len(out))
		}
		if !strings.HasPrefix(in, out) {
			t.Fatalf("max=%d not a prefix", max)
		}
		for _, r := range out {
			if r == '\uFFFD' {
				t.Fatalf("max=%d broken rune", max)
			}
		}
	}
}

func TestCleanTextStripsControlAndFormat(t *testing.T) {
	got := CleanText("a\x00b\u200bc\u202ed\n\te\x7f", 64)
	if got != "abcde" {
		t.Fatalf("got %q", got)
	}
	if CleanText("a\xffb", 8) != "ab" {
		t.Fatal("invalid utf8 kept")
	}
}

func TestIdentifierRules(t *testing.T) {
	if !ValidName("node-1.example") || ValidName("Node") || ValidName("a b") || ValidName("") || ValidName(strings.Repeat("a", 254)) {
		t.Fatal("ValidName")
	}
	if !ValidNamespace("kube-system") || ValidNamespace("a.b") || ValidNamespace(strings.Repeat("a", 64)) {
		t.Fatal("ValidNamespace")
	}
	if !ValidKind("Pod") || ValidKind("1Pod") || ValidKind("a-b") {
		t.Fatal("ValidKind")
	}
}

func goroutines() int { return runtimeNumGoroutine() }

func TestDryRunFileClosedByAsyncClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.jsonl")
	em, err := New(Config{Mode: ModeDryRun, File: path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	l, ok := em.(*Log)
	if !ok || l.closer == nil {
		t.Fatal("file-backed Log must own its file")
	}
	a := NewAsync(em, 4, nil)
	a.Close()
	if l.closer != nil {
		t.Fatal("Async.Close must close the dry-run file")
	}
	if err := l.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	tokIngest = "ingest-token-0123456789abcdef0123456789abcdef"
	tokRead   = "read-token-0123456789abcdef0123456789abcdef0"
)

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func testAuth(t *testing.T) *Authenticator {
	t.Helper()
	a, err := NewAuthenticator([]TokenEntry{
		{ID: "agent-1", Role: RoleIngest, SHA256: sha(tokIngest)},
		{ID: "dashboard", Role: RoleRead, SHA256: sha(tokRead)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// setupServer builds the real routes with fresh globals, like the running server.
func setupServer(t *testing.T, auth *Authenticator, cfgIn Config) *httptest.Server {
	t.Helper()
	oS, oH, oD, oDi, oC, oP, oR, oT := store, hub, detector, dispatcher, chainBuilder, predEngine, replayStore, topoMap
	store = NewMemoryStore()
	hub = NewHub()
	go hub.Run()
	detector = NewAnomalyDetector(store, 10, 40)
	dispatcher = NewAlertDispatcher("", hub.BroadcastAlert)
	chainBuilder = NewCausalChainBuilder(store, hub)
	predEngine = NewPredictionEngine(store, hub)
	replayStore = NewReplayStore(store, 24*time.Hour)
	topoMap = NewNetworkTopologyMap(5*time.Minute, hub)
	setWSOrigins(cfgIn.CORSOrigins)
	ts := httptest.NewServer(newHandler(auth, cfgIn))
	t.Cleanup(func() {
		ts.Close()
		store, hub, detector, dispatcher, chainBuilder, predEngine, replayStore, topoMap = oS, oH, oD, oDi, oC, oP, oR, oT
		setWSOrigins(nil)
	})
	return ts
}

func do(t *testing.T, method, url, token string, body []byte) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

const hbJSON = `{"node_name":"n1","namespace":"default","timestamp":"2026-12-08T10:00:00Z","status":"Ready"}`

func TestEveryDataRouteRequiresTheRightRole(t *testing.T) {
	ts := setupServer(t, testAuth(t), Config{})
	type route struct{ method, path, role string }
	routes := []route{
		{"POST", "/api/heartbeat", "ingest"},
		{"POST", "/api/ebpf/events", "ingest"},
		{"GET", "/api/heartbeats", "read"},
		{"GET", "/api/network/topology", "read"},
		{"GET", "/api/replay?node=n1&from=2026-12-08T00:00:00Z&to=2026-12-09T00:00:00Z", "read"},
		{"GET", "/api/predictions/accuracy", "read"},
	}
	for _, r := range routes {
		body := []byte(hbJSON)
		if r.path == "/api/ebpf/events" {
			body = []byte("[]")
		}
		right, wrong := tokIngest, tokRead
		if r.role == "read" {
			right, wrong = tokRead, tokIngest
		}
		if got := do(t, r.method, ts.URL+r.path, "", body).StatusCode; got != http.StatusUnauthorized {
			t.Errorf("%s %s without a token: %d, want 401", r.method, r.path, got)
		}
		if got := do(t, r.method, ts.URL+r.path, "not-a-token", body).StatusCode; got != http.StatusUnauthorized {
			t.Errorf("%s %s with a bad token: %d, want 401", r.method, r.path, got)
		}
		if got := do(t, r.method, ts.URL+r.path, wrong, body).StatusCode; got != http.StatusForbidden {
			t.Errorf("%s %s with the other role's token: %d, want 403", r.method, r.path, got)
		}
		if got := do(t, r.method, ts.URL+r.path, right, body).StatusCode; got == http.StatusUnauthorized || got == http.StatusForbidden {
			t.Errorf("%s %s with the right token: %d, want it to pass authentication", r.method, r.path, got)
		}
	}
}

func TestHealthzIsOpenAndRevealsNothing(t *testing.T) {
	ts := setupServer(t, testAuth(t), Config{})
	resp := do(t, "GET", ts.URL+"/healthz", "", nil)
	var b bytes.Buffer
	b.ReadFrom(resp.Body)
	if resp.StatusCode != 200 || b.String() != "ok" {
		t.Errorf("healthz: %d %q", resp.StatusCode, b.String())
	}
}

func TestInjectedHeartbeatDoesNotReachTheStoreWithoutAToken(t *testing.T) {
	ts := setupServer(t, testAuth(t), Config{})
	do(t, "POST", ts.URL+"/api/heartbeat", "", []byte(hbJSON))
	do(t, "POST", ts.URL+"/api/heartbeat", tokRead, []byte(hbJSON))
	hbs, _ := store.GetByTimeRange(nil2ctx(), time.Time{}, time.Now().Add(24*time.Hour))
	if len(hbs) != 0 {
		t.Fatalf("an unauthenticated or wrong-role write reached the store: %d", len(hbs))
	}
	if got := do(t, "POST", ts.URL+"/api/heartbeat", tokIngest, []byte(hbJSON)).StatusCode; got != http.StatusCreated {
		t.Fatalf("an ingest token should be accepted: %d", got)
	}
	hbs, _ = store.GetByTimeRange(nil2ctx(), time.Time{}, time.Now().Add(24*time.Hour))
	if len(hbs) != 1 {
		t.Fatalf("want 1 stored heartbeat, got %d", len(hbs))
	}
}

func TestAuthFailuresAreLoggedWithoutTheToken(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	ts := setupServer(t, testAuth(t), Config{})
	do(t, "GET", ts.URL+"/api/heartbeats", "super-secret-wrong-token", nil)
	out := buf.String()
	if !strings.Contains(out, "auth failure") || !strings.Contains(out, "reason=bad-token") {
		t.Errorf("failure not logged: %q", out)
	}
	if strings.Contains(out, "super-secret-wrong-token") {
		t.Error("the token leaked into the log")
	}
}

func TestRepeatedFailuresAreRateLimited(t *testing.T) {
	ts := setupServer(t, testAuth(t), Config{})
	var last int
	for i := 0; i < 25; i++ {
		last = do(t, "GET", ts.URL+"/api/heartbeats", "wrong", nil).StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("after many failures want 429, got %d", last)
	}
	// A valid credential is never locked out by failures from the same address (many clients share an
	// ingress address).
	if got := do(t, "GET", ts.URL+"/api/heartbeats", tokRead, nil).StatusCode; got != http.StatusOK {
		t.Errorf("a valid token must still work after failures from the same address, got %d", got)
	}
}

func TestFailureLimiterWindowAndBound(t *testing.T) {
	l := newFailureLimiter(3, time.Minute)
	now := time.Now()
	for i := 0; i < 3; i++ {
		l.fail("1.2.3.4", now)
	}
	if l.allow("1.2.3.4", now) {
		t.Error("should block after 3 failures")
	}
	if !l.allow("1.2.3.4", now.Add(61*time.Second)) {
		t.Error("the window should expire")
	}
	for i := 0; i < maxTrackedClients+5; i++ {
		l.fail(fmt.Sprintf("10.0.%d.%d", i/250, i%250), now)
	}
	if len(l.hits) > maxTrackedClients {
		t.Errorf("the table must stay bounded, got %d", len(l.hits))
	}
}

func TestConfigErrors(t *testing.T) {
	good := sha(tokIngest)
	cases := map[string][]TokenEntry{
		"empty":        {},
		"bad id":       {{ID: "bad id!", Role: RoleRead, SHA256: good}},
		"duplicate id": {{ID: "a", Role: RoleRead, SHA256: good}, {ID: "a", Role: RoleIngest, SHA256: good}},
		"bad role":     {{ID: "a", Role: "admin", SHA256: good}},
		"bad hash":     {{ID: "a", Role: RoleRead, SHA256: "xyz"}},
		"upper hash":   {{ID: "a", Role: RoleRead, SHA256: strings.ToUpper(good)}},
	}
	for name, e := range cases {
		if _, err := NewAuthenticator(e); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	noFile := func(string) ([]byte, error) { return nil, os.ErrNotExist }
	if _, err := AuthenticatorFromEnv(env(nil), noFile); err == nil {
		t.Error("with nothing configured the server must refuse to start")
	}
	a, err := AuthenticatorFromEnv(env(map[string]string{EnvAuth: "Disabled"}), noFile)
	if err != nil || !a.IsDisabled() {
		t.Errorf("explicit disable: %v %v", a, err)
	}
	j, _ := json.Marshal([]TokenEntry{{ID: "a", Role: RoleRead, SHA256: sha(tokRead)}})
	a, err = AuthenticatorFromEnv(env(map[string]string{EnvTokens: string(j)}), noFile)
	if err != nil || a.Count() != 1 {
		t.Errorf("inline tokens: %v %v", a, err)
	}
	a, err = AuthenticatorFromEnv(env(map[string]string{EnvTokensFile: "/x"}), func(string) ([]byte, error) { return j, nil })
	if err != nil || a.Count() != 1 {
		t.Errorf("tokens file: %v %v", a, err)
	}
	if _, err := AuthenticatorFromEnv(env(map[string]string{EnvTokensFile: "/x"}), noFile); err == nil {
		t.Error("an unreadable file is an error, not an open server")
	}
	if _, err := AuthenticatorFromEnv(env(map[string]string{EnvTokens: "{not json"}), noFile); err == nil {
		t.Error("bad JSON is an error")
	}
}

func TestDisabledOnlyOnLoopback(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080"} {
		if err := AllowDisabledFor(ok); err != nil {
			t.Errorf("%s should be allowed: %v", ok, err)
		}
	}
	for _, bad := range []string{":8080", "0.0.0.0:8080", "10.0.0.5:8080", "example.com:8080", "garbage"} {
		if err := AllowDisabledFor(bad); err == nil {
			t.Errorf("%s must be refused", bad)
		}
	}
	if got := listenAddr(Config{Port: 8080}); got != ":8080" {
		t.Errorf("default listen address %q", got)
	}
	if got := listenAddr(Config{Port: 9, BindAddr: "127.0.0.1"}); got != "127.0.0.1:9" {
		t.Errorf("bound listen address %q", got)
	}
}

// --- limits ---

func TestIngestLimits(t *testing.T) {
	ts := setupServer(t, testAuth(t), Config{})

	big := bytes.Repeat([]byte("a"), maxEventsBodyBytes+10)
	if got := do(t, "POST", ts.URL+"/api/ebpf/events", tokIngest, big).StatusCode; got != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized events body: %d, want 413", got)
	}
	var batch []EnrichedEvent
	for i := 0; i < maxEventsPerBatch+1; i++ {
		batch = append(batch, EnrichedEvent{NodeName: "n1", EventType: "network_audit"})
	}
	b, _ := json.Marshal(batch)
	if got := do(t, "POST", ts.URL+"/api/ebpf/events", tokIngest, b).StatusCode; got != http.StatusRequestEntityTooLarge {
		t.Errorf("too many events: %d, want 413", got)
	}
	if got := do(t, "POST", ts.URL+"/api/ebpf/events", tokIngest, []byte("{broken")).StatusCode; got != http.StatusBadRequest {
		t.Errorf("invalid JSON: %d, want 400", got)
	}
	// A single event object, not an array, is accepted (this used to be broken).
	single, _ := json.Marshal(EnrichedEvent{NodeName: "n1", EventType: "process_exec"})
	if got := do(t, "POST", ts.URL+"/api/ebpf/events", tokIngest, single).StatusCode; got != http.StatusCreated {
		t.Errorf("single event: %d, want 201", got)
	}
	okBatch, _ := json.Marshal(batch[:maxEventsPerBatch])
	if got := do(t, "POST", ts.URL+"/api/ebpf/events", tokIngest, okBatch).StatusCode; got != http.StatusCreated {
		t.Errorf("a full batch: %d, want 201", got)
	}
	bigHB := bytes.Repeat([]byte("a"), maxHeartbeatBodyBytes+10)
	if got := do(t, "POST", ts.URL+"/api/heartbeat", tokIngest, bigHB).StatusCode; got != http.StatusBadRequest {
		t.Errorf("oversized heartbeat: %d, want 400", got)
	}
}

// --- CORS ---

func TestCORSOnlyForConfiguredOrigins(t *testing.T) {
	h := setCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), []string{"https://ui.example"})
	get := func(origin, method string) http.Header {
		req := httptest.NewRequest(method, "/api/x", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Header()
	}
	if got := get("https://ui.example", "GET").Get("Access-Control-Allow-Origin"); got != "https://ui.example" {
		t.Errorf("allowed origin: %q", got)
	}
	if got := get("https://evil.example", "GET").Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("an origin that is not configured must get no CORS header, got %q", got)
	}
	if got := get("", "GET").Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("no Origin, no header, got %q", got)
	}
	if !strings.Contains(get("https://ui.example", "OPTIONS").Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Error("preflight must allow the Authorization header")
	}
	none := setCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Origin", "https://x")
	none.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Error("with no origins configured there must be no CORS headers")
	}
	all := setCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), []string{"*"})
	rec = httptest.NewRecorder()
	all.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("an explicit * must still work")
	}
}

// --- WebSocket ---

func wsURL(ts *httptest.Server) string {
	return "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/heartbeats"
}

func TestWebSocketAuth(t *testing.T) {
	ts := setupServer(t, testAuth(t), Config{})
	if _, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), nil); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("no token: want a 401 refusal, got err=%v resp=%v", err, resp)
	}
	d := websocket.Dialer{Subprotocols: []string{"earthworm.v1", "bearer." + tokIngest}}
	if _, resp, err := d.Dial(wsURL(ts), nil); err == nil || resp == nil || resp.StatusCode != 403 {
		t.Fatalf("an ingest token must not read: want 403, got err=%v resp=%v", err, resp)
	}
	d = websocket.Dialer{Subprotocols: []string{"earthworm.v1", "bearer." + tokRead}}
	conn, resp, err := d.Dial(wsURL(ts), nil)
	if err != nil {
		t.Fatalf("a read token should connect: %v", err)
	}
	defer conn.Close()
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "earthworm.v1" {
		t.Errorf("only the protocol name may be echoed, got %q", got)
	}
	hdr := http.Header{"Authorization": {"Bearer " + tokRead}}
	c2, _, err := websocket.DefaultDialer.Dial(wsURL(ts), hdr)
	if err != nil {
		t.Fatalf("an Authorization header should work for non-browser clients: %v", err)
	}
	c2.Close()
}

func TestWebSocketOriginCheck(t *testing.T) {
	ts := setupServer(t, testAuth(t), Config{CORSOrigins: []string{"https://ui.example"}})
	d := websocket.Dialer{Subprotocols: []string{"earthworm.v1", "bearer." + tokRead}}
	dial := func(origin string) error {
		h := http.Header{}
		if origin != "" {
			h.Set("Origin", origin)
		}
		c, _, err := d.Dial(wsURL(ts), h)
		if err == nil {
			c.Close()
		}
		return err
	}
	if err := dial("https://ui.example"); err != nil {
		t.Errorf("configured origin refused: %v", err)
	}
	if err := dial("https://evil.example"); err == nil {
		t.Error("an unconfigured origin must be refused")
	}
	if err := dial(""); err != nil {
		t.Errorf("a client with no Origin (not a browser) should be accepted: %v", err)
	}
	if err := dial(ts.URL); err != nil {
		t.Errorf("the server's own origin should be accepted: %v", err)
	}
}

func nil2ctx() context.Context { return context.Background() }

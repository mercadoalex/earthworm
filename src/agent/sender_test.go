package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLoadToken(t *testing.T) {
	if tok, err := loadToken(""); tok != "" || err != nil {
		t.Errorf("no path means no token: %q %v", tok, err)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "tok")
	os.WriteFile(p, []byte("  abc123\n"), 0o600)
	if tok, err := loadToken(p); tok != "abc123" || err != nil {
		t.Errorf("token should be trimmed: %q %v", tok, err)
	}
	os.WriteFile(p, []byte(" \n"), 0o600)
	if _, err := loadToken(p); err == nil {
		t.Error("an empty token file must be an error")
	}
	if _, err := loadToken(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing token file must be an error")
	}
}

func TestSendBatchCarriesTheTokenAndPath(t *testing.T) {
	var gotAuth, gotPath, gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath, gotCT = r.Header.Get("Authorization"), r.URL.Path, r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	sendBatch(newSendClient(), srv.URL, "tok-1", []EnrichedEvent{{NodeName: "n1"}})
	if gotAuth != "Bearer tok-1" || gotPath != "/api/ebpf/events" || gotCT != "application/json" {
		t.Errorf("auth=%q path=%q ct=%q", gotAuth, gotPath, gotCT)
	}
	sendBatch(newSendClient(), srv.URL, "", []EnrichedEvent{{NodeName: "n1"}})
	if gotAuth != "" {
		t.Errorf("with no token there must be no Authorization header, got %q", gotAuth)
	}
}

func TestRedirectDoesNotCarryTheToken(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	sendBatch(newSendClient(), srv.URL, "secret-token", []EnrichedEvent{{NodeName: "n1"}})
	if hits.Load() != 0 {
		t.Error("the redirect target was contacted; redirects must not be followed")
	}
}

func TestClearTextWarning(t *testing.T) {
	cases := []struct {
		url, token string
		warn       bool
	}{
		{"http://earthworm-server.earthworm-system.svc:8080", "t", true},
		{"http://10.0.0.5:8080", "t", true},
		{"http://localhost:8080", "t", false},
		{"http://127.0.0.1:8080", "t", false},
		{"https://earthworm.example", "t", false},
		{"http://earthworm-server:8080", "", false},
	}
	for _, c := range cases {
		got := clearTextWarning(c.url, c.token)
		if (got != "") != c.warn {
			t.Errorf("%s token=%q: warning=%q, want warn=%v", c.url, c.token, got, c.warn)
		}
		if strings.Contains(got, c.token) && c.token != "" && c.token != "t" {
			t.Error("the warning must not contain the token")
		}
	}
}

func TestEnvOr(t *testing.T) {
	t.Setenv("EW_TEST_X", "")
	if envOr("EW_TEST_X", "d") != "d" {
		t.Error("default")
	}
	t.Setenv("EW_TEST_X", "v")
	if envOr("EW_TEST_X", "d") != "v" {
		t.Error("env value")
	}
}

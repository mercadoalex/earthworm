package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Role is what a credential may do. The two roles never overlap: a token that may send data
// cannot read it back, and a token that reads cannot inject.
type Role string

const (
	// RoleIngest lets an agent send heartbeats and kernel events.
	RoleIngest Role = "ingest"
	// RoleRead lets a person or the dashboard read data and open the WebSocket.
	RoleRead Role = "read"
)

// Environment variables read by AuthenticatorFromEnv.
const (
	// EnvTokensFile is the path of a JSON file with the token entries. Prefer it: mount it from a Secret.
	EnvTokensFile = "EARTHWORM_TOKENS_FILE"
	// EnvTokens holds the token entries as JSON. Use only when a file is impractical.
	EnvTokens = "EARTHWORM_TOKENS"
	// EnvAuth set to "disabled" turns authentication off. It is accepted only when the server listens
	// on a loopback address (see AllowDisabledFor).
	EnvAuth = "EARTHWORM_AUTH"
)

// TokenEntry is one credential. Only the SHA-256 of the token is stored, so a leaked configuration
// file does not reveal a usable token. Create one with:
//
//	TOKEN=$(python3 -c 'import secrets; print(secrets.token_hex(32))')
//	printf %s "$TOKEN" | sha256sum
type TokenEntry struct {
	ID     string `json:"id"`
	Role   Role   `json:"role"`
	SHA256 string `json:"sha256"`
}

var (
	idRe     = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,64}$`)
	sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type credential struct {
	id   string
	role Role
	hash [sha256.Size]byte
}

// Authenticator checks bearer tokens against the configured credentials.
type Authenticator struct {
	creds    []credential
	disabled bool
	limiter  *failureLimiter
	now      func() time.Time
}

// NewAuthenticator builds an Authenticator from token entries. It rejects invalid entries, duplicate
// ids and an empty list.
func NewAuthenticator(entries []TokenEntry) (*Authenticator, error) {
	if len(entries) == 0 {
		return nil, errors.New("no tokens configured")
	}
	a := &Authenticator{limiter: newFailureLimiter(20, time.Minute), now: time.Now}
	seen := map[string]bool{}
	for i, e := range entries {
		if !idRe.MatchString(e.ID) {
			return nil, fmt.Errorf("token entry %d: id must match %s", i, idRe)
		}
		if seen[e.ID] {
			return nil, fmt.Errorf("token entry %d: duplicate id %q", i, e.ID)
		}
		seen[e.ID] = true
		if e.Role != RoleIngest && e.Role != RoleRead {
			return nil, fmt.Errorf("token entry %q: role must be %q or %q", e.ID, RoleIngest, RoleRead)
		}
		if !sha256Re.MatchString(e.SHA256) {
			return nil, fmt.Errorf("token entry %q: sha256 must be 64 lowercase hex characters", e.ID)
		}
		raw, _ := hex.DecodeString(e.SHA256)
		var h [sha256.Size]byte
		copy(h[:], raw)
		a.creds = append(a.creds, credential{id: e.ID, role: e.Role, hash: h})
	}
	return a, nil
}

// DisabledAuthenticator accepts every request. Use it only for local development.
func DisabledAuthenticator() *Authenticator { return &Authenticator{disabled: true, now: time.Now} }

// IsDisabled reports whether authentication is turned off.
func (a *Authenticator) IsDisabled() bool { return a != nil && a.disabled }

// Count returns the number of configured credentials.
func (a *Authenticator) Count() int {
	if a == nil {
		return 0
	}
	return len(a.creds)
}

// AuthenticatorFromEnv reads the token configuration. It returns an error when authentication is
// neither configured nor explicitly disabled, so the server never starts open by accident.
func AuthenticatorFromEnv(getenv func(string) string, readFile func(string) ([]byte, error)) (*Authenticator, error) {
	if strings.EqualFold(strings.TrimSpace(getenv(EnvAuth)), "disabled") {
		return DisabledAuthenticator(), nil
	}
	var raw []byte
	switch {
	case getenv(EnvTokensFile) != "":
		b, err := readFile(getenv(EnvTokensFile))
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", EnvTokensFile, err)
		}
		raw = b
	case getenv(EnvTokens) != "":
		raw = []byte(getenv(EnvTokens))
	default:
		return nil, fmt.Errorf("authentication is not configured: set %s (preferred) or %s, or set %s=disabled for loopback development",
			EnvTokensFile, EnvTokens, EnvAuth)
	}
	var entries []TokenEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("parsing tokens: %w", err)
	}
	return NewAuthenticator(entries)
}

// AllowDisabledFor returns an error unless addr is a loopback listen address. Authentication may be
// disabled only when nothing outside the machine can reach the server.
func AllowDisabledFor(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("cannot parse listen address %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("%s=disabled is only allowed on a loopback address such as 127.0.0.1:8080; the listen address is %q", EnvAuth, addr)
}

const wsTokenPrefix = "bearer."

// tokenFrom returns the bearer token of a request. Browsers cannot set headers on a WebSocket, so a
// WebSocket upgrade may carry it as a subprotocol "bearer.<token>". The subprotocol is never echoed
// back and never appears in a URL.
func tokenFrom(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		const prefix = "Bearer "
		if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
			return strings.TrimSpace(h[len(prefix):])
		}
		return ""
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		for _, line := range r.Header.Values("Sec-WebSocket-Protocol") {
			for _, p := range strings.Split(line, ",") {
				p = strings.TrimSpace(p)
				if strings.HasPrefix(p, wsTokenPrefix) && len(p) > len(wsTokenPrefix) {
					return p[len(wsTokenPrefix):]
				}
			}
		}
	}
	return ""
}

// lookup returns the credential for token, comparing against every credential so timing does not
// reveal which one matched.
func (a *Authenticator) lookup(token string) (credential, bool) {
	sum := sha256.Sum256([]byte(token))
	var match credential
	found := false
	for i := range a.creds {
		if subtle.ConstantTimeCompare(sum[:], a.creds[i].hash[:]) == 1 {
			match, found = a.creds[i], true
		}
	}
	return match, found
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// Require wraps next so it runs only for a caller holding a credential of the given role.
// No or invalid token: 401. A valid token of the other role: 403. Failures are logged without the
// token, and an address that fails too often is answered with 429. Valid credentials are never throttled.
func (a *Authenticator) Require(role Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		if a == nil {
			writeJSONError(w, "authentication is not configured", http.StatusServiceUnavailable)
			return
		}
		if a.disabled {
			next.ServeHTTP(w, r)
			return
		}
		ip := clientIP(r)
		token := tokenFrom(r)
		var c credential
		ok := false
		if token != "" {
			c, ok = a.lookup(token)
		}
		if !ok {
			// Only bad attempts are throttled. A valid credential is never locked out by someone else's
			// failures, which matters behind an ingress where many clients share one source address.
			if !a.limiter.allow(ip, a.now()) {
				w.Header().Set("Retry-After", "60")
				writeJSONError(w, "too many failed attempts", http.StatusTooManyRequests)
				return
			}
			a.limiter.fail(ip, a.now())
			reason := "bad-token"
			if token == "" {
				reason = "no-token"
			}
			log.Printf("auth failure: remote=%s method=%s path=%s reason=%s", ip, r.Method, r.URL.Path, reason)
			w.Header().Set("WWW-Authenticate", `Bearer realm="earthworm"`)
			writeJSONError(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if c.role != role {
			log.Printf("auth failure: remote=%s method=%s path=%s id=%s reason=wrong-role have=%s need=%s", ip, r.Method, r.URL.Path, c.id, c.role, role)
			writeJSONError(w, "forbidden: this credential cannot use this endpoint", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// setSecurityHeaders applies headers appropriate for an API that returns operational data.
func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
}

// failureLimiter counts failed attempts per client address in a sliding window. The table is bounded.
type failureLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   map[string][]time.Time
}

const maxTrackedClients = 10000

func newFailureLimiter(max int, window time.Duration) *failureLimiter {
	return &failureLimiter{max: max, window: window, hits: map[string][]time.Time{}}
}

func (l *failureLimiter) prune(ip string, now time.Time) []time.Time {
	cutoff := now.Add(-l.window)
	hs := l.hits[ip]
	i := 0
	for i < len(hs) && !hs[i].After(cutoff) {
		i++
	}
	hs = hs[i:]
	if len(hs) == 0 {
		delete(l.hits, ip)
		return nil
	}
	l.hits[ip] = hs
	return hs
}

func (l *failureLimiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.prune(ip, now)) < l.max
}

func (l *failureLimiter) fail(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hits) >= maxTrackedClients {
		l.hits = map[string][]time.Time{} // bounded memory: forget old clients rather than grow
	}
	l.prune(ip, now)
	l.hits[ip] = append(l.hits[ip], now)
}

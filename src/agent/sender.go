package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// loadToken reads the ingest token from a file. An empty path means no token. A file that exists but
// is empty is an error, so a misconfigured agent fails loudly instead of sending unauthenticated.
func loadToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", path, err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return tok, nil
}

// clearTextWarning returns a message when a token would travel over plain HTTP to a non-loopback
// host. In-cluster traffic is often plain HTTP until mutual TLS lands (docs/adr/0004 in TitanOps), so
// this warns instead of refusing.
func clearTextWarning(serverURL, token string) string {
	if token == "" {
		return ""
	}
	u, err := url.Parse(serverURL)
	if err != nil || u.Scheme != "http" {
		return ""
	}
	host := u.Hostname()
	if host == "localhost" {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return ""
	}
	return fmt.Sprintf("the ingest token is sent over plain HTTP to %s; use TLS or a network that cannot be observed", host)
}

// newSendClient returns the HTTP client for the server. It never follows redirects, so a redirect
// cannot carry the token to another address.
func newSendClient() *http.Client {
	return &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// newEventsRequest builds the POST for a batch of events, with the ingest token when there is one.
func newEventsRequest(serverURL, token string, body []byte) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/ebpf/events", serverURL), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, nil
}

// sendBatch sends a batch of events to the server via HTTP POST.
func sendBatch(client *http.Client, serverURL, token string, events []EnrichedEvent) {
	data, err := json.Marshal(events)
	if err != nil {
		log.Printf("Failed to marshal events: %v", err)
		return
	}
	req, err := newEventsRequest(serverURL, token, data)
	if err != nil {
		log.Printf("Failed to build request: %v", err)
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("Failed to send events to server: %v", err)
		return
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		log.Printf("Server refused the events (status %d): check the ingest token", resp.StatusCode)
	case resp.StatusCode >= 400:
		log.Printf("Server rejected events (status %d)", resp.StatusCode)
	}
}

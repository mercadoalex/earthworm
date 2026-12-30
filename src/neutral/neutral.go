// Package neutral emits Earthworm findings as neutral titanops events
// (github.com/mercadoalex/titanops/shared/titanops-events v0.2.0).
//
// The package is safe by default. With no TITANOPS_EVENTS_* variable set the mode is
// "disabled", the emitter is Nop, no goroutine is started and no network call is made.
// Every event is checked with events.Check before it leaves, trust_level internal is
// refused, and a failure to emit never blocks or fails the caller.
//
// In the dryrun and http modes events are unauthenticated (trust_level "unauthenticated").
// In the grpc mode the events are sent over the mTLS agent channel with no module name and
// no trust level claim: the core derives source.module and the trust level from the client
// certificate. The events still carry trust_level unauthenticated inside this process, and
// Guard keeps refusing anything else.
package neutral

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	events "github.com/mercadoalex/titanops/shared/titanops-events"
)

// Environment variables.
const (
	EnvMode      = "TITANOPS_EVENTS_MODE"
	EnvURL       = "TITANOPS_EVENTS_URL"
	EnvTokenFile = "TITANOPS_EVENTS_TOKEN_FILE"
	EnvFile      = "TITANOPS_EVENTS_FILE"
)

// Mode selects the emitter.
type Mode string

// The modes. ModeDisabled is the default.
const (
	ModeDisabled Mode = "disabled"
	ModeDryRun   Mode = "dryrun"
	ModeHTTP     Mode = "http"
)

// DrainTimeout is how long CloseTimeout waits for queued events by default (see
// Async.CloseTimeout). After it the in-flight send is cancelled and the backlog is dropped.
const DrainTimeout = 5 * time.Second

// Limits of the HTTP emitter.
const (
	RequestTimeout = 5 * time.Second
	MaxTokenBytes  = 4 * 1024
	maxRespBytes   = 4 * 1024
	// DefaultQueueSize bounds the number of events waiting to be sent.
	DefaultQueueSize = 64
)

// Emitter sends one event to a destination.
type Emitter interface {
	Emit(ctx context.Context, e events.Event) error
}

// Config is the emitter configuration read from the environment.
type Config struct {
	Mode      Mode
	URL       string
	TokenFile string
	File      string
	GRPC      GRPCConfig
}

// ConfigFromEnv reads the configuration. An unknown mode is an error (fail closed).
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{
		Mode:      Mode(strings.TrimSpace(getenv(EnvMode))),
		URL:       strings.TrimSpace(getenv(EnvURL)),
		TokenFile: strings.TrimSpace(getenv(EnvTokenFile)),
		File:      strings.TrimSpace(getenv(EnvFile)),
		GRPC: GRPCConfig{
			Address:    strings.TrimSpace(getenv(EnvGRPCAddress)),
			ServerName: strings.TrimSpace(getenv(EnvGRPCServerName)),
			CertFile:   strings.TrimSpace(getenv(EnvGRPCCertFile)),
			KeyFile:    strings.TrimSpace(getenv(EnvGRPCKeyFile)),
			CAFile:     strings.TrimSpace(getenv(EnvGRPCCAFile)),
		},
	}
	switch cfg.Mode {
	case "":
		cfg.Mode = ModeDisabled
	case ModeDisabled, ModeDryRun, ModeHTTP, ModeGRPC:
	default:
		return Config{}, fmt.Errorf("%s: unknown mode (want disabled, dryrun, http or grpc)", EnvMode)
	}
	return cfg, nil
}

// New builds the emitter for cfg. out is where dryrun writes when no file is set.
// For ModeDisabled it returns Nop, which holds no resources.
func New(cfg Config, out io.Writer) (Emitter, error) {
	switch cfg.Mode {
	case ModeDisabled, "":
		return Nop{}, nil
	case ModeDryRun:
		w := out
		if cfg.File != "" {
			f, err := os.OpenFile(cfg.File, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return nil, fmt.Errorf("%s: cannot open file: %w", EnvFile, errors.Unwrap(err))
			}
			l := NewLog(f)
			l.closer = f
			return l, nil
		}
		if w == nil {
			return nil, errors.New("dryrun needs an output writer")
		}
		return NewLog(w), nil
	case ModeHTTP:
		return NewHTTP(cfg.URL, cfg.TokenFile)
	case ModeGRPC:
		return NewGRPC(cfg.GRPC)
	}
	return nil, fmt.Errorf("%s: unknown mode", EnvMode)
}

// Guard is the last check before an event leaves the process. It runs events.Check
// and refuses trust levels other than unauthenticated, so the module can never claim
// "internal" or "channel_authenticated" (the core sets those).
func Guard(e events.Event) error { return GuardAt(e, events.Options{}) }

// GuardAt is Guard with explicit options (for example a fixed clock in tests).
func GuardAt(e events.Event, opts events.Options) error {
	if e.TrustLevel == events.TrustInternal {
		return errors.New("trust_level internal is refused")
	}
	if e.TrustLevel != events.TrustUnauthenticated {
		return errors.New("only trust_level unauthenticated may be emitted")
	}
	return events.Check(e, opts)
}

// Nop drops every event. It is the default.
type Nop struct{}

// Emit does nothing.
func (Nop) Emit(context.Context, events.Event) error { return nil }

// Log writes one CloudEvents JSON line per event to a writer. It makes no network call.
type Log struct {
	mu     sync.Mutex
	w      io.Writer
	closer io.Closer // set when the emitter opened the writer itself
}

// Close closes the output file when the emitter opened it. It is safe to call twice.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closer == nil {
		return nil
	}
	err := l.closer.Close()
	l.closer = nil
	return err
}

// NewLog returns a dry-run emitter.
func NewLog(w io.Writer) *Log { return &Log{w: w} }

// Emit writes the event as one line.
func (l *Log) Emit(_ context.Context, e events.Event) error {
	if err := Guard(e); err != nil {
		return err
	}
	b, err := events.MarshalCloudEvent(e)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err = l.w.Write(append(b, '\n'))
	return err
}

// HTTP posts events as structured CloudEvents JSON with a bearer token.
type HTTP struct {
	url       string
	tokenFile string
	client    *http.Client
}

// NewHTTP validates the URL (https, or http only for a loopback host) and returns the
// emitter. The token file is read at send time, so rotation works. Without a token file
// path the emitter is refused: it never sends unauthenticated.
func NewHTTP(rawURL, tokenFile string) (*HTTP, error) {
	if err := checkURL(rawURL); err != nil {
		return nil, err
	}
	if tokenFile == "" {
		return nil, fmt.Errorf("%s is required in http mode", EnvTokenFile)
	}
	return &HTTP{url: rawURL, tokenFile: tokenFile, client: newClient()}, nil
}

func newClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &http.Client{
		Timeout:   RequestTimeout,
		Transport: tr,
		// Never follow a redirect: the bearer token must go only to the configured URL.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func checkURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("%s is required in http mode", EnvURL)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("%s is not a valid URL", EnvURL)
	}
	if u.User != nil {
		return fmt.Errorf("%s must not contain credentials", EnvURL)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return fmt.Errorf("%s: http is allowed only for a loopback host", EnvURL)
		}
	default:
		return fmt.Errorf("%s: scheme must be https", EnvURL)
	}
	return nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// readToken reads and validates the bearer token.
func readToken(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("token file is not readable")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxTokenBytes+1))
	if err != nil {
		return "", errors.New("token file is not readable")
	}
	if len(b) > MaxTokenBytes {
		return "", errors.New("token file is larger than 4 KiB")
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("token file is empty")
	}
	for _, r := range tok {
		if unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return "", errors.New("token contains control or space characters")
		}
	}
	return tok, nil
}

// Emit sends the event. With no usable token nothing is sent.
func (h *HTTP) Emit(ctx context.Context, e events.Event) error {
	if err := Guard(e); err != nil {
		return err
	}
	tok, err := readToken(h.tokenFile)
	if err != nil {
		return err
	}
	body, err := events.MarshalCloudEvent(e)
	if err != nil {
		return err
	}
	if len(body) > events.MaxCloudEventBytes {
		return errors.New("event is larger than the allowed size")
	}
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(body))
	if err != nil {
		return errors.New("cannot build request")
	}
	req.Header.Set("Content-Type", "application/cloudevents+json")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := h.client.Do(req)
	if err != nil {
		// url.Error carries the URL; report only the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("send failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRespBytes))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}

// Async runs an Emitter behind a bounded queue so the caller never blocks.
type Async struct {
	inner   Emitter
	queue   chan events.Event
	logf    func(format string, args ...any)
	done    chan struct{}
	closing sync.Once
	mu      sync.RWMutex
	closed  bool

	releaseOnce sync.Once

	base    context.Context // parent of every send; cancelled when the drain deadline passes
	cancel  context.CancelFunc
	timeout time.Duration // deadline of one Emit

	dropped  atomic.Uint64 // queue full or closed
	rejected atomic.Uint64 // failed Guard
	failed   atomic.Uint64 // emitter returned an error
	sent     atomic.Uint64
}

// NewAsync starts the worker. size <= 0 uses DefaultQueueSize. logf may be nil.
func NewAsync(inner Emitter, size int, logf func(string, ...any)) *Async {
	if size <= 0 {
		size = DefaultQueueSize
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	a := &Async{inner: inner, queue: make(chan events.Event, size), logf: logf, done: make(chan struct{}), timeout: RequestTimeout + time.Second}
	// An emitter that retries (grpc) states its own per-event deadline.
	if t, ok := inner.(interface{ EventTimeout() time.Duration }); ok && t.EventTimeout() > 0 {
		a.timeout = t.EventTimeout()
	}
	a.base, a.cancel = context.WithCancel(context.Background())
	go a.run()
	return a
}

func (a *Async) run() {
	defer close(a.done)
	for e := range a.queue {
		if a.base.Err() != nil {
			// The drain deadline passed: drop the backlog without sending.
			a.dropped.Add(1)
			continue
		}
		ctx, cancel := context.WithTimeout(a.base, a.timeout)
		err := a.inner.Emit(ctx, e)
		cancel()
		if err != nil {
			a.failed.Add(1)
			a.logf("neutral event emit failed: %v", err)
			continue
		}
		a.sent.Add(1)
	}
}

// Submit checks the event and queues it. It never blocks. It returns false when the
// event was rejected or dropped.
func (a *Async) Submit(e events.Event) bool {
	if err := Guard(e); err != nil {
		a.rejected.Add(1)
		a.logf("neutral event rejected: %s", Describe(err))
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		a.dropped.Add(1)
		return false
	}
	select {
	case a.queue <- e:
		return true
	default:
		a.dropped.Add(1)
		return false
	}
}

// Close stops accepting events, drains the queue and waits for the worker, without a limit.
// Use CloseTimeout where shutdown must be bounded.
func (a *Async) Close() {
	a.stopAccepting()
	<-a.done
	a.release()
}

// CloseTimeout is Close with a bound: if the queue is not drained within d, the in-flight
// send is cancelled and the rest of the backlog is dropped and counted. The inner emitter is
// released after the worker has stopped.
func (a *Async) CloseTimeout(d time.Duration) {
	a.stopAccepting()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-a.done:
	case <-t.C:
		a.cancel()
		<-a.done
	}
	a.release()
}

func (a *Async) stopAccepting() {
	a.closing.Do(func() {
		a.mu.Lock()
		a.closed = true
		close(a.queue)
		a.mu.Unlock()
	})
}

func (a *Async) release() {
	a.cancel()
	// The worker is done, so nothing uses the inner emitter any more.
	a.releaseOnce.Do(func() {
		if c, ok := a.inner.(io.Closer); ok {
			_ = c.Close()
		}
	})
}

// Stats are the counters of an Async emitter.
type Stats struct{ Sent, Failed, Dropped, Rejected uint64 }

// Stats returns the counters.
func (a *Async) Stats() Stats {
	return Stats{Sent: a.sent.Load(), Failed: a.failed.Load(), Dropped: a.dropped.Load(), Rejected: a.rejected.Load()}
}

// Describe renders an error for logs without any value from the event. A validation
// error is reduced to field and code.
func Describe(err error) string {
	var ve *events.ValidationError
	if errors.As(err, &ve) {
		parts := make([]string, 0, len(ve.Violations))
		for _, v := range ve.Violations {
			parts = append(parts, v.Field+"="+v.Code)
		}
		return "validation: " + strings.Join(parts, ",")
	}
	return err.Error()
}

// Identifier rules, the same as the Go validator in titanops-events.
var (
	reDNSLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	reDNSName  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	reKind     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,62}$`)
)

// ValidNamespace reports whether s is a DNS label of at most 63 bytes.
func ValidNamespace(s string) bool { return len(s) <= 63 && reDNSLabel.MatchString(s) }

// ValidName reports whether s is a DNS-style name of at most 253 bytes.
func ValidName(s string) bool { return len(s) <= 253 && reDNSName.MatchString(s) }

// ValidKind reports whether s is a Kubernetes kind.
func ValidKind(s string) bool { return reKind.MatchString(s) }

// CleanText removes control and format characters (and invalid UTF-8), trims space and
// truncates at a UTF-8 boundary to at most max bytes.
func CleanText(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if len(out) <= max {
		return out
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return strings.TrimSpace(out[:cut])
}

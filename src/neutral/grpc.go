package neutral

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/status"

	"github.com/mercadoalex/titanops/shared/titanops-agentchannel/client"
	events "github.com/mercadoalex/titanops/shared/titanops-events"
)

// Environment variables of the grpc mode (the mTLS agent channel of the TitanOps core).
const (
	EnvGRPCAddress    = "TITANOPS_EVENTS_GRPC_ADDRESS"
	EnvGRPCServerName = "TITANOPS_EVENTS_GRPC_SERVER_NAME"
	EnvGRPCCertFile   = "TITANOPS_EVENTS_GRPC_CERT_FILE"
	EnvGRPCKeyFile    = "TITANOPS_EVENTS_GRPC_KEY_FILE"
	EnvGRPCCAFile     = "TITANOPS_EVENTS_GRPC_CA_FILE"
)

// ModeGRPC sends events to the TitanOps agent channel over gRPC with mutual TLS 1.3.
const ModeGRPC Mode = "grpc"

// Retry and reconnect policy of the grpc emitter.
//
// Two different jitter schemes are used on purpose:
//   - retry backoff (between attempts of one event): full jitter. The pre-jitter delay is
//     min(500ms*2^(n-1), 5s) and the sleep is uniform in [0, delay).
//   - reconnect gate (after a stream error, for all events): equal jitter. The pre-jitter
//     delay is min(1s*2^(n-1), 60s) for n consecutive failed attempts (not events) and the gate stays closed for
//     a time uniform in [delay/2, delay). The first failure therefore closes it for 500ms to 1s.
const (
	// GRPCMaxAttempts is the number of sends of one event, including the first.
	GRPCMaxAttempts = 3
	// grpcRetryBase and grpcRetryCap bound the pre-jitter retry delay (full jitter).
	grpcRetryBase = 500 * time.Millisecond
	grpcRetryCap  = 5 * time.Second
	// grpcGateBase and grpcGateCap bound the pre-jitter gate delay (equal jitter).
	grpcGateBase = time.Second
	grpcGateCap  = time.Minute
	// maxReasonBytes is the longest reject reason code that is logged as is.
	maxReasonBytes = 32
	// maxPEMFileBytes bounds the files read at startup.
	maxPEMFileBytes = 1 << 20
	// GRPCEventTimeout is the deadline of one Emit: three attempts, the retry sleeps (at most
	// 0.5s and 1s) and the stream setup. It replaces the 6s of the HTTP emitter.
	GRPCEventTimeout = 30 * time.Second
)

// sender is the part of the reference agent channel client that the emitter uses.
type sender interface {
	Send(ctx context.Context, ev events.Event) (client.Result, error)
	Close() error
}

// GRPCConfig is the configuration of the grpc emitter. Every field is required.
type GRPCConfig struct {
	Address, ServerName, CertFile, KeyFile, CAFile string
}

// GRPC sends events to the TitanOps core over the agent channel. The channel authenticates
// this process by its client certificate; the core overwrites source.module and trust_level.
// Events are checked with Guard first, so nothing leaves without events.Check. This code
// does not rely on the module and trust_level the mapper puts in the event; the core ignores them.
type GRPC struct {
	c        sender
	attempts int
	base     time.Duration // retry backoff base (full jitter)
	cap      time.Duration // retry backoff cap
	gateBase time.Duration
	gateCap  time.Duration
	now      func() time.Time
	jitter   func() float64 // uniform in [0,1)

	mu       sync.Mutex
	failures int       // consecutive stream failures
	notAfter time.Time // fail fast until this time
	rejects  map[string]uint64
}

// NewGRPC validates the configuration and dials the agent channel client. It does not connect.
// The error names the variable that is wrong and never a value or a path.
func NewGRPC(cfg GRPCConfig) (*GRPC, error) {
	if err := checkGRPCConfig(cfg); err != nil {
		return nil, err
	}
	c, err := client.Dial(client.Config{
		Address: cfg.Address, ServerName: cfg.ServerName,
		CertFile: cfg.CertFile, KeyFile: cfg.KeyFile, CAFile: cfg.CAFile,
		// Connect straight to the core: HTTPS_PROXY, HTTP_PROXY and NO_PROXY are ignored.
		DisableProxy: true,
	})
	if err != nil {
		return nil, errors.New("neutral: the agent channel client could not be created from the TITANOPS_EVENTS_GRPC_* settings")
	}
	return newGRPC(c), nil
}

func newGRPC(c sender) *GRPC {
	return &GRPC{
		c: c, attempts: GRPCMaxAttempts, base: grpcRetryBase, cap: grpcRetryCap,
		gateBase: grpcGateBase, gateCap: grpcGateCap, now: time.Now, jitter: rand.Float64,
		rejects: map[string]uint64{},
	}
}

func checkGRPCConfig(cfg GRPCConfig) error {
	for _, f := range []struct{ name, v string }{
		{EnvGRPCAddress, cfg.Address}, {EnvGRPCServerName, cfg.ServerName},
		{EnvGRPCCertFile, cfg.CertFile}, {EnvGRPCKeyFile, cfg.KeyFile}, {EnvGRPCCAFile, cfg.CAFile},
	} {
		if strings.TrimSpace(f.v) == "" {
			return fmt.Errorf("neutral: %s is required in grpc mode", f.name)
		}
	}
	host, port, err := net.SplitHostPort(cfg.Address)
	if err != nil || host == "" || port == "" || strings.Contains(cfg.Address, "://") {
		return fmt.Errorf("neutral: %s must be host:port", EnvGRPCAddress)
	}
	if strings.ContainsAny(cfg.ServerName, " /:@") || strings.TrimSpace(cfg.ServerName) != cfg.ServerName {
		return fmt.Errorf("neutral: %s must be a DNS name", EnvGRPCServerName)
	}
	caPEM, err := readBounded(cfg.CAFile)
	if err != nil {
		return fmt.Errorf("neutral: %s is not readable", EnvGRPCCAFile)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(caPEM) {
		return fmt.Errorf("neutral: %s has no certificate", EnvGRPCCAFile)
	}
	if _, err := readBounded(cfg.CertFile); err != nil {
		return fmt.Errorf("neutral: %s is not readable", EnvGRPCCertFile)
	}
	if _, err := readBounded(cfg.KeyFile); err != nil {
		return fmt.Errorf("neutral: %s is not readable", EnvGRPCKeyFile)
	}
	if _, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile); err != nil {
		return fmt.Errorf("neutral: %s and %s are not a valid certificate and key pair", EnvGRPCCertFile, EnvGRPCKeyFile)
	}
	if fi, err := os.Stat(cfg.KeyFile); err == nil && fi.Mode().Perm()&0o004 != 0 {
		// A warning only: Kubernetes secret mounts are often 0644 and must keep working.
		log.Printf("[WARN] neutral: the file named by %s is world readable", EnvGRPCKeyFile)
	}
	return nil
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // path comes from operator configuration
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxPEMFileBytes+1))
	if err != nil || len(b) == 0 || len(b) > maxPEMFileBytes {
		return nil, errors.New("unreadable, empty or too large")
	}
	return b, nil
}

// EventTimeout is the deadline Async gives to one Emit call.
func (g *GRPC) EventTimeout() time.Duration { return GRPCEventTimeout }

// Close closes the client, its stream and its connection.
func (g *GRPC) Close() error { return g.c.Close() }

// Rejects returns how many events the core rejected permanently, by stable reason code.
func (g *GRPC) Rejects() map[string]uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]uint64, len(g.rejects))
	for k, v := range g.rejects {
		out[k] = v
	}
	return out
}

var errBackoff = errors.New("neutral: the core is unreachable, backing off before the next attempt")

// PermanentError is a reject that retrying cannot change.
type PermanentError struct{ Reason string }

func (e *PermanentError) Error() string { return "neutral: the core rejected the event: " + e.Reason }

// Emit sends the event, up to GRPCMaxAttempts times with the same event id. Accepted and
// DUPLICATE count as success. A reject other than RATE_LIMITED, OVERLOADED and UNAVAILABLE is
// permanent and is never retried. After a stream error, calls fail fast until the gate opens.
func (g *GRPC) Emit(ctx context.Context, e events.Event) error {
	if err := Guard(e); err != nil {
		return err
	}
	if g.gateClosed() {
		return errBackoff
	}
	var last error
	for attempt := 1; attempt <= g.attempts; attempt++ {
		if attempt > 1 {
			if err := g.sleep(ctx, attempt-1); err != nil {
				return err
			}
		}
		res, err := g.c.Send(ctx, e)
		if err != nil {
			if ctx.Err() != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					g.fail()
				}
				return ctx.Err()
			}
			g.fail()
			last = streamError(err)
			continue
		}
		g.ok()
		switch {
		case res.Accepted, res.Reason == "DUPLICATE":
			return nil
		case res.Retryable:
			last = fmt.Errorf("neutral: the core asked to retry later: %s", safeReason(res.Reason))
		default:
			reason := safeReason(res.Reason)
			g.mu.Lock()
			g.rejects[reason]++
			g.mu.Unlock()
			return &PermanentError{Reason: reason}
		}
	}
	return last
}

// streamError reports the gRPC status class only. The raw error can carry addresses.
func streamError(err error) error {
	if s, ok := status.FromError(err); ok {
		return fmt.Errorf("neutral: agent channel stream failed (%s)", s.Code())
	}
	return errors.New("neutral: agent channel stream failed")
}

// safeReason keeps a reject reason to an upper-case code of 1 to maxReasonBytes bytes made of
// A-Z and underscore, since it is logged. Anything else becomes UNKNOWN.
func safeReason(r string) string {
	if r == "" || len(r) > maxReasonBytes {
		return "UNKNOWN"
	}
	for _, c := range r {
		if (c < 'A' || c > 'Z') && c != '_' {
			return "UNKNOWN"
		}
	}
	return r
}

// sleep waits the full-jitter retry backoff before the next attempt of one event.
func (g *GRPC) sleep(ctx context.Context, retry int) error {
	t := time.NewTimer(retryBackoff(g.base, g.cap, retry, g.jitter()))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// doubling returns min(cap, base*2^(n-1)) for n >= 1.
func doubling(base, cap time.Duration, n int) time.Duration {
	d := base
	for i := 1; i < n && d < cap; i++ {
		d *= 2
	}
	if d > cap {
		d = cap
	}
	return d
}

// retryBackoff is full jitter: uniform in [0, doubling(base, cap, n)) for r in [0,1).
func retryBackoff(base, cap time.Duration, n int, r float64) time.Duration {
	return time.Duration(r * float64(doubling(base, cap, n)))
}

// gateBackoff is equal jitter: uniform in [d/2, d) with d = doubling(base, cap, n).
func gateBackoff(base, cap time.Duration, n int, r float64) time.Duration {
	d := doubling(base, cap, n)
	return d/2 + time.Duration(r*float64(d/2))
}

func (g *GRPC) gateClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.now().Before(g.notAfter)
}

// fail records a stream failure and closes the gate for an equal-jitter delay whose pre-jitter
// value doubles from 1s to a 60s cap.
func (g *GRPC) fail() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failures++
	g.notAfter = g.now().Add(gateBackoff(g.gateBase, g.gateCap, g.failures, g.jitter()))
}

func (g *GRPC) ok() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failures = 0
	g.notAfter = time.Time{}
}

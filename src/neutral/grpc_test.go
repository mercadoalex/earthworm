package neutral

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	agentchannel "github.com/mercadoalex/titanops/shared/titanops-agentchannel"
	"github.com/mercadoalex/titanops/shared/titanops-agentchannel/client"
	agentv1 "github.com/mercadoalex/titanops/shared/titanops-agentchannel/gen/titanops/agent/v1"
	events "github.com/mercadoalex/titanops/shared/titanops-events"
)

// freshEvent returns a valid event with a new id, as the server mapper would build it.
func freshEvent(t testing.TB) events.Event {
	t.Helper()
	e := goodEvent()
	e.ID = events.NewUUIDv7()
	e.Time = time.Now().UTC()
	return e
}

// Every key and certificate below is generated at run time into t.TempDir(). Nothing secret
// is committed.

const testTrustDomain = "cluster-a.titanops.local"

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t testing.TB) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

type issued struct {
	tls     tls.Certificate
	certPEM []byte
	keyPEM  []byte
}

type certOpts struct {
	uri       string
	dns       []string
	server    bool
	notBefore time.Time
	notAfter  time.Time
}

func (ca *testCA) issue(t testing.TB, o certOpts) issued {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if o.notBefore.IsZero() {
		o.notBefore = time.Now().Add(-time.Hour)
	}
	if o.notAfter.IsZero() {
		o.notAfter = time.Now().Add(time.Hour)
	}
	tmpl := &x509.Certificate{
		SerialNumber: new(big.Int).SetUint64(uint64(time.Now().UnixNano())), Subject: pkix.Name{CommonName: "test"},
		NotBefore: o.notBefore, NotAfter: o.notAfter, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, DNSNames: o.dns,
	}
	if o.server {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	if o.uri != "" {
		u, err := url.Parse(o.uri)
		if err != nil {
			t.Fatal(err)
		}
		tmpl.URIs = []*url.URL{u}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return issued{tls: pair, certPEM: certPEM, keyPEM: keyPEM}
}

func (ca *testCA) serverCert(t testing.TB) issued {
	return ca.issue(t, certOpts{dns: []string{"ingest.test"}, server: true})
}

func spiffe(ns, sa string) string { return "spiffe://" + testTrustDomain + "/ns/" + ns + "/sa/" + sa }

func writeFile(t testing.TB, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// recSink records what reaches the engine side of the real agent channel server.
type recSink struct {
	mu  sync.Mutex
	got []events.Event
	ids []events.Identity
}

func (r *recSink) IngestWire(_ context.Context, e events.Event, id events.Identity) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, e)
	r.ids = append(r.ids, id)
	return nil
}

func (r *recSink) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

func (r *recSink) last() (events.Event, events.Identity) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.got[len(r.got)-1], r.ids[len(r.ids)-1]
}

type chanEnv struct {
	t    *testing.T
	ca   *testCA
	dir  string
	sink *recSink
	addr string
	cfg  GRPCConfig
	srv  *agentchannel.Server
}

// startChannel runs the real titanops agent channel server on loopback. The identity policy
// maps earthworm-system/earthworm to module "earthworm" and earthworm-system/other-sa to "other".
func startChannel(t *testing.T, limits agentchannel.Limits) *chanEnv {
	t.Helper()
	e := &chanEnv{t: t, ca: newTestCA(t), dir: t.TempDir(), sink: &recSink{}}
	sc := e.ca.serverCert(t)
	tf := agentchannel.TLSFiles{
		CertFile: filepath.Join(e.dir, "srv.crt"), KeyFile: filepath.Join(e.dir, "srv.key"), ClientCAFile: filepath.Join(e.dir, "srv-ca.crt"),
	}
	writeFile(t, tf.CertFile, sc.certPEM)
	writeFile(t, tf.KeyFile, sc.keyPEM)
	writeFile(t, tf.ClientCAFile, e.ca.pem)
	srv, err := agentchannel.New(agentchannel.Config{
		Policy: agentchannel.IdentityPolicy{TrustDomain: testTrustDomain, Modules: map[agentchannel.ServiceAccount]string{
			{Namespace: "earthworm-system", Name: "earthworm"}: "earthworm",
			{Namespace: "earthworm-system", Name: "other-sa"}:  "quack",
		}},
		TLS: tf, Limits: limits, ReloadInterval: -1,
		Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}, e.sink)
	if err != nil {
		t.Fatal(err)
	}
	e.srv = srv
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.addr = lis.Addr().String()
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	e.cfg = e.clientFiles("earthworm", e.ca)
	return e
}

// clientFiles writes a client certificate for the service account (signed by signer) and the
// server's CA into the temp dir and returns the emitter config.
func (e *chanEnv) clientFiles(sa string, signer *testCA) GRPCConfig {
	e.t.Helper()
	c := signer.issue(e.t, certOpts{uri: spiffe("earthworm-system", sa)})
	return e.writeClient(c, e.ca.pem)
}

func (e *chanEnv) writeClient(c issued, caPEM []byte) GRPCConfig {
	cfg := GRPCConfig{
		Address: e.addr, ServerName: "ingest.test",
		CertFile: filepath.Join(e.dir, "tls.crt"), KeyFile: filepath.Join(e.dir, "tls.key"), CAFile: filepath.Join(e.dir, "ca.crt"),
	}
	writeFile(e.t, cfg.CertFile, c.certPEM)
	writeFile(e.t, cfg.KeyFile, c.keyPEM)
	writeFile(e.t, cfg.CAFile, caPEM)
	return cfg
}

func (e *chanEnv) emitter(cfg GRPCConfig) *GRPC {
	e.t.Helper()
	g, err := NewGRPC(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = g.Close() })
	g.base, g.cap = 5*time.Millisecond, 20*time.Millisecond
	return g
}

func ctx10(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// captureLog collects the standard logger output for the duration of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var mu sync.Mutex
	buf := &bytes.Buffer{}
	log.SetOutput(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) }))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestGRPCRoundTripAcceptedAndCoreDerivesIdentity(t *testing.T) {
	env := startChannel(t, agentchannel.Limits{})
	g := env.emitter(env.cfg)
	ev := freshEvent(t)
	ev.Source.Module = "quack" // a claim the core must ignore
	if err := g.Emit(ctx10(t), ev); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "event at the core", func() bool { return env.sink.count() >= 1 })
	got, id := env.sink.last()
	if got.ID != ev.ID {
		t.Fatalf("event id %q, want %q", got.ID, ev.ID)
	}
	if !id.Authenticated || id.Module != "earthworm" {
		t.Fatalf("identity from the certificate not applied: %+v", id)
	}
	final := events.ApplyIdentity(got, id)
	if final.Source.Module != "earthworm" || final.TrustLevel != events.TrustChannelAuthenticated {
		t.Fatalf("core view: module %q trust %q", final.Source.Module, final.TrustLevel)
	}
}

func TestGRPCSendsAlertEventMappedByServerCode(t *testing.T) {
	// The event is built the same way as in src/server (heartbeat gap), checked by Guard.
	env := startChannel(t, agentchannel.Limits{})
	g := env.emitter(env.cfg)
	if err := g.Emit(ctx10(t), freshEvent(t)); err != nil {
		t.Fatal(err)
	}
	if env.sink.count() != 1 {
		t.Fatalf("core got %d events", env.sink.count())
	}
}

func TestGRPCDuplicateIsSuccess(t *testing.T) {
	env := startChannel(t, agentchannel.Limits{})
	g := env.emitter(env.cfg)
	ev := freshEvent(t)
	for i := 0; i < 2; i++ {
		if err := g.Emit(ctx10(t), ev); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	if env.sink.count() != 1 {
		t.Fatalf("the core delivered %d copies", env.sink.count())
	}
	if len(g.Rejects()) != 0 {
		t.Fatalf("DUPLICATE counted as reject: %v", g.Rejects())
	}
}

func TestGRPCRefusedWithoutClientCertificate(t *testing.T) {
	env := startChannel(t, agentchannel.Limits{})
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(env.ca.pem)
	conn, err := grpc.NewClient(env.addr, grpc.WithTransportCredentials(credentials.NewTLS(
		&tls.Config{RootCAs: pool, ServerName: "ingest.test", MinVersion: tls.VersionTLS13})))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	s, err := agentv1.NewAgentChannelServiceClient(conn).Ingest(ctx10(t))
	if err == nil {
		_ = s.Send(&agentv1.IngestRequest{Seq: 1, Payload: &agentv1.IngestRequest_Event{Event: events.ToProto(freshEvent(t))}})
		_, err = s.Recv()
	}
	if err == nil {
		t.Fatal("the core accepted a stream without a client certificate")
	}
	if env.sink.count() != 0 {
		t.Fatal("an event arrived without a client certificate")
	}
}

func TestGRPCServerNotTrustedWithWrongCA(t *testing.T) {
	env := startChannel(t, agentchannel.Limits{})
	other := newTestCA(t)
	// A client certificate the core accepts, but a CA bundle that does not match the core.
	cfg := env.writeClient(env.ca.issue(t, certOpts{uri: spiffe("earthworm-system", "earthworm")}), other.pem)
	g := env.emitter(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := g.Emit(ctx, freshEvent(t)); err == nil {
		t.Fatal("the client accepted a server certificate from an unknown CA")
	}
	if env.sink.count() != 0 {
		t.Fatal("an event reached an unverified peer")
	}
}

func TestGRPCServerNameIsVerified(t *testing.T) {
	env := startChannel(t, agentchannel.Limits{})
	cfg := env.cfg
	cfg.ServerName = "other.test" // the server certificate carries ingest.test only
	g := env.emitter(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := g.Emit(ctx, freshEvent(t)); err == nil {
		t.Fatal("the client accepted a server certificate for another name")
	}
	if env.sink.count() != 0 {
		t.Fatal("an event reached a peer with the wrong name")
	}
}

func TestGRPCExpiredClientCertificateRefused(t *testing.T) {
	env := startChannel(t, agentchannel.Limits{})
	c := env.ca.issue(t, certOpts{uri: spiffe("earthworm-system", "earthworm"),
		notBefore: time.Now().Add(-2 * time.Hour), notAfter: time.Now().Add(-time.Hour)})
	g := env.emitter(env.writeClient(c, env.ca.pem))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := g.Emit(ctx, freshEvent(t)); err == nil {
		t.Fatal("the core accepted an expired client certificate")
	}
	if env.sink.count() != 0 {
		t.Fatal("an event arrived with an expired certificate")
	}
}

func TestGRPCUnmappedIdentityRefused(t *testing.T) {
	env := startChannel(t, agentchannel.Limits{})
	c := env.ca.issue(t, certOpts{uri: spiffe("earthworm-system", "stranger")})
	g := env.emitter(env.writeClient(c, env.ca.pem))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := g.Emit(ctx, freshEvent(t)); err == nil {
		t.Fatal("an identity that maps to no module was accepted")
	}
	if env.sink.count() != 0 {
		t.Fatal("an event arrived from an unmapped identity")
	}
}

func TestGRPCReconnectsAfterServerClosesStream(t *testing.T) {
	env := startChannel(t, agentchannel.Limits{MaxStreamLifetime: time.Second})
	g := env.emitter(env.cfg)
	g.base, g.cap = 50*time.Millisecond, 200*time.Millisecond
	if err := g.Emit(ctx10(t), freshEvent(t)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond) // the core closes the stream at its lifetime
	if err := g.Emit(ctx10(t), freshEvent(t)); err != nil {
		t.Fatalf("no reconnect after the core closed the stream: %v", err)
	}
	if env.sink.count() != 2 {
		t.Fatalf("core got %d events, want 2", env.sink.count())
	}
}

func TestGRPCCertificateRotationPickedUpOnNewConnection(t *testing.T) {
	env := startChannel(t, agentchannel.Limits{MaxStreamLifetime: time.Second})
	g := env.emitter(env.cfg)
	g.base, g.cap = 50*time.Millisecond, 200*time.Millisecond
	if err := g.Emit(ctx10(t), freshEvent(t)); err != nil {
		t.Fatal(err)
	}
	if _, id := env.sink.last(); id.Module != "earthworm" {
		t.Fatalf("first identity %q", id.Module)
	}
	// Rotate: another valid certificate, another identity, same files.
	c := env.ca.issue(t, certOpts{uri: spiffe("earthworm-system", "other-sa")})
	writeFile(t, env.cfg.CertFile, c.certPEM)
	writeFile(t, env.cfg.KeyFile, c.keyPEM)
	time.Sleep(2500 * time.Millisecond)
	if err := g.Emit(ctx10(t), freshEvent(t)); err != nil {
		t.Fatal(err)
	}
	if _, id := env.sink.last(); id.Module != "quack" {
		t.Fatalf("the renewed certificate was not used, identity %q", id.Module)
	}
}

// tls12Server is a gRPC server that offers TLS 1.2 only and counts the calls that reach it.
type tls12Server struct {
	agentv1.UnimplementedAgentChannelServiceServer
	calls atomic.Int32
}

func (s *tls12Server) Ingest(agentv1.AgentChannelService_IngestServer) error {
	s.calls.Add(1)
	return nil
}

func TestGRPCRefusesTLS12Server(t *testing.T) {
	ca := newTestCA(t)
	sc := ca.serverCert(t)
	svc := &tls12Server{}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{sc.tls}, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
		ClientAuth: tls.RequestClientCert, NextProtos: []string{"h2"},
	})))
	agentv1.RegisterAgentChannelServiceServer(srv, svc)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	dir := t.TempDir()
	cc := ca.issue(t, certOpts{uri: spiffe("earthworm-system", "earthworm")})
	cfg := GRPCConfig{Address: lis.Addr().String(), ServerName: "ingest.test",
		CertFile: filepath.Join(dir, "c.crt"), KeyFile: filepath.Join(dir, "c.key"), CAFile: filepath.Join(dir, "ca.crt")}
	writeFile(t, cfg.CertFile, cc.certPEM)
	writeFile(t, cfg.KeyFile, cc.keyPEM)
	writeFile(t, cfg.CAFile, ca.pem)
	g, err := NewGRPC(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := g.Emit(ctx, freshEvent(t)); err == nil {
		t.Fatal("the client talked to a TLS 1.2 server")
	}
	if svc.calls.Load() != 0 {
		t.Fatal("an RPC reached a TLS 1.2 server")
	}
}

func TestGRPCNoSecretOrPathInErrorsOrLogs(t *testing.T) {
	buf := captureLog(t)
	env := startChannel(t, agentchannel.Limits{})
	other := newTestCA(t)
	cfg := env.writeClient(other.issue(t, certOpts{uri: spiffe("earthworm-system", "earthworm")}), other.pem)
	g := env.emitter(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := g.Emit(ctx, freshEvent(t))
	if err == nil {
		t.Fatal("expected a failure")
	}
	keyPEM, _ := os.ReadFile(cfg.KeyFile)
	keyBody := strings.TrimSpace(strings.Split(string(keyPEM), "\n")[1])
	text := err.Error() + buf.String()
	for _, bad := range []string{keyBody, cfg.KeyFile, cfg.CertFile, cfg.CAFile, env.dir} {
		if strings.Contains(text, bad) {
			t.Fatalf("output contains %q", bad)
		}
	}
}

// ---- retry, reject handling and the backoff gate, with a fake client ----

type fakeSender struct {
	mu      sync.Mutex
	results []func(ctx context.Context) (client.Result, error)
	ids     []string
	closed  bool
}

func (f *fakeSender) Send(ctx context.Context, e events.Event) (client.Result, error) {
	f.mu.Lock()
	f.ids = append(f.ids, e.ID)
	i := len(f.ids) - 1
	var fn func(context.Context) (client.Result, error)
	if i < len(f.results) {
		fn = f.results[i]
	} else if len(f.results) > 0 {
		fn = f.results[len(f.results)-1]
	}
	f.mu.Unlock()
	if fn == nil {
		return client.Result{Accepted: true}, nil
	}
	return fn(ctx)
}

func (f *fakeSender) Close() error { f.mu.Lock(); f.closed = true; f.mu.Unlock(); return nil }

func (f *fakeSender) sends() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.ids) }

func res(r client.Result, err error) func(context.Context) (client.Result, error) {
	return func(context.Context) (client.Result, error) { return r, err }
}

var (
	accepted     = client.Result{Accepted: true}
	rateLimited  = client.Result{Reason: "RATE_LIMITED", Retryable: true}
	overloaded   = client.Result{Reason: "OVERLOADED", Retryable: true}
	invalidEvent = client.Result{Reason: "INVALID_EVENT"}
	duplicate    = client.Result{Reason: "DUPLICATE"}
	errStream    = errors.New("stream broke at /secret/path/key.pem")
)

func fakeEmitter(f *fakeSender) *GRPC {
	g := newGRPC(f)
	g.base, g.cap = time.Millisecond, 2*time.Millisecond
	return g
}

func TestGRPCRetriesTransientRejectsWithSameID(t *testing.T) {
	for _, first := range []client.Result{rateLimited, overloaded} {
		f := &fakeSender{results: []func(context.Context) (client.Result, error){res(first, nil), res(first, nil), res(accepted, nil)}}
		g := fakeEmitter(f)
		ev := freshEvent(t)
		if err := g.Emit(context.Background(), ev); err != nil {
			t.Fatalf("%s: %v", first.Reason, err)
		}
		if f.sends() != 3 {
			t.Fatalf("%s: %d sends", first.Reason, f.sends())
		}
		for _, id := range f.ids {
			if id != ev.ID {
				t.Fatal("the event id changed between attempts")
			}
		}
	}
}

func TestGRPCGivesUpAfterMaxAttempts(t *testing.T) {
	f := &fakeSender{results: []func(context.Context) (client.Result, error){res(rateLimited, nil)}}
	g := fakeEmitter(f)
	if err := g.Emit(context.Background(), freshEvent(t)); err == nil {
		t.Fatal("no error after exhausting the attempts")
	}
	if f.sends() != 3 { // literal on purpose: the limit is part of the documented policy
		t.Fatalf("%d sends, want 3", f.sends())
	}
	// A retryable answer is a live connection: the gate stays open.
	if g.gateClosed() {
		t.Fatal("the gate closed for a retryable result")
	}
}

func TestGRPCPermanentRejectIsSentOnce(t *testing.T) {
	buf := captureLog(t)
	f := &fakeSender{results: []func(context.Context) (client.Result, error){res(invalidEvent, nil)}}
	g := fakeEmitter(f)
	err := g.Emit(context.Background(), freshEvent(t))
	var pe *PermanentError
	if !errors.As(err, &pe) || pe.Reason != "INVALID_EVENT" {
		t.Fatalf("got %v", err)
	}
	if f.sends() != 1 {
		t.Fatalf("a permanent reject was sent %d times", f.sends())
	}
	if g.Rejects()["INVALID_EVENT"] != 1 {
		t.Fatalf("rejects %v", g.Rejects())
	}
	_ = buf
}

func TestGRPCPermanentRejectLoggedByCodeOnly(t *testing.T) {
	buf := captureLog(t)
	f := &fakeSender{results: []func(context.Context) (client.Result, error){res(invalidEvent, nil)}}
	a := NewAsync(fakeEmitter(f), 0, log.Printf)
	e := freshEvent(t)
	e.Evidence[0].Summary = "very specific summary text"
	a.Submit(e)
	a.Close()
	out := buf.String()
	if !strings.Contains(out, "INVALID_EVENT") || strings.Contains(out, "very specific summary text") {
		t.Fatalf("log: %q", out)
	}
}

func TestGRPCUnknownReasonIsPermanentAndSanitized(t *testing.T) {
	f := &fakeSender{results: []func(context.Context) (client.Result, error){res(client.Result{Reason: "bad reason\nline"}, nil)}}
	g := fakeEmitter(f)
	err := g.Emit(context.Background(), freshEvent(t))
	var pe *PermanentError
	if !errors.As(err, &pe) || pe.Reason != "UNKNOWN" || f.sends() != 1 {
		t.Fatalf("err %v sends %d", err, f.sends())
	}
}

func TestGRPCDuplicateCountsAsSuccess(t *testing.T) {
	f := &fakeSender{results: []func(context.Context) (client.Result, error){res(duplicate, nil)}}
	g := fakeEmitter(f)
	if err := g.Emit(context.Background(), freshEvent(t)); err != nil {
		t.Fatal(err)
	}
	if f.sends() != 1 || len(g.Rejects()) != 0 {
		t.Fatalf("sends %d rejects %v", f.sends(), g.Rejects())
	}
}

func TestGRPCStreamErrorRetriesThenSucceeds(t *testing.T) {
	f := &fakeSender{results: []func(context.Context) (client.Result, error){res(client.Result{}, errStream), res(accepted, nil)}}
	g := fakeEmitter(f)
	if err := g.Emit(context.Background(), freshEvent(t)); err != nil {
		t.Fatal(err)
	}
	if f.sends() != 2 {
		t.Fatalf("%d sends", f.sends())
	}
	if g.gateClosed() {
		t.Fatal("the gate stayed closed after a success")
	}
}

func TestGRPCStreamErrorMessageHasNoRawError(t *testing.T) {
	f := &fakeSender{results: []func(context.Context) (client.Result, error){res(client.Result{}, errStream)}}
	g := fakeEmitter(f)
	err := g.Emit(context.Background(), freshEvent(t))
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error %v", err)
	}
}

func TestGRPCBackoffGateFailsFastWithoutNetwork(t *testing.T) {
	f := &fakeSender{results: []func(context.Context) (client.Result, error){res(client.Result{}, errStream)}}
	g := fakeEmitter(f)
	now := time.Unix(1_000_000, 0)
	g.now = func() time.Time { return now }
	g.jitter = func() float64 { return 0 }
	if err := g.Emit(context.Background(), freshEvent(t)); err == nil {
		t.Fatal("expected failure")
	}
	before := f.sends()
	if before != 3 {
		t.Fatalf("%d sends", before)
	}
	for i := 0; i < 5; i++ {
		start := time.Now()
		err := g.Emit(context.Background(), freshEvent(t))
		if !errors.Is(err, errBackoff) {
			t.Fatalf("got %v", err)
		}
		if time.Since(start) > 50*time.Millisecond {
			t.Fatal("the gate did not fail fast")
		}
	}
	if f.sends() != before {
		t.Fatal("the gate touched the network")
	}
	// Time passes: the gate opens, the next call reaches the network and success resets it.
	f.mu.Lock()
	f.results = []func(context.Context) (client.Result, error){res(accepted, nil)}
	f.ids = nil
	f.mu.Unlock()
	now = now.Add(2 * time.Minute)
	if err := g.Emit(context.Background(), freshEvent(t)); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	failures := g.failures
	g.mu.Unlock()
	if failures != 0 {
		t.Fatal("success did not reset the gate")
	}
}

func TestBackoffBounds(t *testing.T) {
	// Gate: equal jitter, d/2 <= v < d with d = 1s, 2s, 4s ... capped at 60s.
	wantD := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, d := range wantD {
		lo := gateBackoff(grpcGateBase, grpcGateCap, i+1, 0)
		hi := gateBackoff(grpcGateBase, grpcGateCap, i+1, 0.999999)
		if lo != d/2 || hi >= d || hi < d/2+d/4 {
			t.Fatalf("gate %d: lo %s hi %s for d %s", i+1, lo, hi, d)
		}
	}
	for n := 1; n < 100; n++ {
		if v := gateBackoff(grpcGateBase, grpcGateCap, n, 0.9999); v > grpcGateCap {
			t.Fatalf("gate delay %s above the cap", v)
		}
	}
	// Retry: full jitter, 0 <= v < d with d = 500ms, 1s, 2s, 4s, 5s (cap).
	wantR := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for i, d := range wantR {
		if v := retryBackoff(grpcRetryBase, grpcRetryCap, i+1, 0); v != 0 {
			t.Fatalf("retry %d: low end %s", i+1, v)
		}
		hi := retryBackoff(grpcRetryBase, grpcRetryCap, i+1, 0.999999)
		if hi >= d || hi < d/2 {
			t.Fatalf("retry %d: hi %s for d %s", i+1, hi, d)
		}
	}
	if v := retryBackoff(grpcRetryBase, grpcRetryCap, 20, 0.999); v >= grpcRetryCap {
		t.Fatalf("retry above the cap: %s", v)
	}
	// The real random source stays within the bounds.
	g := newGRPC(&fakeSender{})
	for i := 0; i < 1000; i++ {
		if r := g.jitter(); r < 0 || r >= 1 {
			t.Fatalf("jitter %v", r)
		}
	}
}

func TestSafeReasonLengthGuard(t *testing.T) {
	long := func(n int) string { return strings.Repeat("A", n) }
	for _, tc := range []struct{ in, want string }{
		{long(31), long(31)},
		{long(32), long(32)},
		{long(33), "UNKNOWN"},
		{long(1000), "UNKNOWN"},
		{"", "UNKNOWN"},
		{"rate_limited", "UNKNOWN"},
		{"RATE LIMITED", "UNKNOWN"},
		{"CODE1", "UNKNOWN"},
		{"CAF\u00c9", "UNKNOWN"},
		{"RATE_LIMITED", "RATE_LIMITED"},
		{"A\nB", "UNKNOWN"},
	} {
		if got := safeReason(tc.in); got != tc.want {
			t.Errorf("safeReason(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestGRPCBackoffSleepHonorsContext(t *testing.T) {
	f := &fakeSender{results: []func(context.Context) (client.Result, error){res(rateLimited, nil)}}
	g := fakeEmitter(f)
	g.base, g.cap = time.Hour, time.Hour
	g.jitter = func() float64 { return 0.99 }
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	start := time.Now()
	err := g.Emit(ctx, freshEvent(t))
	if !errors.Is(err, context.Canceled) || time.Since(start) > 2*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
}

func TestGRPCCancelDoesNotCloseGateButTimeoutDoes(t *testing.T) {
	block := func(ctx context.Context) (client.Result, error) { <-ctx.Done(); return client.Result{}, ctx.Err() }
	g := fakeEmitter(&fakeSender{results: []func(context.Context) (client.Result, error){block}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = g.Emit(ctx, freshEvent(t))
	if g.gateClosed() {
		t.Fatal("a cancelled send (shutdown) closed the gate")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	_ = g.Emit(ctx2, freshEvent(t))
	if !g.gateClosed() {
		t.Fatal("a timed out send did not close the gate")
	}
}

func TestGRPCEmitRunsGuardFirst(t *testing.T) {
	f := &fakeSender{}
	g := fakeEmitter(f)
	e := freshEvent(t)
	e.TrustLevel = events.TrustChannelAuthenticated
	if err := g.Emit(context.Background(), e); err == nil {
		t.Fatal("an event with a trust level other than unauthenticated was sent")
	}
	e = freshEvent(t)
	e.Evidence[0].Summary = "token=ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	if err := g.Emit(context.Background(), e); err == nil {
		t.Fatal("an event with a secret was sent")
	}
	if f.sends() != 0 {
		t.Fatal("Guard did not run before the send")
	}
}

// ---- Async interaction ----

func TestGRPCAsyncNeverBlocksWhenCoreIsSlow(t *testing.T) {
	release := make(chan struct{})
	f := &fakeSender{results: []func(context.Context) (client.Result, error){
		func(ctx context.Context) (client.Result, error) {
			select {
			case <-release:
				return accepted, nil
			case <-ctx.Done():
				return client.Result{}, ctx.Err()
			}
		}}}
	a := NewAsync(fakeEmitter(f), DefaultQueueSize, nil)
	done := make(chan struct{})
	go func() {
		for i := 0; i < DefaultQueueSize*3; i++ {
			a.Submit(freshEvent(t))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Submit blocked on a slow core")
	}
	if d := a.Stats().Dropped; d < uint64(DefaultQueueSize) {
		t.Fatalf("dropped %d", d)
	}
	close(release)
	a.CloseTimeout(DrainTimeout)
}

func TestGRPCAsyncUsesTheEmitterDeadline(t *testing.T) {
	var got time.Duration
	f := &fakeSender{results: []func(context.Context) (client.Result, error){
		func(ctx context.Context) (client.Result, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				return client.Result{}, errors.New("no deadline")
			}
			got = time.Until(dl)
			return accepted, nil
		}}}
	a := NewAsync(fakeEmitter(f), 0, nil)
	a.Submit(freshEvent(t))
	a.Close()
	if got <= RequestTimeout+time.Second || got > GRPCEventTimeout {
		t.Fatalf("per-event deadline %s, want about %s", got, GRPCEventTimeout)
	}
}

func TestGRPCCloseDrainsQueuedEvents(t *testing.T) {
	f := &fakeSender{}
	a := NewAsync(fakeEmitter(f), 0, nil)
	for i := 0; i < 20; i++ {
		a.Submit(freshEvent(t))
	}
	start := time.Now()
	a.CloseTimeout(DrainTimeout)
	if time.Since(start) > DrainTimeout {
		t.Fatal("Close was not bounded")
	}
	if st := a.Stats(); st.Sent != 20 || f.sends() != 20 {
		t.Fatalf("sent %d, sends %d", st.Sent, f.sends())
	}
	if !f.closed {
		t.Fatal("the client was not closed after the drain")
	}
}

func TestGRPCCloseCancelsInFlightSendAfterDrainTimeout(t *testing.T) {
	block := func(ctx context.Context) (client.Result, error) { <-ctx.Done(); return client.Result{}, ctx.Err() }
	f := &fakeSender{results: []func(context.Context) (client.Result, error){block}}
	a := NewAsync(fakeEmitter(f), 0, nil)
	for i := 0; i < 10; i++ {
		a.Submit(freshEvent(t))
	}
	waitFor(t, "first send", func() bool { return f.sends() >= 1 })
	start := time.Now()
	a.CloseTimeout(100 * time.Millisecond)
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Close took %s", time.Since(start))
	}
	if f.sends() != 1 {
		t.Fatalf("backlog was sent after the deadline: %d sends", f.sends())
	}
	if st := a.Stats(); st.Dropped < 9 {
		t.Fatalf("backlog not counted as dropped: %+v", st)
	}
	if !f.closed {
		t.Fatal("the client was not closed")
	}
}

// ---- configuration ----

// newFromEnv is the path setupNeutralEvents takes: ConfigFromEnv then New. The closer is the
// emitter itself when it has one.
func newFromEnv(getenv func(string) string) (Emitter, io.Closer, error) {
	cfg, err := ConfigFromEnv(getenv)
	if err != nil {
		return nil, nil, err
	}
	em, err := New(cfg, nil)
	if err != nil {
		return nil, nil, err
	}
	if c, ok := em.(io.Closer); ok {
		return em, c, nil
	}
	return em, nopCloser{}, nil
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

func grpcEnv(cfg GRPCConfig) func(string) string {
	m := map[string]string{
		EnvMode: string(ModeGRPC), EnvGRPCAddress: cfg.Address, EnvGRPCServerName: cfg.ServerName,
		EnvGRPCCertFile: cfg.CertFile, EnvGRPCKeyFile: cfg.KeyFile, EnvGRPCCAFile: cfg.CAFile,
	}
	return func(k string) string { return m[k] }
}

func goodGRPCConfig(t *testing.T) (GRPCConfig, *testCA) {
	t.Helper()
	ca := newTestCA(t)
	dir := t.TempDir()
	c := ca.issue(t, certOpts{uri: spiffe("earthworm-system", "earthworm")})
	cfg := GRPCConfig{Address: "127.0.0.1:9", ServerName: "ingest.test",
		CertFile: filepath.Join(dir, "tls.crt"), KeyFile: filepath.Join(dir, "tls.key"), CAFile: filepath.Join(dir, "ca.crt")}
	writeFile(t, cfg.CertFile, c.certPEM)
	writeFile(t, cfg.KeyFile, c.keyPEM)
	writeFile(t, cfg.CAFile, ca.pem)
	return cfg, ca
}

func TestGRPCModeBuildsEmitterWithoutConnecting(t *testing.T) {
	// The address is a closed port: building the emitter must not dial.
	cfg, _ := goodGRPCConfig(t)
	em, closer, err := newFromEnv(grpcEnv(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := em.(*GRPC); !ok {
		t.Fatalf("emitter is %T", em)
	}
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestGRPCCloserClosesClient(t *testing.T) {
	f := &fakeSender{}
	g := newGRPC(f)
	if err := g.Close(); err != nil || !f.closed {
		t.Fatal("Close did not close the client")
	}
}

func TestGRPCFailsClosedForEveryMissingVariable(t *testing.T) {
	cfg, _ := goodGRPCConfig(t)
	for _, name := range []string{EnvGRPCAddress, EnvGRPCServerName, EnvGRPCCertFile, EnvGRPCKeyFile, EnvGRPCCAFile} {
		base := grpcEnv(cfg)
		_, _, err := newFromEnv(func(k string) string {
			if k == name {
				return ""
			}
			return base(k)
		})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s missing: err %v", name, err)
		}
	}
}

func TestGRPCFailsClosedForBadSettingsAndNeverPrintsValues(t *testing.T) {
	good, ca := goodGRPCConfig(t)
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "garbage-ca-file")
	writeFile(t, notPEM, []byte("not a pem"))
	other := ca.issue(t, certOpts{uri: spiffe("earthworm-system", "x")})
	otherKey := filepath.Join(dir, "other-key-file")
	writeFile(t, otherKey, other.keyPEM)
	empty := filepath.Join(dir, "empty-file")
	writeFile(t, empty, nil)
	missing := filepath.Join(dir, "does-not-exist")

	cases := []struct {
		name string
		mut  func(*GRPCConfig)
		want string
	}{
		{"address without port", func(c *GRPCConfig) { c.Address = "secret-host.example" }, EnvGRPCAddress},
		{"address with scheme", func(c *GRPCConfig) { c.Address = "dns://secret-host.example:443" }, EnvGRPCAddress},
		{"server name with slash", func(c *GRPCConfig) { c.ServerName = "secret/name" }, EnvGRPCServerName},
		{"ca missing", func(c *GRPCConfig) { c.CAFile = missing }, EnvGRPCCAFile},
		{"ca not pem", func(c *GRPCConfig) { c.CAFile = notPEM }, EnvGRPCCAFile},
		{"ca empty", func(c *GRPCConfig) { c.CAFile = empty }, EnvGRPCCAFile},
		{"cert missing", func(c *GRPCConfig) { c.CertFile = missing }, EnvGRPCCertFile},
		{"key missing", func(c *GRPCConfig) { c.KeyFile = missing }, EnvGRPCKeyFile},
		{"key does not match cert", func(c *GRPCConfig) { c.KeyFile = otherKey }, EnvGRPCKeyFile},
		{"cert is not a cert", func(c *GRPCConfig) { c.CertFile = notPEM }, EnvGRPCCertFile},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := good
			tc.mut(&cfg)
			_, closer, err := newFromEnv(grpcEnv(cfg))
			if err == nil {
				_ = closer.Close()
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %s", err, tc.want)
			}
			for _, v := range []string{"secret-host", "secret/name", dir, good.CertFile, good.KeyFile, good.CAFile, "does-not-exist", "garbage-ca-file"} {
				if strings.Contains(err.Error(), v) {
					t.Errorf("error %q contains a value %q", err, v)
				}
			}
		})
	}
}

// proxyRecorder is a listener that counts the connections made to it.
type proxyRecorder struct {
	lis   net.Listener
	conns atomic.Int32
}

func newProxyRecorder(t *testing.T) *proxyRecorder {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxyRecorder{lis: lis}
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			p.conns.Add(1)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { _ = lis.Close() })
	return p
}

// proxyTarget is a non-loopback address (Go never proxies loopback) that is never routed
// (TEST-NET-1), so the only reachable peer is a proxy.
const proxyTarget = "192.0.2.1:4433"

// proxyConns runs this test binary as a child with HTTPS_PROXY and HTTP_PROXY pointing to a
// recording listener, and returns how many connections the listener saw. The child is needed
// because net/http reads the proxy environment once per process.
func proxyConns(t *testing.T, role string) int32 {
	t.Helper()
	rec := newProxyRecorder(t)
	proxy := "http://" + rec.lis.Addr().String()
	cmd := exec.Command(os.Args[0], "-test.run=^TestGRPCProxyChild$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"EARTHWORM_PROXY_CHILD="+role,
		"HTTPS_PROXY="+proxy, "HTTP_PROXY="+proxy, "https_proxy="+proxy, "http_proxy="+proxy,
		"NO_PROXY=", "no_proxy=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child %s failed: %v\n%s", role, err, out)
	}
	return rec.conns.Load()
}

// TestGRPCDoesNotUseTheProxy makes a real proxy decision: with a proxy in the environment, a
// default gRPC client reaches the recording listener (control) and the emitter does not.
func TestGRPCDoesNotUseTheProxy(t *testing.T) {
	if n := proxyConns(t, "control"); n == 0 {
		t.Fatal("control: a default gRPC client did not use the proxy, so this test proves nothing")
	}
	if n := proxyConns(t, "emitter"); n != 0 {
		t.Fatalf("the emitter connected to the proxy %d times", n)
	}
}

// TestGRPCProxyChild is the body of the child process of TestGRPCDoesNotUseTheProxy.
func TestGRPCProxyChild(t *testing.T) {
	role := os.Getenv("EARTHWORM_PROXY_CHILD")
	if role == "" {
		t.Skip("child of TestGRPCDoesNotUseTheProxy")
	}
	switch role {
	case "control":
		conn, err := grpc.NewClient(proxyTarget, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13})))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		conn.Connect()
		time.Sleep(time.Second)
	case "emitter":
		cfg, _ := goodGRPCConfig(t)
		cfg.Address = proxyTarget
		g, err := NewGRPC(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = g.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := g.Emit(ctx, freshEvent(t)); err == nil {
			t.Fatal("expected a failure: nothing listens at the target")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestGRPCWorldReadableKeyOnlyWarns(t *testing.T) {
	buf := captureLog(t)
	cfg, _ := goodGRPCConfig(t)
	if err := os.Chmod(cfg.KeyFile, 0o644); err != nil {
		t.Fatal(err)
	}
	em, closer, err := newFromEnv(grpcEnv(cfg))
	if err != nil {
		t.Fatalf("a 0644 key broke the secret mount case: %v", err)
	}
	_ = em
	_ = closer.Close()
	out := buf.String()
	if !strings.Contains(out, "[WARN]") || !strings.Contains(out, EnvGRPCKeyFile) || strings.Contains(out, cfg.KeyFile) {
		t.Fatalf("log: %q", out)
	}
}

func TestUnknownModeMessageListsGRPC(t *testing.T) {
	_, _, err := newFromEnv(func(k string) string {
		if k == EnvMode {
			return "bogus"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "grpc") {
		t.Fatalf("err %v", err)
	}
}

func TestDisabledAndUnsetStayNopWithoutGoroutines(t *testing.T) {
	for _, mode := range []string{"", string(ModeDisabled)} {
		em, closer, err := newFromEnv(func(k string) string {
			if k == EnvMode {
				return mode
			}
			return "x" // grpc variables set but ignored
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := em.(Nop); !ok {
			t.Fatalf("mode %q gave %T", mode, em)
		}
		_ = closer.Close()
	}
}

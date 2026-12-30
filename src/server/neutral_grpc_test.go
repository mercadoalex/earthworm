package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentchannel "github.com/mercadoalex/titanops/shared/titanops-agentchannel"
	events "github.com/mercadoalex/titanops/shared/titanops-events"

	"earthworm/src/neutral"
)

// Keys and certificates are generated at run time into t.TempDir(). Nothing secret is committed.

type grpcSink struct {
	mu  sync.Mutex
	got []events.Event
	ids []events.Identity
}

func (s *grpcSink) IngestWire(_ context.Context, e events.Event, id events.Identity) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, e)
	s.ids = append(s.ids, id)
	return nil
}

func (s *grpcSink) count() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.got) }

func pemCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// grpcFixture runs the real agent channel server and returns the env of an Earthworm server
// whose certificate has the identity earthworm-system/earthworm.
func grpcFixture(t *testing.T) (map[string]string, *grpcSink) {
	t.Helper()
	dir := t.TempDir()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	issue := func(name string, tmpl *x509.Certificate) (string, string) {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
		tmpl.KeyUsage = x509.KeyUsageDigitalSignature
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		kb, _ := x509.MarshalECPrivateKey(k)
		c, kf := filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
		if err := os.WriteFile(c, pemCert(der), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
			t.Fatal(err)
		}
		return c, kf
	}
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pemCert(caDER), 0o600); err != nil {
		t.Fatal(err)
	}
	srvCert, srvKey := issue("srv", &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "srv"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, DNSNames: []string{"ingest.test"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}})
	u, _ := url.Parse("spiffe://cluster-a.titanops.local/ns/earthworm-system/sa/earthworm")
	cliCert, cliKey := issue("cli", &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "cli"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, URIs: []*url.URL{u}})

	sink := &grpcSink{}
	srv, err := agentchannel.New(agentchannel.Config{
		Policy: agentchannel.IdentityPolicy{TrustDomain: "cluster-a.titanops.local", Modules: map[agentchannel.ServiceAccount]string{
			{Namespace: "earthworm-system", Name: "earthworm"}: "earthworm",
		}},
		TLS:            agentchannel.TLSFiles{CertFile: srvCert, KeyFile: srvKey, ClientCAFile: caFile},
		ReloadInterval: -1,
		Logger:         slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}, sink)
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return map[string]string{
		neutral.EnvMode: "grpc", neutral.EnvGRPCAddress: lis.Addr().String(), neutral.EnvGRPCServerName: "ingest.test",
		neutral.EnvGRPCCertFile: cliCert, neutral.EnvGRPCKeyFile: cliKey, neutral.EnvGRPCCAFile: caFile,
	}, sink
}

func TestSetupGRPCDeliversAlertAndCoreDerivesIdentity(t *testing.T) {
	m, sink := grpcFixture(t)
	pub, err := setupNeutralEvents(func(k string) string { return m[k] })
	if err != nil || pub == nil {
		t.Fatalf("pub=%v err=%v", pub, err)
	}
	a := baseAlert()
	a.Timestamp = time.Now()
	pub.Publish(a)
	deadline := time.Now().Add(10 * time.Second)
	for sink.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	pub.Close()
	if sink.count() != 1 {
		t.Fatalf("core got %d events", sink.count())
	}
	e, id := sink.got[0], sink.ids[0]
	final := events.ApplyIdentity(e, id)
	if final.Source.Module != "earthworm" || final.TrustLevel != events.TrustChannelAuthenticated {
		t.Fatalf("core view: module %q trust %q", final.Source.Module, final.TrustLevel)
	}
	if e.Type != "earthworm.heartbeat.gap" {
		t.Fatalf("type %q", e.Type)
	}
}

func TestSetupGRPCFailsClosedNamingTheVariable(t *testing.T) {
	good, _ := grpcFixture(t)
	for _, name := range []string{neutral.EnvGRPCAddress, neutral.EnvGRPCServerName, neutral.EnvGRPCCertFile, neutral.EnvGRPCKeyFile, neutral.EnvGRPCCAFile} {
		_, err := setupNeutralEvents(func(k string) string {
			if k == name {
				return ""
			}
			return good[k]
		})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s missing: err %v", name, err)
		}
	}
	bad := filepath.Join(t.TempDir(), "no-such-ca-file")
	_, err := setupNeutralEvents(func(k string) string {
		if k == neutral.EnvGRPCCAFile {
			return bad
		}
		return good[k]
	})
	if err == nil || !strings.Contains(err.Error(), neutral.EnvGRPCCAFile) || strings.Contains(err.Error(), bad) {
		t.Fatalf("err %v", err)
	}
}

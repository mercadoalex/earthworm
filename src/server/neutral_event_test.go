package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"earthworm/src/neutral"

	events "github.com/mercadoalex/titanops/shared/titanops-events"
)

var fixedTime = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

func testMapper() neutralMapper {
	return neutralMapper{
		now:      func() time.Time { return fixedTime },
		newID:    func() string { return "0190a0a0-0000-7000-8000-000000000001" },
		instance: "earthworm-0",
	}
}

func baseAlert() Alert {
	return Alert{NodeName: "worker-1", Namespace: "kube-system", Gap: 12.5, Severity: "warning", Timestamp: fixedTime}
}

func checkAt(e events.Event) error { return events.Check(e, events.Options{Now: fixedTime}) }

func golden(t *testing.T, name string, e events.Event) {
	t.Helper()
	e.Time = e.Time.UTC()
	b, err := events.ToCloudEvent(e)
	if err != nil {
		t.Fatal(err)
	}
	_ = b
	got, err := events.MarshalCloudEvent(e)
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", name)
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("missing golden (run with UPDATE_GOLDEN=1): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("golden mismatch for %s\n got: %s\nwant: %s", name, got, want)
	}
}

func TestAlertEventGoldenWarning(t *testing.T) {
	e, err := testMapper().AlertEvent(baseAlert())
	if err != nil {
		t.Fatal(err)
	}
	if err := checkAt(e); err != nil {
		t.Fatal(err)
	}
	golden(t, "neutral_gap_warning.cloudevent.json", e)
}

func TestAlertEventGoldenCriticalWithKernelEvents(t *testing.T) {
	a := baseAlert()
	a.Severity = "critical"
	a.Gap = 61
	a.KernelEvents = []EnrichedEvent{
		{Timestamp: fixedTime.Add(-30 * time.Second), PID: 42, Comm: "kubelet", EventType: "syscall", SyscallNr: 1, LatencyNs: 900000000, SlowSyscall: true,
			FilePath: "/etc/shadow", PodName: "secret-pod"},
		{Timestamp: fixedTime.Add(-20 * time.Second), PID: 7, Comm: "java", EventType: "memory_pressure", OOMSubType: "oom_kill", KilledComm: "java"},
		{Timestamp: fixedTime.Add(-10 * time.Second), PID: 9, Comm: "curl", EventType: "network", NetEventType: "retransmit", RTTUs: 1500, SrcAddr: "10.0.0.1"},
	}
	e, err := testMapper().AlertEvent(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkAt(e); err != nil {
		t.Fatal(err)
	}
	golden(t, "neutral_gap_critical.cloudevent.json", e)
	raw, _ := events.MarshalCloudEvent(e)
	for _, leak := range []string{"/etc/shadow", "secret-pod", "10.0.0.1"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("native field %q leaked into the event", leak)
		}
	}
}

func TestSeverityMappingExhaustive(t *testing.T) {
	cases := []struct {
		in   string
		want events.Severity
		ok   bool
	}{
		{"warning", events.SeverityMedium, true},
		{"critical", events.SeverityHigh, true},
		{"", "", false}, {"info", "", false}, {"WARNING", "", false}, {"fatal", "", false}, {"high", "", false},
	}
	for _, c := range cases {
		a := baseAlert()
		a.Severity = c.in
		e, err := testMapper().AlertEvent(a)
		if (err == nil) != c.ok {
			t.Errorf("%q: err=%v", c.in, err)
			continue
		}
		if c.ok && e.Severity != c.want {
			t.Errorf("%q: got %s want %s", c.in, e.Severity, c.want)
		}
	}
}

func TestSubjectSanitation(t *testing.T) {
	m := testMapper()
	a := baseAlert()
	a.NodeName = "Bad Node!\n"
	e, err := m.AlertEvent(a)
	if err != nil {
		t.Fatal(err)
	}
	if e.Subject.Node != "" || e.Subject.Namespace != "kube-system" {
		t.Fatalf("subject %+v", e.Subject)
	}
	if e.Evidence[0].Attributes["subject_dropped"] != "node" {
		t.Fatalf("attrs %v", e.Evidence[0].Attributes)
	}
	raw, _ := events.MarshalCloudEvent(e)
	if strings.Contains(string(raw), "Bad Node") {
		t.Fatal("invalid identifier echoed")
	}

	a.Namespace = "NS_1"
	if _, err := m.AlertEvent(a); err == nil {
		t.Fatal("event with no valid subject was produced")
	}
	a.NodeName, a.Namespace = "", ""
	if _, err := m.AlertEvent(a); err == nil {
		t.Fatal("empty subject accepted")
	}
}

func TestSecretInFreeTextDropsEvent(t *testing.T) {
	a := baseAlert()
	a.KernelEvents = []EnrichedEvent{{EventType: "process", PID: 1, Comm: "password=hunter2hunter2"}}
	if _, err := testMapper().AlertEvent(a); err == nil {
		t.Fatal("event with a secret in comm was produced")
	}
	a.KernelEvents = []EnrichedEvent{{EventType: "memory_pressure", PID: 1, Comm: "x", KilledComm: "secret=abcd1234"}}
	if _, err := testMapper().AlertEvent(a); err == nil {
		t.Fatal("event with a secret in killed_comm was produced")
	}
}

// Evidence keys the secret screen rejects must be refused by the guard.
func TestRejectedEvidenceKeysAreRefused(t *testing.T) {
	for _, key := range []string{"api_token", "secret_name", "password", "credential", "authorization", "jwt"} {
		e, err := testMapper().AlertEvent(baseAlert())
		if err != nil {
			t.Fatal(err)
		}
		e.Evidence[0].Attributes[key] = "v"
		if neutral.Guard(e) == nil {
			t.Errorf("key %q passed the guard", key)
		}
	}
}

func TestKernelEvidenceBoundsAndCommTruncation(t *testing.T) {
	a := baseAlert()
	for i := 0; i < 30; i++ {
		a.KernelEvents = append(a.KernelEvents, EnrichedEvent{
			PID: uint32(i), EventType: "weird-type", Comm: strings.Repeat("é", 40) + "\x00\u200b",
		})
	}
	e, err := testMapper().AlertEvent(a)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Evidence) != 1+maxKernelEvidence {
		t.Fatalf("evidence %d", len(e.Evidence))
	}
	if e.Evidence[0].Attributes["kernel_events_total"] != "30" || e.Evidence[0].Attributes["kernel_events_included"] != "8" {
		t.Fatalf("%v", e.Evidence[0].Attributes)
	}
	// Most recent events are kept.
	if e.Evidence[len(e.Evidence)-1].Attributes["pid"] != "29" {
		t.Fatal("not the most recent events")
	}
	for _, ev := range e.Evidence[1:] {
		c := ev.Attributes["comm"]
		if len(c) > maxCommBytes || strings.ContainsAny(c, "\x00\u200b") || ev.Attributes["event_type"] != "other" {
			t.Fatalf("attrs %v", ev.Attributes)
		}
	}
	if err := checkAt(e); err != nil {
		t.Fatal(err)
	}
}

func TestEveryKernelEventTypePassesCheck(t *testing.T) {
	for typ := range kernelEventTypes {
		a := baseAlert()
		a.KernelEvents = []EnrichedEvent{{EventType: typ, PID: 3, Comm: "app", NetEventType: "reset", IOOpType: "read", OOMSubType: "oom_kill", AuditProtocol: "tcp"}}
		e, err := testMapper().AlertEvent(a)
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if err := checkAt(e); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
	}
}

func TestNeverTrustInternalAndModule(t *testing.T) {
	for _, sev := range []string{"warning", "critical"} {
		a := baseAlert()
		a.Severity = sev
		e, err := testMapper().AlertEvent(a)
		if err != nil {
			t.Fatal(err)
		}
		if e.TrustLevel != events.TrustUnauthenticated || e.TrustLevel == events.TrustInternal {
			t.Fatalf("trust %s", e.TrustLevel)
		}
		if e.Source.Module != "earthworm" || e.Type != "earthworm.heartbeat.gap" {
			t.Fatalf("%+v", e.Source)
		}
	}
}

func TestInstanceMustBeDNSName(t *testing.T) {
	if newNeutralMapper("Host Name!").instance != "" {
		t.Fatal("invalid instance kept")
	}
	if newNeutralMapper("host-1").instance != "host-1" {
		t.Fatal("valid instance dropped")
	}
}

func TestIDFailureRefusesEvent(t *testing.T) {
	m := testMapper()
	m.newID = func() string { return "" }
	if _, err := m.AlertEvent(baseAlert()); err == nil {
		t.Fatal("empty id accepted")
	}
}

func TestStaleTimestampDropsEvent(t *testing.T) {
	a := baseAlert()
	a.Timestamp = time.Now().Add(-48 * time.Hour)
	if _, err := newNeutralMapper("h").AlertEvent(a); err == nil {
		t.Fatal("event outside the replay window was produced")
	}
}

// --- wiring ---

type capture struct {
	mu sync.Mutex
	es []events.Event
}

func (c *capture) Emit(_ context.Context, e events.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.es = append(c.es, e)
	return nil
}

func TestDispatchPublishesNeutralEventAndKeepsLegacyBehavior(t *testing.T) {
	cp := &capture{}
	pub := &neutralPublisher{mapper: newNeutralMapper("h"), async: neutral.NewAsync(cp, 4, nil)}
	var ws []Alert
	d := NewAlertDispatcher("", func(a Alert) { ws = append(ws, a) })
	d.SetEventPublisher(pub)
	a := baseAlert()
	a.Timestamp = time.Now()
	d.Dispatch(a)
	pub.async.Close()
	if len(ws) != 1 || ws[0].NodeName != a.NodeName {
		t.Fatal("websocket broadcast changed")
	}
	if len(cp.es) != 1 || cp.es[0].TrustLevel == events.TrustInternal {
		t.Fatalf("events %d", len(cp.es))
	}
}

func TestDispatchBadAlertIsCountedNotEmitted(t *testing.T) {
	cp := &capture{}
	pub := &neutralPublisher{mapper: newNeutralMapper("h"), async: neutral.NewAsync(cp, 4, nil)}
	d := NewAlertDispatcher("", nil)
	d.SetEventPublisher(pub)
	a := baseAlert()
	a.Severity = "bogus"
	d.Dispatch(a)
	pub.async.Close()
	if pub.mapFailed.Load() != 1 || len(cp.es) != 0 {
		t.Fatalf("mapFailed=%d events=%d", pub.mapFailed.Load(), len(cp.es))
	}
}

func TestSetupDefaultIsDisabled(t *testing.T) {
	pub, err := setupNeutralEvents(func(string) string { return "" })
	if err != nil || pub != nil {
		t.Fatalf("pub=%v err=%v", pub, err)
	}
	d := NewAlertDispatcher("", nil)
	if d.events != nil {
		t.Fatal("dispatcher has a publisher by default")
	}
	d.Dispatch(baseAlert()) // must not panic with no publisher
}

func TestSetupUnknownModeFails(t *testing.T) {
	if _, err := setupNeutralEvents(func(k string) string {
		if k == neutral.EnvMode {
			return "bogus"
		}
		return ""
	}); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

func TestSetupDryRunWritesFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ev.jsonl")
	pub, err := setupNeutralEvents(func(k string) string {
		switch k {
		case neutral.EnvMode:
			return "dryrun"
		case neutral.EnvFile:
			return p
		}
		return ""
	})
	if err != nil || pub == nil {
		t.Fatalf("pub=%v err=%v", pub, err)
	}
	a := baseAlert()
	a.Timestamp = time.Now()
	pub.Publish(a)
	pub.async.Close()
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "earthworm.heartbeat.gap") {
		t.Fatalf("file %q", b)
	}
}

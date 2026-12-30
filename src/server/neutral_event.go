package main

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"earthworm/src/neutral"

	events "github.com/mercadoalex/titanops/shared/titanops-events"
)

// Neutral event mapping for the server Alert (heartbeat gap).
//
// Event type: earthworm.heartbeat.gap
//
// Severity mapping (native Alert.Severity to the platform scale). Any other value
// fails the conversion, there is no default:
//
//	warning  -> medium
//	critical -> high
//
// Subject: node = Alert.NodeName, namespace = Alert.Namespace. A field that is not a
// valid DNS name is dropped (never echoed) and the field name is recorded in the
// evidence attribute subject_dropped. With no valid field left the event is not made.
//
// Evidence: one "heartbeat_gap" item (gap_seconds, alert_severity, kernel_events_total,
// kernel_events_included, optional subject_dropped) and up to maxKernelEvidence
// "kernel_event" items, the most recent ones. A kernel event item carries only an
// allowlisted event_type and bounded numeric or enumerated fields. File paths, domains,
// addresses and pod names are not copied. comm is sanitized.
//
// Causal chains (CausalChain) are not mapped: OnNotReady has no production caller yet.
//
// Trust: events are built with trust_level unauthenticated and no module claim beyond the
// mapper's own source. In the grpc mode they are sent over the mTLS agent channel without any
// module or trust level claim, and the core sets both from the client certificate.

const (
	eventTypeHeartbeatGap = "earthworm.heartbeat.gap"
	maxKernelEvidence     = 8
	maxCommBytes          = 16
)

// kernelEventTypes is the allowlist for EnrichedEvent.EventType.
var kernelEventTypes = map[string]bool{
	"syscall": true, "process": true, "network": true, "filesystem_io": true,
	"memory_pressure": true, "dns_resolution": true, "cgroup_resource": true, "network_audit": true,
}

var (
	netEventKinds = map[string]bool{"retransmit": true, "reset": true, "rtt_high": true}
	ioOpKinds     = map[string]bool{"read": true, "write": true}
	oomKinds      = map[string]bool{"oom_kill": true, "alloc_failure": true}
	protocolKinds = map[string]bool{"tcp": true, "udp": true}
)

// alertSeverity maps the native severity onto the platform scale.
func alertSeverity(s string) (events.Severity, error) {
	switch s {
	case "warning":
		return events.SeverityMedium, nil
	case "critical":
		return events.SeverityHigh, nil
	}
	return "", fmt.Errorf("unknown alert severity")
}

// neutralMapper turns server output into neutral events. now and newID are injectable
// for tests.
type neutralMapper struct {
	now      func() time.Time
	newID    func() string
	instance string
}

func newNeutralMapper(instance string) neutralMapper {
	if !neutral.ValidName(instance) {
		instance = ""
	}
	return neutralMapper{now: time.Now, newID: events.NewUUIDv7, instance: instance}
}

// AlertEvent converts an Alert. It returns an error when the alert cannot be expressed
// as a valid event, and the caller must not emit then.
func (m neutralMapper) AlertEvent(a Alert) (events.Event, error) {
	sev, err := alertSeverity(a.Severity)
	if err != nil {
		return events.Event{}, err
	}
	id := m.newID()
	if id == "" {
		return events.Event{}, fmt.Errorf("cannot generate event id")
	}

	var subject events.Subject
	var dropped string
	if neutral.ValidName(a.NodeName) {
		subject.Node = a.NodeName
	} else if a.NodeName != "" {
		dropped = "node"
	}
	if neutral.ValidNamespace(a.Namespace) {
		subject.Namespace = a.Namespace
	} else if a.Namespace != "" {
		if dropped != "" {
			dropped += ","
		}
		dropped += "namespace"
	}
	if subject.IsZero() {
		return events.Event{}, fmt.Errorf("no valid subject field")
	}

	t := a.Timestamp
	if t.IsZero() {
		t = m.now()
	}

	kernel := a.KernelEvents
	if len(kernel) > maxKernelEvidence {
		kernel = kernel[len(kernel)-maxKernelEvidence:]
	}

	gap := map[string]string{
		"gap_seconds":            strconv.FormatFloat(a.Gap, 'f', 3, 64),
		"alert_severity":         a.Severity,
		"kernel_events_total":    strconv.Itoa(len(a.KernelEvents)),
		"kernel_events_included": strconv.Itoa(len(kernel)),
	}
	if dropped != "" {
		gap["subject_dropped"] = dropped
	}
	evidence := []events.Evidence{{
		Kind:       "heartbeat_gap",
		Summary:    "heartbeat gap exceeded the alert threshold",
		Attributes: gap,
	}}
	for _, k := range kernel {
		evidence = append(evidence, kernelEvidence(k))
	}

	e := events.Event{
		SchemaVersion: events.SchemaVersion,
		ID:            id,
		Time:          t.UTC(),
		Type:          eventTypeHeartbeatGap,
		Severity:      sev,
		Source:        events.Source{Module: "earthworm", Instance: m.instance},
		TrustLevel:    events.TrustUnauthenticated,
		Subject:       subject,
		Evidence:      evidence,
	}
	// Fail closed: a value the secret screen or any other rule rejects drops the event.
	if err := neutral.GuardAt(e, events.Options{Now: m.now()}); err != nil {
		return events.Event{}, fmt.Errorf("event refused: %s", neutral.Describe(err))
	}
	return e, nil
}

func kernelEvidence(k EnrichedEvent) events.Evidence {
	typ := k.EventType
	if !kernelEventTypes[typ] {
		typ = "other"
	}
	at := map[string]string{
		"event_type": typ,
		"pid":        strconv.FormatUint(uint64(k.PID), 10),
	}
	if !k.Timestamp.IsZero() {
		at["observed_at"] = k.Timestamp.UTC().Format(time.RFC3339)
	}
	if c := neutral.CleanText(k.Comm, maxCommBytes); c != "" {
		at["comm"] = c
	}
	switch typ {
	case "syscall":
		at["syscall_nr"] = strconv.FormatUint(uint64(k.SyscallNr), 10)
		at["latency_ns"] = strconv.FormatUint(k.LatencyNs, 10)
		at["slow_syscall"] = strconv.FormatBool(k.SlowSyscall)
	case "process":
		at["exit_code"] = strconv.FormatInt(int64(k.ExitCode), 10)
		at["critical_exit"] = strconv.FormatBool(k.CriticalExit)
	case "network":
		if netEventKinds[k.NetEventType] {
			at["net_event_type"] = k.NetEventType
		}
		at["rtt_us"] = strconv.FormatUint(uint64(k.RTTUs), 10)
	case "filesystem_io":
		if ioOpKinds[k.IOOpType] {
			at["io_op_type"] = k.IOOpType
		}
		at["io_latency_ns"] = strconv.FormatUint(k.IOLatencyNs, 10)
		at["slow_io"] = strconv.FormatBool(k.SlowIO)
	case "memory_pressure":
		if oomKinds[k.OOMSubType] {
			at["oom_sub_type"] = k.OOMSubType
		}
		if c := neutral.CleanText(k.KilledComm, maxCommBytes); c != "" {
			at["killed_comm"] = c
		}
	case "dns_resolution":
		at["dns_latency_ns"] = strconv.FormatUint(k.DNSLatencyNs, 10)
		at["response_code"] = strconv.FormatUint(uint64(k.ResponseCode), 10)
		at["timed_out"] = strconv.FormatBool(k.TimedOut)
	case "cgroup_resource":
		at["memory_pressure"] = strconv.FormatBool(k.MemoryPressure)
	case "network_audit":
		if protocolKinds[k.AuditProtocol] {
			at["audit_protocol"] = k.AuditProtocol
		}
		at["audit_dst_port"] = strconv.FormatUint(uint64(k.AuditDstPort), 10)
	}
	return events.Evidence{Kind: "kernel_event", Summary: "kernel event " + typ, Attributes: at}
}

// neutralPublisher maps alerts and hands the events to an async emitter.
type neutralPublisher struct {
	mapper    neutralMapper
	async     *neutral.Async
	mapFailed atomic.Uint64 // alerts that could not be expressed as a valid event
}

// Publish never blocks and never returns an error to the alert path.
func (p *neutralPublisher) Publish(a Alert) {
	e, err := p.mapper.AlertEvent(a)
	if err != nil {
		p.mapFailed.Add(1)
		log.Printf("neutral event not emitted: %v", err)
		return
	}
	p.async.Submit(e)
}

// Close stops accepting events, drains the queue and releases the emitter. It is safe
// on a nil publisher.
func (p *neutralPublisher) Close() {
	if p != nil {
		p.async.CloseTimeout(neutral.DrainTimeout)
	}
}

// setupNeutralEvents reads TITANOPS_EVENTS_* and returns the publisher, or nil when the
// mode is disabled (the default). An unknown mode or a bad HTTP setup is an error.
func setupNeutralEvents(getenv func(string) string) (*neutralPublisher, error) {
	cfg, err := neutral.ConfigFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	if cfg.Mode == neutral.ModeDisabled {
		return nil, nil
	}
	em, err := neutral.New(cfg, log.Writer())
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	return &neutralPublisher{
		mapper: newNeutralMapper(host),
		async:  neutral.NewAsync(em, neutral.DefaultQueueSize, log.Printf),
	}, nil
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"earthworm/src/kubernetes"
	"earthworm/src/neutral"
)

// Global store, config, hub, anomaly detector, alert dispatcher, and eBPF components.
var (
	store        Store
	cfg          Config
	hub          *Hub
	detector     *AnomalyDetector
	dispatcher   *AlertDispatcher
	chainBuilder *CausalChainBuilder
	predEngine   *PredictionEngine
	replayStore  *ReplayStore
	topoMap      *NetworkTopologyMap
	ebpfEnabled  bool
)

// Dummy PodInfo slice for correlation testing
var podInfos = []kubernetes.PodInfo{
	{
		PodName:      "demo-pod",
		Namespace:    "default",
		NodeName:     "node-01",
		ContainerIDs: []string{"node-01"},
		CgroupPaths:  []string{"/sys/fs/cgroup/kubepods/node-01"},
	},
}

// Request limits. A client that is allowed to write is still not allowed to exhaust memory.
const (
	maxHeartbeatBodyBytes = 64 << 10
	maxEventsBodyBytes    = 4 << 20
	maxEventsPerBatch     = 1000
)

// ebpfEventsHandler receives enriched kernel events from the agent via POST. The body is a JSON
// array of events, or a single event object.
func ebpfEventsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxEventsBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSONError(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		writeJSONError(w, "Could not read request body", http.StatusBadRequest)
		return
	}

	var events []EnrichedEvent
	if err := json.Unmarshal(body, &events); err != nil {
		var single EnrichedEvent
		if err2 := json.Unmarshal(body, &single); err2 != nil {
			writeJSONError(w, fmt.Sprintf("Invalid JSON: %s", err.Error()), http.StatusBadRequest)
			return
		}
		events = []EnrichedEvent{single}
	}
	if len(events) > maxEventsPerBatch {
		writeJSONError(w, fmt.Sprintf("Too many events in one request (max %d)", maxEventsPerBatch), http.StatusRequestEntityTooLarge)
		return
	}

	for _, event := range events {
		if err := store.SaveKernelEvent(context.Background(), event); err != nil {
			log.Printf("Failed to save kernel event: %v", err)
			continue
		}
		if hub != nil {
			hub.BroadcastEbpfEvent(event)
		}
		if predEngine != nil {
			predEngine.Analyze(event.NodeName, []EnrichedEvent{event})
		}
		if topoMap != nil && event.EventType == "network_audit" {
			topoMap.Record(event)
		}
	}

	w.WriteHeader(http.StatusCreated)
}

// networkTopologyHandler returns the current network topology as a JSON array of ConnectionRecords.
func networkTopologyHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	records := topoMap.Connections()
	if records == nil {
		records = []ConnectionRecord{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(records)
}

// heartbeatHandler receives heartbeat data via POST.
func heartbeatHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var hb Heartbeat
	r.Body = http.MaxBytesReader(w, r.Body, maxHeartbeatBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&hb); err != nil {
		writeJSONError(w, fmt.Sprintf("Invalid JSON: %s", err.Error()), http.StatusBadRequest)
		return
	}
	if err := store.Save(context.Background(), hb); err != nil {
		writeJSONError(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	// Broadcast to WebSocket clients
	if hub != nil {
		hub.BroadcastHeartbeat(hb)
	}

	// Evaluate for anomalies
	if detector != nil {
		if alert := detector.Evaluate(hb); alert != nil {
			if dispatcher != nil {
				dispatcher.Dispatch(*alert)
			}
		}
	}

	w.WriteHeader(http.StatusCreated)
}

// getHeartbeatsHandler serves heartbeat data via GET.
func getHeartbeatsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Use a wide time range to return all heartbeats
	from := time.Time{}
	to := time.Now().Add(24 * time.Hour)
	hbs, err := store.GetByTimeRange(context.Background(), from, to)
	if err != nil {
		writeJSONError(w, "Service unavailable", http.StatusServiceUnavailable)
		return
	}
	if hbs == nil {
		hbs = []Heartbeat{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(hbs)
}

// setCORS adds CORS headers only for configured origins. With no origins configured, no CORS headers
// are sent and browsers keep to the same origin. "*" must be configured explicitly.
func setCORS(next http.Handler, origins []string) http.Handler {
	allowAll := false
	allowed := map[string]bool{}
	for _, o := range origins {
		o = strings.TrimSpace(o)
		switch o {
		case "":
		case "*":
			allowAll = true
		default:
			allowed[o] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		granted := false
		switch {
		case allowAll:
			w.Header().Set("Access-Control-Allow-Origin", "*")
			granted = true
		case origin != "" && allowed[origin]:
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
			granted = true
		}
		if granted {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// newHandler builds the server's routes. Every data route requires a credential of the right role:
// agents hold "ingest" tokens and may only write, people and the dashboard hold "read" tokens and
// may only read. /healthz is the one open route and reveals nothing.
func newHandler(auth *Authenticator, cfg Config) http.Handler {
	topMux := http.NewServeMux()
	topMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	})
	topMux.Handle("/ws/heartbeats", auth.Require(RoleRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ServeWS(hub, w, r)
	})))

	apiMux := http.NewServeMux()
	apiMux.Handle("/api/heartbeat", auth.Require(RoleIngest, http.HandlerFunc(heartbeatHandler)))
	apiMux.Handle("/api/ebpf/events", auth.Require(RoleIngest, http.HandlerFunc(ebpfEventsHandler)))
	apiMux.Handle("/api/heartbeats", auth.Require(RoleRead, http.HandlerFunc(getHeartbeatsHandler)))
	apiMux.Handle("/api/network/topology", auth.Require(RoleRead, http.HandlerFunc(networkTopologyHandler)))
	apiMux.Handle("/api/replay", auth.Require(RoleRead, replayHandler(replayStore)))
	apiMux.Handle("/api/predictions/accuracy", auth.Require(RoleRead, predictionAccuracyHandler(predEngine)))
	topMux.Handle("/api/", LoggingMiddleware(setCORS(apiMux, cfg.CORSOrigins)))
	return topMux
}

// listenAddr is the address the server binds to.
func listenAddr(cfg Config) string {
	return net.JoinHostPort(cfg.BindAddr, strconv.Itoa(cfg.Port))
}

func main() {
	// CLI flags for simulation mode
	simMode := flag.Bool("sim-mode", false, "Enable simulation mode (use SimulationEngine instead of GenerateMockNodes)")
	simDuration := flag.Duration("sim-duration", 4*time.Hour, "Simulation duration (e.g. 4h, 30m)")
	simNodes := flag.Int("sim-nodes", 50, "Number of simulated nodes")
	simOutput := flag.String("sim-output", "", "Output directory for simulation data files")
	simSeed := flag.Int64("sim-seed", 0, "Random seed for simulation (0 = time-based)")
	ebpfFlag := flag.Bool("ebpf", false, "Enable eBPF kernel observability (requires Linux 5.8+ with CAP_BPF)")
	flag.Parse()

	ebpfEnabled = *ebpfFlag

	cfg = LoadConfig()

	logFile, err := os.OpenFile(cfg.LogFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		log.Fatalf("Failed to open log file: %v", err)
	}
	log.SetOutput(logFile)

	// Initialize store based on config
	switch cfg.StoreType {
	case "redis":
		store = NewRedisStore(cfg.RedisAddr)
	default:
		store = NewMemoryStore()
	}

	// Verify store connectivity
	if err := store.Ping(context.Background()); err != nil {
		log.Fatalf("Failed to connect to store: %v", err)
	}

	// Initialize WebSocket hub
	hub = NewHub()
	go hub.Run()

	// Initialize anomaly detector and alert dispatcher
	detector = NewAnomalyDetector(store, cfg.WarningThresholdS, cfg.CriticalThresholdS)
	dispatcher = NewAlertDispatcher(cfg.WebhookURL, hub.BroadcastAlert)
	// Neutral titanops events: disabled unless TITANOPS_EVENTS_MODE is set. An unknown
	// mode stops the start (fail closed).
	pub, err := setupNeutralEvents(os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Earthworm: %v\n", err)
		log.Fatalf("neutral events: %v", err)
	}
	if pub != nil {
		dispatcher.SetEventPublisher(pub)
		// Drain queued events on SIGINT or SIGTERM. Only done when events are enabled,
		// so the default shutdown behavior is unchanged.
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sigs
			pub.Close()
			os.Exit(0)
		}()
		if neutral.Mode(strings.TrimSpace(os.Getenv(neutral.EnvMode))) == neutral.ModeGRPC {
			// Nothing has connected yet: the handshake happens on the first event.
			log.Printf("Neutral events: mTLS agent channel configured")
		} else {
			log.Printf("Neutral events enabled (unauthenticated, not wired end to end until F3)")
		}
	}

	// Initialize eBPF components (causal chain builder, prediction engine, replay store)
	chainBuilder = NewCausalChainBuilder(store, hub)
	predEngine = NewPredictionEngine(store, hub)
	replayStore = NewReplayStore(store, defaultRetention)
	topoMap = NewNetworkTopologyMap(time.Duration(cfg.TopologyWindowS)*time.Second, hub)

	if ebpfEnabled {
		log.Println("eBPF kernel observability enabled")
	} else {
		log.Println("eBPF kernel observability disabled, running in mock mode")
	}

	// Authentication must be configured, or explicitly disabled on a loopback address. The server
	// never starts open by accident.
	auth, err := AuthenticatorFromEnv(os.Getenv, os.ReadFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Earthworm: %v\n", err)
		log.Fatalf("authentication: %v", err)
	}
	if auth.IsDisabled() {
		if err := AllowDisabledFor(listenAddr(cfg)); err != nil {
			fmt.Fprintf(os.Stderr, "Earthworm: %v\n", err)
			log.Fatalf("authentication: %v", err)
		}
		log.Println("WARNING: authentication is DISABLED. Anyone who can reach this address can read and inject data. Loopback development only.")
	} else {
		log.Printf("Authentication enabled: %d credentials", auth.Count())
	}

	setWSOrigins(cfg.CORSOrigins)

	// Set up HTTP routes
	handler := newHandler(auth, cfg)

	log.Printf("Earthworm server running on :%d", cfg.Port)

	var nodes []kubernetes.MockNode

	if *simMode {
		// Use SimulationEngine for realistic data generation
		simConfig := kubernetes.SimulationConfig{
			NodeCount: *simNodes,
			Duration:  *simDuration,
			Seed:      *simSeed,
			Scenarios: []kubernetes.ScenarioConfig{
				{
					Type:             "rolling_deployment",
					TriggerAt:        30 * time.Minute,
					NodeCount:        5,
					StaggerInterval:  30 * time.Second,
					ReplacementDelay: 15 * time.Second,
				},
			},
		}

		engine, err := kubernetes.NewSimulationEngine(simConfig)
		if err != nil {
			log.Fatalf("Failed to create simulation engine: %v", err)
		}

		fmt.Printf("Running simulation: %d nodes, %v duration, seed=%d\n", *simNodes, *simDuration, *simSeed)
		result, err := engine.Run()
		if err != nil {
			log.Fatalf("Simulation failed: %v", err)
		}

		fmt.Printf("Simulation complete: %d leases, %d eBPF events, %d files\n",
			result.Stats.TotalLeases, result.Stats.TotalEbpfEvents, len(result.LeaseFiles))

		// Write output files if output directory specified
		if *simOutput != "" {
			if err := kubernetes.WriteSimulationOutput(result, *simOutput); err != nil {
				log.Fatalf("Failed to write simulation output: %v", err)
			}
			fmt.Printf("Simulation output written to %s\n", *simOutput)
		}

		// Create mock nodes from simulation for live broadcast
		nodes = make([]kubernetes.MockNode, 0, result.Stats.TotalNodes)
		for i := 0; i < result.Stats.TotalNodes && i < *simNodes; i++ {
			nodes = append(nodes, kubernetes.MockNode{
				Name:      fmt.Sprintf("node-%03d", i),
				Status:    "Ready",
				LastLease: time.Now(),
			})
		}
	} else {
		// Generate 50 mock nodes (original behavior)
		nodes = kubernetes.GenerateMockNodes()

		// Simulate eBPF activity and print correlation results
		kubernetes.SimulateEBPFActivity(nodes, podInfos)

		// Print summary of generated nodes
		fmt.Println("\nSummary of mock nodes:")
		for _, node := range nodes {
			fmt.Printf("Node: %s, LastLease: %v, Status: %s\n", node.Name, node.LastLease.Format("15:04:05"), node.Status)
		}
	}

	// Start live heartbeat simulation — broadcasts a heartbeat from a random node every 3 seconds
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			idx := time.Now().UnixNano() % int64(len(nodes))
			node := nodes[idx]
			hb := Heartbeat{
				NodeName:  node.Name,
				Namespace: "default",
				Timestamp: time.Now(),
				Status:    node.Status,
			}
			_ = store.Save(context.Background(), hb)
			if hub != nil {
				hub.BroadcastHeartbeat(hb)
			}
			if detector != nil {
				if alert := detector.Evaluate(hb); alert != nil {
					if dispatcher != nil {
						dispatcher.Dispatch(*alert)
					}
				}
			}
		}
	}()

	fmt.Printf("\nServer running on :%d — broadcasting live heartbeats every 3s\n", cfg.Port)
	log.Fatal(http.ListenAndServe(listenAddr(cfg), handler))
}

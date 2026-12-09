package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

func main() {
	// CLI flags
	serverURL := flag.String("server-url", envOr("EARTHWORM_SERVER_URL", "http://localhost:8080"), "Earthworm server URL for event forwarding (env EARTHWORM_SERVER_URL)")
	tokenFile := flag.String("token-file", os.Getenv("EARTHWORM_AGENT_TOKEN_FILE"), "File holding the ingest token the server requires (env EARTHWORM_AGENT_TOKEN_FILE)")
	pollInterval := flag.Duration("poll-interval", 100*time.Millisecond, "Ring buffer poll interval")
	ringBufferSize := flag.Int("ring-buffer-size", 256, "Ring buffer size in KB")
	cgroupRefresh := flag.Duration("cgroup-refresh", 30*time.Second, "Cgroup-to-pod cache refresh interval")
	nodeName := flag.String("node-name", "", "Node name (defaults to hostname)")
	kubeletURL := flag.String("kubelet-url", "http://localhost:10255", "Kubelet API URL for cgroup resolution")
	flag.Parse()

	if *nodeName == "" {
		hostname, err := os.Hostname()
		if err != nil {
			log.Fatalf("failed to get hostname: %v", err)
		}
		*nodeName = hostname
	}

	token, err := loadToken(*tokenFile)
	if err != nil {
		log.Fatalf("ingest token: %v", err)
	}
	if token == "" {
		log.Println("WARNING: no ingest token configured; the server will reject these events unless its authentication is disabled")
	}
	if msg := clearTextWarning(*serverURL, token); msg != "" {
		log.Println("WARNING: " + msg)
	}

	log.Printf("Earthworm agent starting on node %s", *nodeName)
	log.Printf("  server-url:       %s", *serverURL)
	log.Printf("  poll-interval:    %v", *pollInterval)
	log.Printf("  ring-buffer-size: %d KB", *ringBufferSize)
	log.Printf("  cgroup-refresh:   %v", *cgroupRefresh)

	// Set up context with signal handling for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// Initialize components
	resolver := NewCgroupResolver(*nodeName, *kubeletURL, *cgroupRefresh)
	eventCh := make(chan EnrichedEvent, 1024)
	pm := NewProbeManager(resolver, eventCh, *pollInterval)

	loader := NewBPFLoader()
	if err := loader.Load(); err != nil {
		log.Printf("BPF loader failed (continuing without eBPF): %v", err)
	} else {
		log.Println("BPF programs loaded successfully")
	}

	// Start background goroutines
	var wg sync.WaitGroup

	// Cgroup resolver refresh loop
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := resolver.StartRefresh(ctx); err != nil && ctx.Err() == nil {
			log.Printf("CgroupResolver error: %v", err)
		}
	}()

	// Probe manager polling loop
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := pm.Start(ctx); err != nil && ctx.Err() == nil {
			log.Printf("ProbeManager error: %v", err)
		}
	}()

	// Event forwarder — batches events and sends to server via HTTP POST
	wg.Add(1)
	go func() {
		defer wg.Done()
		forwardEvents(ctx, *serverURL, token, eventCh)
	}()

	// Wait for shutdown signal
	select {
	case sig := <-sigCh:
		log.Printf("Received signal %v, shutting down...", sig)
	case <-ctx.Done():
	}

	// Graceful shutdown with 5-second timeout
	cancel()

	shutdownDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(shutdownDone)
	}()

	select {
	case <-shutdownDone:
		log.Println("All goroutines stopped")
	case <-time.After(5 * time.Second):
		log.Println("Shutdown timeout exceeded, forcing exit")
	}

	// Clean up BPF resources
	if err := loader.Close(); err != nil {
		log.Printf("BPF loader cleanup error: %v", err)
	}

	log.Println("Earthworm agent stopped")
}

// forwardEvents batches enriched events and sends them to the server.
func forwardEvents(ctx context.Context, serverURL, token string, eventCh <-chan EnrichedEvent) {
	client := newSendClient()
	batchSize := 100
	flushInterval := 1 * time.Second

	var batch []EnrichedEvent
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Flush remaining events
			if len(batch) > 0 {
				sendBatch(client, serverURL, token, batch)
			}
			return

		case evt := <-eventCh:
			batch = append(batch, evt)
			if len(batch) >= batchSize {
				sendBatch(client, serverURL, token, batch)
				batch = batch[:0]
			}

		case <-ticker.C:
			if len(batch) > 0 {
				sendBatch(client, serverURL, token, batch)
				batch = batch[:0]
			}
		}
	}
}

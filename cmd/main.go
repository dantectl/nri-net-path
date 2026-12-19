package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/newrelic/infra-integrations-sdk/v4/integration"
	"github.com/newrelic/infra-integrations-sdk/v4/log"

	"github.com/newrelic/nri-net-path/pkg/asn"
	"github.com/newrelic/nri-net-path/pkg/config"
	"github.com/newrelic/nri-net-path/pkg/eventapi"
	"github.com/newrelic/nri-net-path/pkg/geoip"
	"github.com/newrelic/nri-net-path/pkg/metrics"
	"github.com/newrelic/nri-net-path/pkg/tracer"
)

const (
	IntegrationName    = "com.newrelic.labs.net-path"
	IntegrationVersion = "0.1.1"
	EntityType         = "network-path"
)

// Exit codes for different error scenarios
const (
	ExitSuccess       = 0
	ErrNewIntegration = 1
	ErrConfig         = 2
	ErrLoadTargets    = 3
	ErrNewTracer      = 4
	ErrTrace          = 5
	ErrPublish        = 6
)

func main() {
	// Create integration
	i, err := integration.New(IntegrationName, IntegrationVersion)
	if err != nil {
		log.Error("Error creating integration: %v", err)
		os.Exit(ErrNewIntegration)
	}

	// Load configuration from env
	cfg := config.LoadFromEnv()

	// Load targets from file
	if err := cfg.LoadTargets(); err != nil {
		log.Error("Error loading targets: %v", err)
		os.Exit(ErrLoadTargets)
	}

	// Validate configuration
	if err := cfg.Validate(); err != nil {
		log.Error("Configuration error: %v", err)
		os.Exit(ErrConfig)
	}

	log.Debug("Loaded %d targets from %s", len(cfg.Targets), cfg.TargetsFile)

	// Create tracer
	t, err := tracer.New(cfg)
	if err != nil {
		log.Error("Error creating tracer: %v", err)
		os.Exit(ErrNewTracer)
	}

	// Create http client for IP lookups
	var geoClient *geoip.Client
	if cfg.GeoIPEnabled {
		geoClient = geoip.NewClient(geoip.ClientConfig{
			Enabled:        cfg.GeoIPEnabled,
			BatchSize:      100,
			RateLimitDelay: 5 * time.Second,
		})
	}

	// Create context with timeout based on expected trace duration
	// Each target can take up to MaxHops * Timeout, plus some buffer
	timeout := time.Duration(len(cfg.Targets)) * cfg.Timeout * time.Duration(cfg.MaxHops) / time.Duration(cfg.Concurrency)
	if timeout < 2*time.Minute {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Perform traces to all targets
	log.Debug("Starting network path traces for %d targets", len(cfg.Targets))
	results, err := t.TraceAll(ctx)
	if err != nil {
		log.Error("Error performing traces: %v", err)
		os.Exit(ErrTrace)
	}

	log.Debug("Completed %d traces", len(results))

	// Collect all IPs for geolocation lookup
	var geoData map[string]*geoip.GeoIPResult
	if geoClient != nil {
		ips := tracer.GetHopIPs(results)
		log.Debug("Looking up geolocation for %d unique IPs", len(ips))
		geoData, err = geoClient.LookupIPs(ips)
		if err != nil {
			log.Warn("GeoIP lookup failed: %v", err)
			geoData = make(map[string]*geoip.GeoIPResult)
		}
	} else {
		geoData = make(map[string]*geoip.GeoIPResult)
	}

	// Create entity for network path monitoring
	entity, err := i.NewEntity("network-path-monitor", EntityType, "Network Path Monitor")
	if err != nil {
		log.Error("Error creating entity: %v", err)
		os.Exit(ErrNewIntegration)
	}

	entity.SetIgnoreEntity(true)

	// Convert trace results to events (with shared traceId for correlation)
	converter := metrics.NewConverter()
	if cfg.ASNDatabase != "" {
		if db, err := asn.Open(cfg.ASNDatabase); err != nil {
			log.Warn("ASN database %s: %v (continuing without ASNs)", cfg.ASNDatabase, err)
		} else {
			defer db.Close()
			converter.SetASN(db)
		}
	}
	log.Debug("Using trace ID: %s", converter.GetTraceID())

	for _, result := range results {
		if result == nil {
			continue
		}

		// Add path-level event (NetworkPathSample)
		if err := converter.ConvertPathMetrics(entity, result, geoData); err != nil {
			log.Warn("Error converting path event for %s: %v", result.TargetHost, err)
		}

		// Add hop-level events (NetworkPathHopSample)
		if err := converter.ConvertHopMetrics(entity, result, geoData); err != nil {
			log.Warn("Error converting hop events for %s: %v", result.TargetHost, err)
		}

		// Per-router events (NetworkPathResponderSample), one per router per hop
		converter.ConvertResponderMetrics(entity, result)
	}

	// Add entity to integration
	i.AddEntity(entity)

	// Standalone mode (no infrastructure agent, e.g. on a Mac): send events
	// straight to the Event API instead of printing them for the agent.
	if apiCfg, ok, err := eventapi.FromEnv(); err != nil {
		log.Error("Event API configuration: %v", err)
		os.Exit(ErrConfig)
	} else if ok {
		host, _ := os.Hostname()
		extra := map[string]interface{}{"hostname": host, "integrationName": IntegrationName, "integrationVersion": IntegrationVersion}
		if err := eventapi.Post(apiCfg, entity.Events, extra); err != nil {
			log.Error("Error sending events to the Event API: %v", err)
			os.Exit(ErrPublish)
		}
		fmt.Printf("%s sent %d events for %d targets\n", time.Now().Format(time.RFC3339), len(entity.Events), len(results))
		return
	}

	// Publish events
	if err := i.Publish(); err != nil {
		log.Error("Error publishing events: %v", err)
		os.Exit(ErrPublish)
	}

	log.Debug("Successfully published network path events")
}

// Package metrics provides event conversion for the nri-net-path integration.
package metrics

import (
	"fmt"
	"math"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/newrelic/infra-integrations-sdk/v4/data/event"
	"github.com/newrelic/infra-integrations-sdk/v4/integration"

	"github.com/newrelic/nri-net-path/pkg/asn"
	"github.com/newrelic/nri-net-path/pkg/geoip"
	"github.com/newrelic/nri-net-path/pkg/tracer"
)

const (
	// Event categories
	NetworkPathEventCategory    = "network"
	NetworkPathHopEventCategory = "network"

	// Event summaries (types)
	NetworkPathSummary    = "NetworkPathSample"
	NetworkPathHopSummary = "NetworkPathHopSample"
)

// roundFloat rounds a float64 to 2 decimal places.
func roundFloat(val float64) float64 {
	return math.Round(val*100) / 100
}

// Converter handles conversion of trace results to New Relic events.
type Converter struct {
	// traceID is a unique identifier for this execution run
	traceID string
	// asn is an optional local ASN database (nil: no ASN attributes unless GeoIP adds them)
	asn *asn.DB
}

// SetASN gives the converter a local ASN database for hop and destination ASNs.
func (c *Converter) SetASN(db *asn.DB) { c.asn = db }

// NewConverter creates a new event converter with a unique trace ID.
func NewConverter() *Converter {
	return &Converter{
		traceID: uuid.New().String(),
	}
}

// GetTraceID returns the unique trace ID for this converter instance.
func (c *Converter) GetTraceID() string {
	return c.traceID
}

// ConvertPathMetrics converts a TraceResult to NetworkPathSample events.
func (c *Converter) ConvertPathMetrics(entity *integration.Entity, result *tracer.TraceResult, geoData map[string]*geoip.GeoIPResult) error {
	now := time.Now()

	// Create the NetworkPathSample event
	e, err := event.New(now, NetworkPathSummary, NetworkPathEventCategory)
	if err != nil {
		return fmt.Errorf("failed to create event: %w", err)
	}

	// Add trace ID to link path and hop data
	e.AddAttribute("traceId", c.traceID)

	// Path reachability and completion status
	reachable := 0
	if result.Reachable {
		reachable = 1
	}
	traceCompleted := 0
	if result.TraceCompleted {
		traceCompleted = 1
	}

	// Add path-level attributes
	e.AddAttribute("reachable", reachable)
	e.AddAttribute("traceCompleted", traceCompleted)
	e.AddAttribute("totalHops", result.TotalHops)
	e.AddAttribute("reachableHops", result.ReachableHops)
	e.AddAttribute("avgLatencyMs", roundFloat(result.AvgLatency))
	e.AddAttribute("maxLatencyMs", roundFloat(result.MaxLatency))
	e.AddAttribute("minLatencyMs", roundFloat(result.MinLatency))
	e.AddAttribute("avgJitterMs", roundFloat(result.AvgJitter))
	e.AddAttribute("maxJitterMs", roundFloat(result.MaxJitter))
	e.AddAttribute("minJitterMs", roundFloat(result.MinJitter))
	e.AddAttribute("packetLossPercent", roundFloat(result.OverallLoss))
	e.AddAttribute("traceDurationMs", roundFloat(result.Duration))
	e.AddAttribute("destLossPercent", roundFloat(result.DestLoss))
	if result.DestLatency > 0 {
		e.AddAttribute("destLatencyMs", roundFloat(result.DestLatency))
		e.AddAttribute("destJitterMs", roundFloat(result.DestJitter))
	}
	if result.Tracer != "" {
		e.AddAttribute("tracer", result.Tracer)
	}
	if result.ProbesPerHop > 0 {
		e.AddAttribute("probesPerHop", result.ProbesPerHop)
	}
	if result.RouteHash != "" {
		e.AddAttribute("routeHash", result.RouteHash)
	}
	if result.Multipath {
		e.AddAttribute("multipath", 1)
		e.AddAttribute("multipathFlows", result.MultipathFlows)
		e.AddAttribute("routesFound", result.RoutesFound)
		e.AddAttribute("ecmpHops", result.ECMPHops)
		e.AddAttribute("maxPathWidth", result.MaxPathWidth)
	}
	if _, geo := geoData[result.TargetIP]; !geo {
		if a, ok := c.asn.Lookup(result.TargetIP); ok {
			e.AddAttribute("destinationAsn", fmt.Sprint(a.Number))
			e.AddAttribute("destinationAsName", a.Org)
		}
	}

	// Add target/source dimensions
	e.AddAttribute("targetHost", result.TargetHost)
	e.AddAttribute("targetName", result.TargetName)
	e.AddAttribute("targetIp", result.TargetIP)
	e.AddAttribute("sourceIp", result.SourceIP)
	e.AddAttribute("protocol", result.Protocol)

	if result.Port > 0 {
		e.AddAttribute("port", result.Port)
	}

	if result.SourceHost != "" {
		e.AddAttribute("sourceHost", result.SourceHost)
	}

	if result.PathChangeHash != "" {
		e.AddAttribute("pathHash", result.PathChangeHash)
	}

	if result.Error != "" {
		e.AddAttribute("error", result.Error)
	}

	// Add destination geo data if available
	if geoInfo, ok := geoData[result.TargetIP]; ok && geoInfo.IsSuccess() {
		if geoInfo.Country != "" {
			e.AddAttribute("destinationCountry", geoInfo.Country)
		}
		if geoInfo.CountryCode != "" {
			e.AddAttribute("destinationCountryCode", geoInfo.CountryCode)
		}
		if geoInfo.City != "" {
			e.AddAttribute("destinationCity", geoInfo.City)
		}
		if geoInfo.ISP != "" {
			e.AddAttribute("destinationIsp", geoInfo.ISP)
		}
		if geoInfo.AS != "" {
			e.AddAttribute("destinationAsn", geoInfo.AS)
		}
		if geoInfo.ASName != "" {
			e.AddAttribute("destinationAsName", geoInfo.ASName)
		}
		if geoInfo.Lat != 0 || geoInfo.Lon != 0 {
			e.AddAttribute("destinationLat", geoInfo.Lat)
			e.AddAttribute("destinationLon", geoInfo.Lon)
		}
	}

	// Add custom tags
	for key, value := range result.Tags {
		e.AddAttribute("tag."+key, value)
	}

	entity.AddEvent(e)
	return nil
}

// ConvertHopMetrics converts hop results to NetworkPathHopSample events.
func (c *Converter) ConvertHopMetrics(entity *integration.Entity, result *tracer.TraceResult, geoData map[string]*geoip.GeoIPResult) error {
	now := time.Now()

	for _, hop := range result.Hops {
		// Create an event for each hop
		e, err := event.New(now, NetworkPathHopSummary, NetworkPathHopEventCategory)
		if err != nil {
			continue
		}

		// Add trace ID to link with path data
		e.AddAttribute("traceId", c.traceID)

		// Add hop metrics
		e.AddAttribute("avgLatencyMs", roundFloat(hop.AvgLatency))   // "avg" in mtr
		e.AddAttribute("minLatencyMs", roundFloat(hop.MinLatency))   // "best" in mtr
		e.AddAttribute("maxLatencyMs", roundFloat(hop.MaxLatency))   // "worst" in mtr
		e.AddAttribute("lastLatencyMs", roundFloat(hop.LastLatency)) // "last" in mtr
		e.AddAttribute("stddevMs", roundFloat(hop.StdDev))           // "stddev" in mtr
		e.AddAttribute("jitterMs", roundFloat(hop.Jitter))           // calculated jitter
		e.AddAttribute("packetLossPercent", roundFloat(hop.PacketLoss))
		e.AddAttribute("probesSent", hop.ProbesSent)
		e.AddAttribute("probesReceived", hop.ProbesReceived)

		// Add path context dimensions
		e.AddAttribute("targetHost", result.TargetHost)
		e.AddAttribute("targetName", result.TargetName)
		e.AddAttribute("targetIp", result.TargetIP)
		e.AddAttribute("sourceIp", result.SourceIP)
		e.AddAttribute("protocol", result.Protocol)

		// Hop-specific dimensions
		e.AddAttribute("hopNumber", hop.HopNumber)
		e.AddAttribute("hopIp", hop.IPAddress)
		if len(hop.Responders) > 0 {
			e.AddAttribute("responderCount", len(hop.Responders))
			e.AddAttribute("responders", strings.Join(hop.Responders, ","))
		}
		if hop.MultipathProbes > 0 {
			e.AddAttribute("multipathProbes", hop.MultipathProbes)
			e.AddAttribute("multipathReplies", hop.MultipathReplies)
		}
		if _, geo := geoData[hop.IPAddress]; !geo {
			if a, ok := c.asn.Lookup(hop.IPAddress); ok {
				e.AddAttribute("hopAsn", fmt.Sprint(a.Number))
				e.AddAttribute("hopAsName", a.Org)
			}
		}
		if hop.ProbesReceived > 1 {
			e.AddAttribute("packetJitterMs", roundFloat(hop.PacketJitter))
			e.AddAttribute("packetJitterMaxMs", roundFloat(hop.PacketJitterMax))
		}

		if hop.Hostname != "" {
			e.AddAttribute("hopHostname", hop.Hostname)
		}

		e.AddAttribute("isDestination", hop.IsDestination)
		e.AddAttribute("isTimeout", hop.IsTimeout)

		// Check if private IP
		e.AddAttribute("hopIsPrivate", isPrivateIP(hop.IPAddress))

		// Add geolocation data for this hop
		if geoInfo, ok := geoData[hop.IPAddress]; ok && geoInfo.IsSuccess() {
			if geoInfo.Country != "" {
				e.AddAttribute("hopCountry", geoInfo.Country)
			}
			if geoInfo.CountryCode != "" {
				e.AddAttribute("hopCountryCode", geoInfo.CountryCode)
			}
			if geoInfo.RegionName != "" {
				e.AddAttribute("hopRegion", geoInfo.RegionName)
			}
			if geoInfo.City != "" {
				e.AddAttribute("hopCity", geoInfo.City)
			}
			if geoInfo.ISP != "" {
				e.AddAttribute("hopIsp", geoInfo.ISP)
			}
			if geoInfo.Org != "" {
				e.AddAttribute("hopOrganization", geoInfo.Org)
			}
			if geoInfo.AS != "" {
				e.AddAttribute("hopAsn", geoInfo.AS)
			}
			if geoInfo.ASName != "" {
				e.AddAttribute("hopAsName", geoInfo.ASName)
			}
			if geoInfo.Lat != 0 || geoInfo.Lon != 0 {
				e.AddAttribute("hopLat", geoInfo.Lat)
				e.AddAttribute("hopLon", geoInfo.Lon)
			}
		}

		// Add custom tags
		for key, value := range result.Tags {
			e.AddAttribute("tag."+key, value)
		}

		entity.AddEvent(e)
	}

	return nil
}

// isPrivateIP checks if the given IP address is in a private range.
func isPrivateIP(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

// NetworkPathResponderSummary is one router at one hop: load-balanced hops get one event per router.
const NetworkPathResponderSummary = "NetworkPathResponderSample"

// ConvertResponderMetrics adds a NetworkPathResponderSample per router per hop (replies, share, latency).
func (c *Converter) ConvertResponderMetrics(entity *integration.Entity, result *tracer.TraceResult) {
	now := time.Now()
	for _, hop := range result.Hops {
		for _, r := range hop.ResponderStats {
			e, err := event.New(now, NetworkPathResponderSummary, NetworkPathHopEventCategory)
			if err != nil {
				continue
			}
			e.AddAttribute("traceId", c.traceID)
			e.AddAttribute("targetName", result.TargetName)
			e.AddAttribute("targetHost", result.TargetHost)
			e.AddAttribute("targetIp", result.TargetIP)
			e.AddAttribute("hopNumber", hop.HopNumber)
			e.AddAttribute("routerIp", r.IP)
			e.AddAttribute("routers", len(hop.ResponderStats))
			e.AddAttribute("replies", r.Replies)
			e.AddAttribute("flows", r.Flows)
			e.AddAttribute("share", roundFloat(r.Share*100))
			e.AddAttribute("avgLatencyMs", roundFloat(r.AvgLatency))
			e.AddAttribute("minLatencyMs", roundFloat(r.MinLatency))
			e.AddAttribute("maxLatencyMs", roundFloat(r.MaxLatency))
			e.AddAttribute("stddevMs", roundFloat(r.StdDev))
			e.AddAttribute("isDestination", r.IP == result.TargetIP)
			if a, ok := c.asn.Lookup(r.IP); ok {
				e.AddAttribute("routerAsn", fmt.Sprint(a.Number))
				e.AddAttribute("routerAsName", a.Org)
			}
			for key, value := range result.Tags {
				e.AddAttribute("tag."+key, value)
			}
			entity.AddEvent(e)
		}
	}
}

package tracer

import (
	"context"
	"fmt"
	"math"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	gomtr "github.com/smuzoey/go-mtr"

	"github.com/newrelic/nri-net-path/pkg/config"
)

// HopResult represents the metrics for a single hop in the network path.
type HopResult struct {
	// HopNumber is the position in the path (1-indexed).
	HopNumber int `json:"hop_number"`

	// IPAddress is the IP address of this hop.
	IPAddress string `json:"ip_address"`

	// Hostname is the resolved hostname (if available).
	Hostname string `json:"hostname,omitempty"`

	// Latency metrics in milliseconds.
	AvgLatency  float64 `json:"avg_latency_ms"`
	MinLatency  float64 `json:"min_latency_ms"`  // "best" in mtr
	MaxLatency  float64 `json:"max_latency_ms"`  // "worst" in mtr
	LastLatency float64 `json:"last_latency_ms"` // most recent probe RTT

	// StdDev is the standard deviation of latency in milliseconds.
	StdDev float64 `json:"stddev_ms"`

	// Jitter is the variation in latency (stddev-based) in milliseconds.
	Jitter float64 `json:"jitter_ms"`

	// PacketLoss is the percentage of packets lost (0-100).
	PacketLoss float64 `json:"packet_loss_pct"`

	// ProbesSent is the number of probes sent to this hop.
	ProbesSent int `json:"probes_sent"`

	// ProbesReceived is the number of responses received from this hop.
	ProbesReceived int `json:"probes_received"`

	// IsDestination indicates if this is the final destination.
	IsDestination bool `json:"is_destination"`

	// IsTimeout indicates if all probes to this hop timed out.
	IsTimeout bool `json:"is_timeout"`

	// Responders lists every IP that answered at this TTL, most frequent first
	// (more than one on load-balanced paths). Set by the unprivileged tracer.
	Responders []string `json:"responders,omitempty"`

	// PacketJitter / PacketJitterMax are mtr's Javg / Jmax: the mean and largest
	// change in RTT between consecutive replies from this hop, in milliseconds.
	PacketJitter    float64 `json:"packet_jitter_ms,omitempty"`
	PacketJitterMax float64 `json:"packet_jitter_max_ms,omitempty"`

	// ResponderStats breaks the hop down per router (load-balanced hops have several).
	ResponderStats []ResponderStat `json:"responder_stats,omitempty"`

	// Multipath pass (UDP flows): probes sent and replies at this TTL.
	MultipathProbes  int `json:"multipath_probes,omitempty"`
	MultipathReplies int `json:"multipath_replies,omitempty"`
}

// ResponderStat is one router's share of a hop: replies, latency, and how many multipath flows used it.
type ResponderStat struct {
	IP         string  `json:"ip"`
	Replies    int     `json:"replies"`
	Flows      int     `json:"flows,omitempty"`
	Share      float64 `json:"share"`
	AvgLatency float64 `json:"avg_latency_ms"`
	MinLatency float64 `json:"min_latency_ms"`
	MaxLatency float64 `json:"max_latency_ms"`
	StdDev     float64 `json:"stddev_ms"`
	samples    []float64
}

func (s *ResponderStat) add(rtt float64) {
	s.samples = append(s.samples, rtt)
	s.Replies++
	if rtt < s.MinLatency || s.Replies == 1 {
		s.MinLatency = rtt
	}
	if rtt > s.MaxLatency {
		s.MaxLatency = rtt
	}
}

// finishResponderStats fills averages, standard deviations and each router's share of the hop's replies.
func finishResponderStats(h *HopResult) {
	total := 0
	for _, s := range h.ResponderStats {
		total += s.Replies
	}
	for i := range h.ResponderStats {
		s := &h.ResponderStats[i]
		if len(s.samples) > 0 {
			var sum float64
			for _, v := range s.samples {
				sum += v
			}
			s.AvgLatency = sum / float64(len(s.samples))
			if len(s.samples) > 1 {
				var v float64
				for _, x := range s.samples {
					v += (x - s.AvgLatency) * (x - s.AvgLatency)
				}
				s.StdDev = math.Sqrt(v / float64(len(s.samples)-1))
			}
		}
		if total > 0 {
			s.Share = float64(s.Replies) / float64(total)
		}
	}
}

// TraceResult represents the complete result of tracing a network path.
type TraceResult struct {
	// Target information.
	TargetHost string `json:"target_host"`
	TargetName string `json:"target_name"`
	TargetIP   string `json:"target_ip"`

	// Source information.
	SourceIP   string `json:"source_ip"`
	SourceHost string `json:"source_host,omitempty"`

	// Protocol used for probing.
	Protocol string `json:"protocol"`
	Port     int    `json:"port,omitempty"`

	// Trace metadata.
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	Duration  float64   `json:"duration_ms"`

	// Hops contains the individual hop results.
	Hops []HopResult `json:"hops"`

	// Aggregated metrics.
	TotalHops      int     `json:"total_hops"`
	ReachableHops  int     `json:"reachable_hops"`
	Reachable      bool    `json:"reachable"`
	TraceCompleted bool    `json:"trace_completed"`
	OverallLoss    float64 `json:"overall_packet_loss_pct"`
	AvgLatency     float64 `json:"avg_latency_ms"`
	MaxLatency     float64 `json:"max_latency_ms"`
	MinLatency     float64 `json:"min_latency_ms"`
	AvgJitter      float64 `json:"avg_jitter_ms"`
	MaxJitter      float64 `json:"max_jitter_ms"`
	MinJitter      float64 `json:"min_jitter_ms"`
	PathChangeHash string  `json:"path_change_hash,omitempty"`

	// Destination-hop measurements (what a user of the target experiences).
	DestLatency float64 `json:"dest_latency_ms,omitempty"`
	DestLoss    float64 `json:"dest_packet_loss_pct"`
	DestJitter  float64 `json:"dest_jitter_ms,omitempty"`

	// Tracer names the probe engine: icmp-dgram, go-mtr or tcp.
	Tracer       string `json:"tracer,omitempty"`
	ProbesPerHop int    `json:"probes_per_hop,omitempty"`

	// RouteHash is the path as each hop's set of routers (sorted, silent hops left out), so load
	// balancing and routers that only sometimes answer don't count as a route change.
	RouteHash string `json:"route_hash,omitempty"`

	// Multipath pass results (when enabled for the target).
	Multipath      bool `json:"multipath,omitempty"`
	MultipathFlows int  `json:"multipath_flows,omitempty"`
	RoutesFound    int  `json:"routes_found,omitempty"`
	ECMPHops       int  `json:"ecmp_hops,omitempty"`
	MaxPathWidth   int  `json:"max_path_width,omitempty"`

	// Custom tags from configuration.
	Tags map[string]string `json:"tags,omitempty"`

	// Error if the trace failed.
	Error string `json:"error,omitempty"`
}

// Tracer performs network path traces.
type Tracer struct {
	config  *config.Config
	srcAddr string
}

// New creates a new Tracer instance.
func New(cfg *config.Config) (*Tracer, error) {
	return &Tracer{
		config:  cfg,
		srcAddr: getOutboundIP(),
	}, nil
}

// getOutboundIP finds the preferred outbound IP address.
// Returns the IP address as a string, or "0.0.0.0" if it cannot be determined to populate sourceIp
func getOutboundIP() string {
	ip := gomtr.GetOutbondIP()
	if ip != "" {
		return ip
	}

	// Fallback method (if host has multiple IPs, this selects the IP that would make outbound connections to 8.8.8.8))
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return "0.0.0.0"
	}
	defer conn.Close()

	localAddr := conn.LocalAddr().(*net.UDPAddr)
	return localAddr.IP.String()
}

// TraceTarget performs a trace to a single target.
func (t *Tracer) TraceTarget(ctx context.Context, target *config.Target) (*TraceResult, error) {
	startTime := time.Now()

	result := &TraceResult{
		TargetHost: target.Host,
		TargetName: target.GetName(),
		SourceIP:   t.srcAddr,
		Protocol:   target.GetProtocol(),
		Port:       target.Port,
		StartTime:  startTime,
		Tags:       target.Tags,
		Hops:       make([]HopResult, 0),
	}

	// Resolve source hostname
	if names, err := net.LookupAddr(t.srcAddr); err == nil && len(names) > 0 {
		result.SourceHost = names[0]
	}

	// Resolve target IP
	targetIP, err := resolveHost(target.Host)
	if err != nil {
		result.Error = fmt.Sprintf("failed to resolve target: %v", err)
		result.EndTime = time.Now()
		result.Duration = float64(result.EndTime.Sub(startTime).Milliseconds())
		return result, nil
	}
	result.TargetIP = targetIP

	// TCP targets use our native TCP SYN traceroute (go-mtr's TCP path is a no-op).
	if target.GetProtocol() == "tcp" {
		result.Tracer = "tcp"
		hops, reachable, tcpErr := t.traceTCP(ctx, targetIP, target)
		if tcpErr != nil {
			result.Error = tcpErr.Error()
		} else {
			result.Hops = hops
			result.Reachable = reachable
			result.TraceCompleted = reachable
			aggregateHops(result)
		}
		if len(result.Hops) == 0 && result.Error == "" {
			result.Error = "TCP trace returned no hops - possible causes: insufficient permissions (requires CAP_NET_RAW), firewall blocking probes, or network issue"
		}
		result.EndTime = time.Now()
		result.Duration = float64(result.EndTime.Sub(startTime).Milliseconds())
		return result, nil
	}

	// ICMP on macOS: unprivileged mtr-style tracer (no root, no raw sockets).
	if target.GetProtocol() == "icmp" && UseICMPDgram() {
		cycles := t.config.GetEffectiveRetries(target)
		result.Tracer = "icmp-dgram"
		result.ProbesPerHop = cycles
		hops, reached, dErr := t.traceICMPDgram(ctx, targetIP, int(t.config.GetEffectiveMaxHops(target)), cycles)
		if dErr != nil {
			result.Error = dErr.Error()
		} else {
			if t.config.MultipathEnabled(target) && len(hops) > 0 {
				flows := MultipathFlows()
				result.Multipath, result.MultipathFlows = true, flows
				if replies, sent, mErr := t.traceMultipath(ctx, targetIP, len(hops), flows); mErr == nil {
					result.RoutesFound, result.ECMPHops, result.MaxPathWidth = mergeMultipath(hops, replies, sent)
				} else {
					result.Error = "multipath: " + mErr.Error()
				}
			}
			result.Hops = hops
			result.Reachable = reached
			result.TraceCompleted = reached
			aggregateHops(result)
		}
		if len(result.Hops) == 0 && result.Error == "" {
			result.Error = "ICMP trace got no replies"
		}
		result.EndTime = time.Now()
		result.Duration = float64(result.EndTime.Sub(startTime).Milliseconds())
		return result, nil
	}

	// Configure the tracer
	tracerConfig := gomtr.Config{
		ICMP:        target.GetProtocol() == "icmp",
		TCP:         target.GetProtocol() == "tcp",
		UDP:         target.GetProtocol() == "udp",
		MaxUnReply:  t.config.MaxUnreply,
		NextHopWait: t.config.NextHopWait,
	}

	tracer, err := gomtr.NewTrace(tracerConfig)
	if err != nil {
		result.Error = fmt.Sprintf("failed to create tracer: %v", err)
		result.EndTime = time.Now()
		result.Duration = float64(result.EndTime.Sub(startTime).Milliseconds())
		return result, nil
	}

	maxTTL := t.config.GetEffectiveMaxHops(target)

	// Prepare trace configuration
	trace, err := gomtr.GetTrace(&gomtr.Trace{
		SrcAddr: t.srcAddr,
		DstAddr: targetIP,
		SrcPort: 65533,
		DstPort: uint16(target.Port),
		MaxTTL:  maxTTL,
		Retry:   t.config.GetEffectiveRetries(target),
	})
	if err != nil {
		result.Error = fmt.Sprintf("failed to prepare trace: %v", err)
		result.EndTime = time.Now()
		result.Duration = float64(result.EndTime.Sub(startTime).Milliseconds())
		return result, nil
	}

	// Execute the trace - startTTL is the TTL value to start probing from
	results, err := tracer.BatchTrace([]gomtr.Trace{*trace}, 1)
	if err != nil {
		result.Error = fmt.Sprintf("trace execution failed: %v", err)
		result.EndTime = time.Now()
		result.Duration = float64(result.EndTime.Sub(startTime).Milliseconds())
		return result, nil
	}

	result.Tracer = "go-mtr"
	result.ProbesPerHop = t.config.GetEffectiveRetries(target)

	// Process results
	if len(results) > 0 && results[0] != nil {
		t.processTraceResult(result, results[0])
	}

	// Check for empty trace (likely permissions issue or network problem)
	if len(result.Hops) == 0 && result.Error == "" {
		result.Error = "trace returned no hops - possible causes: insufficient permissions (requires CAP_NET_RAW), firewall blocking outbound probes, or network interface issue"
	}

	result.EndTime = time.Now()
	result.Duration = float64(result.EndTime.Sub(startTime).Milliseconds())

	return result, nil
}

// processTraceResult converts go-mtr results to our format.
func (t *Tracer) processTraceResult(result *TraceResult, mtrResult *gomtr.TraceResult) {
	if mtrResult == nil {
		result.Error = "no trace result available"
		return
	}

	// Aggregate probes by TTL (hop level)
	// go-mtr returns multiple probe results per hop, we need to aggregate them
	type hopData struct {
		ip         string
		latencies  []float64
		packetLoss float32
		reached    bool
		probeCount int
	}

	hopsByTTL := make(map[uint8]*hopData)

	for _, probe := range mtrResult.Res {
		ttl := probe.TTL
		if ttl == 0 {
			continue // Skip invalid TTL
		}

		hd, exists := hopsByTTL[ttl]
		if !exists {
			hd = &hopData{}
			hopsByTTL[ttl] = hd
		}

		hd.probeCount++

		// Use the IP from this probe (take first non-empty one)
		if hd.ip == "" && probe.SrcTTL != "" && probe.SrcTTL != "*" {
			hd.ip = probe.SrcTTL
		}

		// Collect latency samples
		if probe.Latency > 0 {
			latencyMs := float64(probe.Latency) / float64(time.Millisecond)
			hd.latencies = append(hd.latencies, latencyMs)
		}

		// Track packet loss (use max/last value)
		if probe.PacketLoss > hd.packetLoss {
			hd.packetLoss = probe.PacketLoss
		}

		// Track if destination was reached
		if probe.Reached {
			hd.reached = true
		}
	}

	// Find the max TTL to determine hop count
	var maxTTL uint8
	for ttl := range hopsByTTL {
		if ttl > maxTTL {
			maxTTL = ttl
		}
	}

	// Build hop results in order
	for ttl := uint8(1); ttl <= maxTTL; ttl++ {
		hd, exists := hopsByTTL[ttl]

		hopResult := HopResult{
			HopNumber:  int(ttl),
			ProbesSent: mtrResult.Trace.Retry,
		}

		if !exists || hd.ip == "" {
			// No response for this TTL
			hopResult.IsTimeout = true
			hopResult.IPAddress = "*"
			hopResult.PacketLoss = 100.0
		} else {
			hopResult.IPAddress = hd.ip

			// Try to resolve hostname
			if names, err := net.LookupAddr(hd.ip); err == nil && len(names) > 0 {
				hopResult.Hostname = names[0]
			}

			// Calculate latency stats from samples
			if len(hd.latencies) > 0 {
				var sum, min, max float64
				min = hd.latencies[0]
				max = hd.latencies[0]

				for _, lat := range hd.latencies {
					sum += lat
					if lat < min {
						min = lat
					}
					if lat > max {
						max = lat
					}
				}

				hopResult.AvgLatency = sum / float64(len(hd.latencies))
				hopResult.MinLatency = min
				hopResult.MaxLatency = max
				hopResult.LastLatency = hd.latencies[len(hd.latencies)-1]

				// Calculate standard deviation if we have multiple samples
				if len(hd.latencies) > 1 {
					var variance float64
					for _, lat := range hd.latencies {
						diff := lat - hopResult.AvgLatency
						variance += diff * diff
					}
					hopResult.StdDev = math.Sqrt(variance / float64(len(hd.latencies)-1))
				}

			}

			// Packet loss
			hopResult.PacketLoss = float64(hd.packetLoss * 100)
			hopResult.ProbesReceived = len(hd.latencies)

			// Check if this is the destination
			if hd.reached || hd.ip == result.TargetIP {
				hopResult.IsDestination = true
				result.Reachable = true
			}
		}

		result.Hops = append(result.Hops, hopResult)
	}

	// Compute all aggregate metrics (per-hop jitter, latency stats, path hash).
	result.TraceCompleted = mtrResult.Done
	aggregateHops(result)
	// Override overall loss with go-mtr's aggregated value (more accurate than
	// computing from individual hop data).
	result.OverallLoss = float64(mtrResult.AvgPktLoss * 100)
}

// aggregateHops computes per-hop inter-hop jitter and all aggregate path metrics
// (TotalHops, ReachableHops, OverallLoss, latency/jitter stats, PathChangeHash)
// from result.Hops. It is called by both the go-mtr path and the native TCP path
// so the computation is not duplicated.
//
// For the go-mtr path, OverallLoss is subsequently overridden with the value
// provided by go-mtr's own aggregator (which is more accurate).
func aggregateHops(result *TraceResult) {
	var totalLatency, totalJitter float64
	var latencyCount, jitterCount int
	var maxLatency, minLatency float64 = 0, -1
	var maxJitter, minJitter float64 = 0, -1
	var totalProbes, totalReceived int
	var lastValidLatency float64

	for i := range result.Hops {
		hop := &result.Hops[i]
		totalProbes += hop.ProbesSent
		totalReceived += hop.ProbesReceived

		if hop.IsTimeout || hop.AvgLatency == 0 {
			continue
		}

		// Inter-hop jitter: absolute delta between this hop's average latency
		// and the previous responding hop's average latency.
		if lastValidLatency > 0 {
			jitter := hop.AvgLatency - lastValidLatency
			if jitter < 0 {
				jitter = -jitter
			}
			hop.Jitter = jitter

			if minJitter < 0 || jitter < minJitter {
				minJitter = jitter
			}
			if jitter > maxJitter {
				maxJitter = jitter
			}
			totalJitter += jitter
			jitterCount++
		}
		lastValidLatency = hop.AvgLatency

		totalLatency += hop.AvgLatency
		latencyCount++

		if minLatency < 0 || hop.AvgLatency < minLatency {
			minLatency = hop.AvgLatency
		}
		if hop.AvgLatency > maxLatency {
			maxLatency = hop.AvgLatency
		}
	}

	result.TotalHops = len(result.Hops)
	result.ReachableHops = latencyCount

	if totalProbes > 0 {
		result.OverallLoss = float64(totalProbes-totalReceived) / float64(totalProbes) * 100.0
	}

	if latencyCount > 0 {
		result.AvgLatency = totalLatency / float64(latencyCount)
		result.MaxLatency = maxLatency
		result.MinLatency = minLatency
	}

	if jitterCount > 0 {
		result.AvgJitter = totalJitter / float64(jitterCount)
		result.MaxJitter = maxJitter
		result.MinJitter = minJitter
	}

	result.PathChangeHash = generatePathHash(result.Hops)
	result.RouteHash = generateRouteHash(result.Hops)

	// Destination hop: the latency, loss and jitter a user of the target sees.
	// Intermediate routers often rate-limit ICMP, so their loss is not path loss.
	result.DestLoss = 100
	for i := len(result.Hops) - 1; i >= 0; i-- {
		if h := result.Hops[i]; h.IsDestination {
			result.DestLatency = h.AvgLatency
			result.DestLoss = h.PacketLoss
			result.DestJitter = h.PacketJitter
			break
		}
	}
}

// TraceAll performs traces to all enabled targets.
func (t *Tracer) TraceAll(ctx context.Context) ([]*TraceResult, error) {
	var enabledTargets []*config.Target
	for i := range t.config.Targets {
		if t.config.Targets[i].IsEnabled() {
			enabledTargets = append(enabledTargets, &t.config.Targets[i])
		}
	}

	if len(enabledTargets) == 0 {
		return nil, fmt.Errorf("no enabled targets to trace")
	}

	results := make([]*TraceResult, len(enabledTargets))
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, t.config.Concurrency)

	for i, target := range enabledTargets {
		wg.Add(1)
		go func(idx int, tgt *config.Target) {
			defer wg.Done()

			select {
			case <-ctx.Done():
				results[idx] = &TraceResult{
					TargetHost: tgt.Host,
					TargetName: tgt.GetName(),
					Error:      "context cancelled",
					StartTime:  time.Now(),
					EndTime:    time.Now(),
				}
				return
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			}

			result, err := t.TraceTarget(ctx, tgt)
			if err != nil {
				result = &TraceResult{
					TargetHost: tgt.Host,
					TargetName: tgt.GetName(),
					Error:      err.Error(),
					StartTime:  time.Now(),
					EndTime:    time.Now(),
				}
			}
			results[idx] = result
		}(i, target)
	}

	wg.Wait()
	return results, nil
}

// resolveHost resolves a hostname to an IP address.
func resolveHost(host string) (string, error) {
	// Check if already an IP
	if ip := net.ParseIP(host); ip != nil {
		return host, nil
	}

	// Resolve hostname
	ips, err := net.LookupIP(host)
	if err != nil {
		return "", fmt.Errorf("DNS resolution failed: %w", err)
	}

	// Prefer IPv4
	for _, ip := range ips {
		if ip4 := ip.To4(); ip4 != nil {
			return ip4.String(), nil
		}
	}

	// Fall back to first IP
	if len(ips) > 0 {
		return ips[0].String(), nil
	}

	return "", fmt.Errorf("no IP addresses found for host")
}

// generatePathHash creates a hash of the path for change detection.
func generatePathHash(hops []HopResult) string {
	if len(hops) == 0 {
		return ""
	}

	// Create a simple hash based on IP sequence
	var ips []string
	for _, hop := range hops {
		if hop.IPAddress != "" && !hop.IsTimeout {
			ips = append(ips, hop.IPAddress)
		}
	}
	return strings.Join(ips, ",")
}

// generateRouteHash is the path as each answering hop's sorted set of routers ("a|b" for a load-balanced hop).
func generateRouteHash(hops []HopResult) string {
	var parts []string
	for _, hop := range hops {
		set := append([]string(nil), hop.Responders...)
		if len(set) == 0 && hop.IPAddress != "" && hop.IPAddress != "*" {
			set = []string{hop.IPAddress}
		}
		if len(set) == 0 {
			continue
		}
		sort.Strings(set)
		parts = append(parts, strings.Join(set, "|"))
	}
	return strings.Join(parts, ",")
}

// GetHopIPs extracts all non-timeout hop IPs from results for geolocation lookup.
func GetHopIPs(results []*TraceResult) []string {
	seen := make(map[string]bool)
	var ips []string

	for _, result := range results {
		if result == nil {
			continue
		}

		for _, hop := range result.Hops {
			if !hop.IsTimeout && hop.IPAddress != "" && hop.IPAddress != "*" {
				if !seen[hop.IPAddress] {
					seen[hop.IPAddress] = true
					ips = append(ips, hop.IPAddress)
				}
			}
		}
	}

	return ips
}

package tracer

// Multipath (ECMP) discovery, unprivileged.
//
// Load-balancing routers pick a path by hashing each packet's flow (addresses, protocol, ports). ICMP echo
// probes from one host all hash the same, so they follow one path, which is why a home trace looks single-path.
// This pass sends UDP probes from an ordinary UDP socket: each "flow" uses its own destination port, kept the
// same for every TTL in that flow (so one flow traces one real route, Paris-traceroute style), and different
// flows use different ports (so they spread over the equal-cost paths, Dublin-traceroute style). macOS delivers
// the Time Exceeded replies to the unprivileged ICMP datagram socket. A reply is matched to its probe by the
// quoted UDP header: source port (this socket), destination port (the flow) and UDP length (the TTL).

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

const mpBasePort = 33434

// probeMu keeps the multipath bursts apart from the ICMP passes: ICMP traces share it (RLock), a multipath pass
// holds it alone (Lock). Without this, one target's UDP burst trips the routers' reply rate limits while another
// target's ICMP pass is measuring, which shows up as false loss and latency at every hop.
var probeMu sync.RWMutex

// MultipathFlows is how many distinct flows the multipath pass sends (MULTIPATH_FLOWS, default 16).
func MultipathFlows() int {
	if v, err := strconv.Atoi(os.Getenv("MULTIPATH_FLOWS")); err == nil && v > 0 && v <= 64 {
		return v
	}
	return 16
}

type mpReply struct {
	flow, ttl int
	ip        string
	rtt       float64
	dest      bool
}

// traceMultipath probes TTL 1..maxTTL once per flow and returns every reply plus probes sent per TTL.
func (t *Tracer) traceMultipath(ctx context.Context, targetIP string, maxTTL, flows int) ([]mpReply, map[int]int, error) {
	dst := net.ParseIP(targetIP).To4()
	if dst == nil {
		return nil, nil, fmt.Errorf("multipath supports IPv4 only")
	}
	probeMu.Lock()
	defer probeMu.Unlock()
	ic, err := icmp.ListenPacket("udp4", "0.0.0.0")
	if err != nil {
		return nil, nil, fmt.Errorf("open ICMP socket: %w", err)
	}
	defer ic.Close()
	u, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		return nil, nil, fmt.Errorf("open UDP socket: %w", err)
	}
	defer u.Close()
	srcPort := u.LocalAddr().(*net.UDPAddr).Port
	pc := ipv4.NewPacketConn(u)

	type key struct{ flow, ttl int }
	var mu sync.Mutex
	sentAt := map[key]time.Time{}
	var replies []mpReply
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 1500)
		for {
			select {
			case <-stop:
				return
			default:
			}
			ic.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			n, peer, err := ic.ReadFrom(buf)
			now := time.Now()
			if err != nil {
				continue
			}
			msg, err := icmp.ParseMessage(1, buf[:n])
			if err != nil {
				continue
			}
			var d []byte
			dest := false
			switch b := msg.Body.(type) {
			case *icmp.TimeExceeded:
				d = b.Data
			case *icmp.DstUnreach:
				d, dest = b.Data, true
			default:
				continue
			}
			if len(d) < 20 {
				continue
			}
			ihl := int(d[0]&0x0f) * 4
			if len(d) < ihl+8 || d[9] != 17 {
				continue
			}
			sp := int(binary.BigEndian.Uint16(d[ihl:]))
			dp := int(binary.BigEndian.Uint16(d[ihl+2:]))
			ulen := int(binary.BigEndian.Uint16(d[ihl+4:]))
			if sp != srcPort {
				continue
			}
			k := key{flow: dp - mpBasePort, ttl: ulen - 8}
			ip := peerIP(peer)
			mu.Lock()
			if s, ok := sentAt[k]; ok {
				delete(sentAt, k)
				replies = append(replies, mpReply{flow: k.flow, ttl: k.ttl, ip: ip, dest: dest && ip == targetIP,
					rtt: float64(now.Sub(s).Microseconds()) / 1000.0})
			}
			mu.Unlock()
		}
	}()

	sent := map[int]int{}
	gap := probeGap()
	for f := 0; f < flows; f++ {
		for ttl := 1; ttl <= maxTTL; ttl++ {
			select {
			case <-ctx.Done():
				close(stop)
				<-done
				return nil, nil, ctx.Err()
			default:
			}
			if err := pc.SetTTL(ttl); err != nil {
				close(stop)
				<-done
				return nil, nil, err
			}
			mu.Lock()
			sentAt[key{f, ttl}] = time.Now()
			mu.Unlock()
			// The payload length encodes the TTL, so a reply names the hop it answers.
			if _, err := u.WriteTo(make([]byte, ttl), &net.UDPAddr{IP: dst, Port: mpBasePort + f}); err == nil {
				sent[ttl]++
			}
			time.Sleep(gap)
		}
	}
	time.Sleep(1500 * time.Millisecond)
	close(stop)
	<-done
	mu.Lock()
	defer mu.Unlock()
	return replies, sent, nil
}

// mergeMultipath folds the multipath pass into the hops: extra responders, per-router stats, the number of
// distinct routes the flows took, and how many hops are load-balanced.
func mergeMultipath(hops []HopResult, replies []mpReply, sent map[int]int) (routes int, ecmpHops int, width int) {
	byTTL := map[int][]mpReply{}
	flowsPath := map[int]map[int]string{}
	for _, r := range replies {
		if r.ttl < 1 || r.ttl > len(hops) {
			continue
		}
		byTTL[r.ttl] = append(byTTL[r.ttl], r)
		if flowsPath[r.flow] == nil {
			flowsPath[r.flow] = map[int]string{}
		}
		flowsPath[r.flow][r.ttl] = r.ip
	}
	for i := range hops {
		h := &hops[i]
		rs := byTTL[h.HopNumber]
		h.MultipathProbes = sent[h.HopNumber]
		h.MultipathReplies = len(rs)
		// Per-router stats come from the flows alone: one probe per flow per hop, so every router is sampled the
		// same way. Mixing in the ICMP pass (10 probes, all to one router) would inflate that router's share and
		// make it look slower than its siblings.
		stats := map[string]*ResponderStat{}
		for _, r := range rs {
			s := stats[r.ip]
			if s == nil {
				s = &ResponderStat{IP: r.ip, MinLatency: r.rtt}
				stats[r.ip] = s
			}
			s.add(r.rtt)
			s.Flows++
		}
		if len(stats) == 0 {
			// No flow got a reply at this TTL (some routers rate-limit UDP time-exceeded): keep the ICMP view.
			if n := len(h.Responders); n > 1 {
				ecmpHops++
				if n > width {
					width = n
				}
			}
			continue
		}
		h.ResponderStats = h.ResponderStats[:0]
		inList := map[string]bool{}
		for _, ip := range h.Responders {
			inList[ip] = true
		}
		for ip, s := range stats {
			if !inList[ip] {
				h.Responders = append(h.Responders, ip)
			}
			h.ResponderStats = append(h.ResponderStats, *s)
		}
		sort.Slice(h.ResponderStats, func(i, j int) bool { return h.ResponderStats[i].Replies > h.ResponderStats[j].Replies })
		if h.IsTimeout && len(h.Responders) > 0 {
			// The ICMP pass got nothing here but UDP flows did: the hop answers, just not to echo probes.
			h.IPAddress = h.Responders[0]
		}
		if n := len(h.Responders); n > 1 {
			ecmpHops++
			if n > width {
				width = n
			}
		}
		finishResponderStats(h)
	}
	if width == 0 && len(hops) > 0 {
		width = 1
	}
	routeSet := map[string]bool{}
	for _, p := range flowsPath {
		s := ""
		for ttl := 1; ttl <= len(hops); ttl++ {
			ip := p[ttl]
			if ip == "" {
				ip = "*"
			}
			s += ip + ","
		}
		routeSet[s] = true
	}
	return len(routeSet), ecmpHops, width
}

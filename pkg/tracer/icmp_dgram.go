package tracer

// Unprivileged, mtr-style ICMP tracer.
//
// macOS lets any user open an ICMP "datagram" socket (no root, no raw sockets)
// and still delivers the Time Exceeded replies that a traceroute needs. This
// file uses that to trace ICMP targets the way mtr does:
//
//   - every cycle probes every TTL, for Retries cycles (10 by default here),
//     about one cycle per second;
//   - loss per hop is counted: probes received / probes sent;
//   - every router that answers at a TTL is kept, not only the first one, so
//     load-balanced (ECMP) paths show up;
//   - latency stats come from every reply: avg, best, worst, last, standard
//     deviation, and mtr's packet-to-packet jitter (Javg, Jmax).
//
// It is used for ICMP targets on macOS, or anywhere when ICMP_MODE=dgram.
// Linux "ping sockets" deliver ICMP errors differently (IP_RECVERR), so Linux
// keeps the raw-socket go-mtr path.

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"net"
	"os"
	"runtime"
	"sort"
	"sync"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// UseICMPDgram reports whether ICMP targets should use the unprivileged tracer.
func UseICMPDgram() bool {
	switch os.Getenv("ICMP_MODE") {
	case "dgram":
		return true
	case "raw":
		return false
	}
	return runtime.GOOS == "darwin"
}

type dgramReply struct {
	ttl   int
	cycle int
	ip    string
	rtt   float64 // ms
	final bool    // echo reply from the destination
}

type dgramProbe struct {
	ttl   int
	cycle int
	sent  time.Time
}

// traceICMPDgram runs `cycles` mtr cycles to targetIP and returns one HopResult
// per TTL up to the destination (or the last TTL probed).
func (t *Tracer) traceICMPDgram(ctx context.Context, targetIP string, maxTTL, cycles int) ([]HopResult, bool, error) {
	probeMu.RLock()
	defer probeMu.RUnlock()

	dst := net.ParseIP(targetIP).To4()
	if dst == nil {
		return nil, false, fmt.Errorf("unprivileged ICMP tracer supports IPv4 only (got %s)", targetIP)
	}
	conn, err := icmp.ListenPacket("udp4", "0.0.0.0")
	if err != nil {
		return nil, false, fmt.Errorf("open unprivileged ICMP socket: %w", err)
	}
	defer conn.Close()
	pc := conn.IPv4PacketConn()

	id := rand.Intn(0xffff) + 1
	gap := probeGap()
	timeout := t.config.Timeout
	if timeout > 3*time.Second {
		timeout = 3 * time.Second
	}

	var mu sync.Mutex
	probes := map[int]dgramProbe{} // seq -> probe
	var replies []dgramReply
	destTTL := 0

	// Reader: match every reply to the probe it answers, by echo id + seq.
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 1500)
		for {
			if err := conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond)); err != nil {
				return
			}
			n, peer, err := conn.ReadFrom(buf)
			now := time.Now()
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					select {
					case <-ctx.Done():
						return
					default:
					}
					mu.Lock()
					stop := probes == nil
					mu.Unlock()
					if stop {
						return
					}
					continue
				}
				return
			}
			msg, err := icmp.ParseMessage(1, buf[:n])
			if err != nil {
				continue
			}
			var rid, rseq int
			final := false
			switch body := msg.Body.(type) {
			case *icmp.Echo:
				if msg.Type != ipv4.ICMPTypeEchoReply {
					continue
				}
				rid, rseq, final = body.ID, body.Seq, true
			case *icmp.TimeExceeded:
				rid, rseq = embeddedEcho(body.Data)
			case *icmp.DstUnreach:
				rid, rseq = embeddedEcho(body.Data)
			default:
				continue
			}
			ip := peerIP(peer)
			mu.Lock()
			if probes == nil {
				mu.Unlock()
				return
			}
			p, ok := probes[rseq]
			// Every datagram socket can see every ICMP reply, so match our echo id.
			if ok && rid == id {
				delete(probes, rseq)
				if final && ip != targetIP {
					mu.Unlock()
					continue
				}
				replies = append(replies, dgramReply{
					ttl: p.ttl, cycle: p.cycle, ip: ip, final: final,
					rtt: float64(now.Sub(p.sent).Microseconds()) / 1000.0,
				})
				if final && (destTTL == 0 || p.ttl < destTTL) {
					destTTL = p.ttl
				}
			}
			mu.Unlock()
		}
	}()

	sent := map[int]int{} // ttl -> probes sent
	limit := maxTTL
	seq := 0
	for cycle := 0; cycle < cycles; cycle++ {
		cycleStart := time.Now()
		mu.Lock()
		if destTTL > 0 {
			limit = destTTL
		}
		mu.Unlock()
		for ttl := 1; ttl <= limit; ttl++ {
			select {
			case <-ctx.Done():
				return nil, false, ctx.Err()
			default:
			}
			seq = (seq + 1) & 0xffff
			msg := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: id, Seq: seq, Data: []byte("nri-net-path")}}
			b, err := msg.Marshal(nil)
			if err != nil {
				return nil, false, err
			}
			if err := pc.SetTTL(ttl); err != nil {
				return nil, false, fmt.Errorf("set TTL: %w", err)
			}
			mu.Lock()
			probes[seq] = dgramProbe{ttl: ttl, cycle: cycle, sent: time.Now()}
			mu.Unlock()
			if _, err := conn.WriteTo(b, &net.UDPAddr{IP: dst}); err != nil {
				return nil, false, fmt.Errorf("send probe: %w", err)
			}
			sent[ttl]++
			mu.Lock()
			reachedAt := destTTL
			mu.Unlock()
			if reachedAt > 0 && ttl >= reachedAt {
				break
			}
			time.Sleep(gap)
		}
		// After the first cycle, stop probing far past the last TTL that answered.
		if cycle == 0 {
			mu.Lock()
			if destTTL == 0 {
				last := 0
				for _, r := range replies {
					if r.ttl > last {
						last = r.ttl
					}
				}
				if last > 0 && last+t.config.MaxUnreply < limit {
					limit = last + t.config.MaxUnreply
				}
			}
			mu.Unlock()
		}
		if cycle < cycles-1 {
			if wait := time.Second - time.Since(cycleStart); wait > 0 {
				time.Sleep(wait)
			}
		}
	}
	time.Sleep(timeout)
	mu.Lock()
	probes = nil
	got := replies
	reachedTTL := destTTL
	mu.Unlock()
	<-done

	last := reachedTTL
	if last == 0 {
		for ttl := range sent {
			if ttl > last {
				last = ttl
			}
		}
		// Trim trailing TTLs that never answered.
		for last > 0 {
			answered := false
			for _, r := range got {
				if r.ttl == last {
					answered = true
					break
				}
			}
			if answered {
				break
			}
			last--
		}
	}
	return buildDgramHops(got, sent, last, reachedTTL, targetIP), reachedTTL > 0, nil
}

func buildDgramHops(replies []dgramReply, sent map[int]int, last, destTTL int, targetIP string) []HopResult {
	byTTL := map[int][]dgramReply{}
	for _, r := range replies {
		if destTTL > 0 && r.ttl > destTTL {
			continue
		}
		byTTL[r.ttl] = append(byTTL[r.ttl], r)
	}
	hops := make([]HopResult, 0, last)
	for ttl := 1; ttl <= last; ttl++ {
		rs := byTTL[ttl]
		sort.Slice(rs, func(i, j int) bool { return rs[i].cycle < rs[j].cycle })
		h := HopResult{HopNumber: ttl, ProbesSent: sent[ttl], ProbesReceived: len(rs)}
		if h.ProbesSent > 0 {
			h.PacketLoss = float64(h.ProbesSent-h.ProbesReceived) / float64(h.ProbesSent) * 100
		}
		if len(rs) == 0 {
			h.IPAddress = "*"
			h.IsTimeout = true
			h.PacketLoss = 100
			hops = append(hops, h)
			continue
		}
		counts := map[string]int{}
		var sum, jsum float64
		h.MinLatency, h.MaxLatency = rs[0].rtt, rs[0].rtt
		for i, r := range rs {
			counts[r.ip]++
			sum += r.rtt
			h.MinLatency = math.Min(h.MinLatency, r.rtt)
			h.MaxLatency = math.Max(h.MaxLatency, r.rtt)
			if i > 0 {
				d := math.Abs(r.rtt - rs[i-1].rtt)
				jsum += d
				h.PacketJitterMax = math.Max(h.PacketJitterMax, d)
			}
			if r.final {
				h.IsDestination = true
			}
		}
		n := float64(len(rs))
		h.AvgLatency = sum / n
		h.LastLatency = rs[len(rs)-1].rtt
		if len(rs) > 1 {
			var v float64
			for _, r := range rs {
				v += (r.rtt - h.AvgLatency) * (r.rtt - h.AvgLatency)
			}
			h.StdDev = math.Sqrt(v / (n - 1))
			h.PacketJitter = jsum / (n - 1)
		}
		// Responders, most frequent first; the hop's IP is the most frequent one.
		for ip := range counts {
			h.Responders = append(h.Responders, ip)
		}
		sort.Slice(h.Responders, func(i, j int) bool {
			a, b := h.Responders[i], h.Responders[j]
			if counts[a] != counts[b] {
				return counts[a] > counts[b]
			}
			return a < b
		})
		h.IPAddress = h.Responders[0]
		// Per-router stats from the echo replies (the multipath pass adds to these).
		byIP := map[string]*ResponderStat{}
		for _, r := range rs {
			s := byIP[r.ip]
			if s == nil {
				s = &ResponderStat{IP: r.ip, MinLatency: r.rtt}
				byIP[r.ip] = s
			}
			s.add(r.rtt)
		}
		for _, ip := range h.Responders {
			h.ResponderStats = append(h.ResponderStats, *byIP[ip])
		}
		finishResponderStats(&h)
		if h.IPAddress == targetIP {
			h.IsDestination = true
		}
		if names, err := net.LookupAddr(h.IPAddress); err == nil && len(names) > 0 {
			h.Hostname = names[0]
		}
		hops = append(hops, h)
	}
	return hops
}

// embeddedEcho reads the echo id and seq from the original packet quoted in an
// ICMP error (IPv4 header followed by the first 8 bytes of our echo request).
func embeddedEcho(data []byte) (int, int) {
	if len(data) < 20 {
		return 0, -1
	}
	ihl := int(data[0]&0x0f) * 4
	if len(data) < ihl+8 || data[ihl] != byte(ipv4.ICMPTypeEcho) {
		return 0, -1
	}
	return int(binary.BigEndian.Uint16(data[ihl+4:])), int(binary.BigEndian.Uint16(data[ihl+6:]))
}

func peerIP(a net.Addr) string {
	switch v := a.(type) {
	case *net.UDPAddr:
		return v.IP.String()
	case *net.IPAddr:
		return v.IP.String()
	}
	h, _, err := net.SplitHostPort(a.String())
	if err != nil {
		return a.String()
	}
	return h
}

func probeGap() time.Duration {
	if v := os.Getenv("PROBE_GAP"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			return d
		}
	}
	return 20 * time.Millisecond
}

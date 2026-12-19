package tracer

import (
	"math"
	"testing"
)

func TestBuildDgramHops(t *testing.T) {
	replies := []dgramReply{
		{ttl: 1, cycle: 0, ip: "10.0.0.1", rtt: 1},
		{ttl: 1, cycle: 1, ip: "10.0.0.1", rtt: 3},
		{ttl: 2, cycle: 0, ip: "10.0.1.1", rtt: 5},
		{ttl: 2, cycle: 1, ip: "10.0.1.2", rtt: 6},
		{ttl: 2, cycle: 2, ip: "10.0.1.1", rtt: 7},
		{ttl: 4, cycle: 0, ip: "9.9.9.9", rtt: 9, final: true},
		{ttl: 4, cycle: 2, ip: "9.9.9.9", rtt: 11, final: true},
	}
	sent := map[int]int{1: 4, 2: 4, 3: 4, 4: 4}
	hops := buildDgramHops(replies, sent, 4, 4, "9.9.9.9")
	if len(hops) != 4 {
		t.Fatalf("want 4 hops, got %d", len(hops))
	}
	if h := hops[0]; h.PacketLoss != 50 || h.AvgLatency != 2 || h.PacketJitter != 2 || math.Abs(h.StdDev-math.Sqrt2) > 1e-9 {
		t.Errorf("hop 1: loss %v avg %v jitter %v stddev %v", h.PacketLoss, h.AvgLatency, h.PacketJitter, h.StdDev)
	}
	if h := hops[1]; len(h.Responders) != 2 || h.IPAddress != "10.0.1.1" || h.PacketLoss != 25 {
		t.Errorf("hop 2: responders %v ip %s loss %v", h.Responders, h.IPAddress, h.PacketLoss)
	}
	if h := hops[2]; !h.IsTimeout || h.PacketLoss != 100 {
		t.Errorf("hop 3 should be a timeout: %+v", h)
	}
	if h := hops[3]; !h.IsDestination || h.PacketLoss != 50 {
		t.Errorf("hop 4: %+v", h)
	}
}

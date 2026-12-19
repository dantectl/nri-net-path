// Package asn looks up the network (autonomous system) an IP belongs to from a local MaxMind GeoLite2-ASN
// database, so no IP leaves the machine. The New Relic network agent ships this file at
// /etc/network-agent/GeoLite2-ASN.mmdb; point ASN_DB at a copy of it.
package asn

import (
	"net"
	"sync"

	"github.com/oschwald/maxminddb-golang"
)

type DB struct {
	r     *maxminddb.Reader
	mu    sync.Mutex
	cache map[string]Result
}

type Result struct {
	Number uint   `maxminddb:"autonomous_system_number"`
	Org    string `maxminddb:"autonomous_system_organization"`
}

func Open(path string) (*DB, error) {
	r, err := maxminddb.Open(path)
	if err != nil {
		return nil, err
	}
	return &DB{r: r, cache: map[string]Result{}}, nil
}

// Lookup returns the ASN for a public IP; ok is false for private, unknown or invalid addresses.
func (d *DB) Lookup(ip string) (Result, bool) {
	if d == nil {
		return Result{}, false
	}
	p := net.ParseIP(ip)
	if p == nil || p.IsPrivate() || p.IsLoopback() || p.IsLinkLocalUnicast() {
		return Result{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if r, ok := d.cache[ip]; ok {
		return r, r.Number != 0
	}
	var r Result
	_ = d.r.Lookup(p, &r)
	d.cache[ip] = r
	return r, r.Number != 0
}

func (d *DB) Close() {
	if d != nil {
		d.r.Close()
	}
}

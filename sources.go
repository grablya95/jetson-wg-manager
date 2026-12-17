package main

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Previously authenticated addresses may be useful before local DNS is online.
type lastGood struct {
	Peer     string
	Host     string
	Endpoint netip.AddrPort
	Verified time.Time
}

func atomicWrite(file string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeBytes(file, b)
}
func writeBytes(file string, b []byte) error {
	fd, err := os.CreateTemp(filepath.Dir(file), ".wg-tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(fd.Name())
	_, err = fd.Write(b)
	if err == nil {
		err = fd.Sync()
	}
	if e := fd.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(fd.Name(), file)
	}
	return err
}

func readLast(path string, c Config) lastGood {
	var v lastGood
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &v) != nil || v.Peer != c.Peer || v.Host != c.Host ||
		v.Endpoint.Port() != c.Port || !public(v.Endpoint.Addr()) {
		return lastGood{}
	}
	return v
}
func public(a netip.Addr) bool {
	return a.IsGlobalUnicast() && !a.IsPrivate() && !a.Is4In6() && a.Zone() == "" &&
		!netip.MustParsePrefix("100.64.0.0/10").Contains(a)
}

// Never block the recovery loop waiting for a resolver. Resolve A and AAAA
// independently so that an unresponsive AAAA query cannot hide a valid A.
type answer struct {
	v4  bool
	ips []netip.Addr
}

func resolve(ctx context.Context, c Config, v4 bool, out chan<- answer) {
	family := "ip6"
	if v4 {
		family = "ip4"
	}
	retry := c.Retry
	prior := ""
	for ctx.Err() == nil {
		q, cancel := context.WithTimeout(ctx, 5*time.Second)
		ips, err := net.DefaultResolver.LookupNetIP(q, family, c.Host+".")
		cancel()
		delay := c.Refresh
		if c.StartupOnly {
			delay = min(delay, 30*time.Second)
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if prior != "error" {
				log.Printf("DNS %s: %v; keeping available fallback addresses", family, err)
			}
			prior = "error"
			delay = retry
			retry = min(retry*2, c.MaxRetry)
			if dns, ok := err.(*net.DNSError); ok && dns.IsNotFound {
				delay = min(c.Refresh, c.MaxRetry)
			}
		} else {
			retry = c.Retry
			prior = "ok"
		}
		if err != nil {
			ips = nil
		}
		select {
		case out <- answer{v4, ips}:
		case <-ctx.Done():
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

type sourceList struct {
	last   lastGood
	saved  dnsConfig
	v4, v6 []netip.Addr
	t4, t6 time.Time
}

func (s *sourceList) update(a answer, now time.Time) bool {
	filtered := filterDNS(a)
	if len(filtered) == 0 {
		return false
	}
	ips, stamp := &s.v6, &s.t6
	if a.v4 {
		ips, stamp = &s.v4, &s.t4
	}
	changed := !slices.Equal(filtered, *ips)
	*ips, *stamp = filtered, now
	return changed
}
func (s sourceList) list(c Config, current netip.AddrPort, now time.Time) []netip.AddrPort {
	var out []netip.AddrPort
	add := func(a netip.Addr) {
		p := netip.AddrPortFrom(a, c.Port)
		if a.IsValid() && a != c.target && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	age := now.Sub(s.last.Verified)
	if age >= 0 && age < c.CacheTTL && s.last.Endpoint.Port() == c.Port {
		add(s.last.Endpoint.Addr())
	}
	for _, a := range c.pins {
		add(a)
	}
	if now.Sub(s.t4) < 2*c.Refresh {
		for _, a := range s.v4 {
			add(a)
		}
	}
	if now.Sub(s.t6) < 2*c.Refresh {
		for _, a := range s.v6 {
			add(a)
		}
	}
	for _, record := range []struct {
		ips   []netip.Addr
		stamp time.Time
	}{{s.saved.A, s.saved.Updated4}, {s.saved.AAAA, s.saved.Updated6}} {
		if age := now.Sub(record.stamp); age >= 0 && age < c.CacheTTL {
			for _, ip := range record.ips {
				add(ip)
			}
		}
	}
	// During a DNS outage the Jetson RTC may predate the last good boot.
	// Only use records bound to this exact peer, hostname and port.
	if c.Mode == "watchdog" && c.CacheTTL > 0 && c.UseStale {
		if s.last.Peer == c.Peer && s.last.Host == c.Host && s.last.Endpoint.Port() == c.Port && public(s.last.Endpoint.Addr()) {
			add(s.last.Endpoint.Addr())
		}
		if s.saved.Peer == c.Peer && s.saved.Host == c.Host && s.saved.Port == c.Port {
			for _, a := range slices.Concat(s.saved.A, s.saved.AAAA) {
				if public(a) {
					add(a)
				}
			}
		}
	}
	if !current.IsValid() {
		return out
	}
	// Make the other address family the first recovery attempt.
	var sorted []netip.AddrPort
	for _, same := range []bool{false, true} {
		for _, p := range out {
			if (p.Addr().Is4() == current.Addr().Is4()) == same {
				sorted = append(sorted, p)
			}
		}
	}
	return sorted
}

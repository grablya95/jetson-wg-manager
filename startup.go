package main

import (
	"context"
	"net/netip"
	"slices"
	"time"
)

// One state machine per process. The current endpoint is always tried first.
// A switch is followed by a full trial window, even on noisy route/DNS events.
type bootState struct {
	initialized bool
	start       time.Time
	last        snapshot
	original    netip.AddrPort
	tried       []netip.AddrPort
}

func recentHandshake(t, now time.Time) bool {
	age := now.Sub(t)
	return t.Unix() > 0 && age >= 0 && age <= 180*time.Second
}

func (m *manager) startup(ctx context.Context, now time.Time) (time.Duration, bool) {
	b := &m.boot
	c := m.c
	s, err := m.sys.read()
	if err != nil {
		m.note("waiting for WireGuard: %v", err)
		return c.Retry, false
	}
	if !b.initialized || !s.same(b.last) {
		*b = bootState{initialized: true, start: now, last: s, original: s.Endpoint, tried: []netip.AddrPort{s.Endpoint}}
	}
	// A recent handshake already present at service start is sufficient.
	// After a switch never attribute the previous endpoint's timestamp to the new one.
	valid := s.Handshake.Unix() > 0
	if valid && ((!s.Handshake.Equal(b.last.Handshake) || s.RX > b.last.RX) ||
		(s.Endpoint == b.original && recentHandshake(s.Handshake, now))) {
		m.success(s)
		return 0, true
	}
	b.last = s
	if s.Keepalive == 0 && s.TX == 0 && !valid {
		m.note("waiting for outbound tunnel traffic; PersistentKeepalive is off")
		return c.Retry, false
	}
	window := c.Trial
	if s.Keepalive > 0 && (s.TX == 0 || valid) {
		window = max(window, s.Keepalive+5*time.Second)
	}
	if elapsed := now.Sub(b.start); elapsed < window {
		m.note("waiting for handshake via %s", s.Endpoint)
		return min(2*time.Second, window-elapsed), false
	}
	candidates := m.sources.list(c, s.Endpoint, now)
	if !slices.Contains(candidates, b.original) {
		candidates = append(candidates, b.original)
	}
	paths := m.sys.paths(candidates, s)
	if !m.apply || len(paths) == 0 {
		m.note("waiting for handshake via %s; available alternatives=%d apply=%v", s.Endpoint, len(paths), m.apply)
		return c.Retry, false
	}
	for range 2 {
		for _, p := range paths {
			if p.Via != "" || p.Endpoint == s.Endpoint || slices.Contains(b.tried, p.Endpoint) {
				continue
			}
			if ctx.Err() != nil {
				return c.Retry, false
			}
			// The Linux writer also compares handshake and RX immediately before updating.
			if err := m.sys.set(s, p.Endpoint); err != nil {
				m.note("endpoint update skipped: %v", err)
				return c.Retry, false
			}
			b.last.Endpoint = p.Endpoint
			b.start = now
			b.tried = append(b.tried, p.Endpoint)
			m.note("waiting for handshake after switching to %s", p.Endpoint)
			return 2 * time.Second, false
		}
		b.tried = []netip.AddrPort{s.Endpoint}
	}
	return c.Retry, false
}

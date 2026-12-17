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
	contact     time.Time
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
		if c.Mode == "watchdog" && m.apply && !now.Before(m.retryLink) && ctx.Err() == nil {
			if w, ok := m.sys.(linkSupervisor); ok {
				m.retryLink = now.Add(30 * time.Second)
				if e := w.ensureLink(ctx); e != nil {
					m.note("link recovery: %v", e)
				}
			}
		}
		return c.Retry, false
	}
	m.retryLink = time.Time{}
	first := !b.initialized || !s.same(b.last)
	if first {
		*b = bootState{initialized: true, start: now, last: s, original: s.Endpoint, tried: []netip.AddrPort{s.Endpoint}}
	}
	watch := c.Mode == "watchdog"
	if watch && s.Keepalive == 0 && m.apply && ctx.Err() == nil {
		if w, ok := m.sys.(linkSupervisor); ok {
			if e := w.ensureKeepalive(s); e != nil {
				m.note("keepalive: %v", e)
			} else {
				s.Keepalive = 25 * time.Second
			}
		}
	}
	// Seed once from the kernel clock. Thereafter use monotonic time so a
	// clock correction cannot indefinitely prolong a stale handshake.
	valid := s.Handshake.Unix() > 0
	limit := c.FailureTimeout
	if !watch {
		limit = 180 * time.Second
	}
	if first && valid {
		age := now.Sub(s.Handshake)
		if age >= 0 && age < limit {
			b.contact = now.Add(-age)
		}
	} else if valid && (!s.Handshake.Equal(b.last.Handshake) || s.RX > b.last.RX) {
		b.contact = now
	}
	b.last = s
	if !b.contact.IsZero() && now.Sub(b.contact) < limit {
		left := limit - now.Sub(b.contact)
		if b.original != s.Endpoint || len(b.tried) != 1 {
			b.original = s.Endpoint
			b.tried = []netip.AddrPort{s.Endpoint}
		}
		m.success(s)
		if !watch {
			return 0, true
		}
		return min(c.Interval, left), true
	}
	if s.Keepalive == 0 && s.TX == 0 && !valid {
		m.note("waiting for outbound tunnel traffic; PersistentKeepalive is off")
		return c.Retry, false
	}
	window := c.Trial
	if s.Keepalive > 0 && (s.TX == 0 || valid) {
		window = max(window, s.Keepalive+5*time.Second)
	}
	if elapsed := now.Sub(b.start); b.contact.IsZero() && elapsed < window {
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
			b.contact = time.Time{}
			b.start = now
			b.tried = append(b.tried, p.Endpoint)
			m.note("waiting for handshake after switching to %s", p.Endpoint)
			return 2 * time.Second, false
		}
		b.tried = []netip.AddrPort{s.Endpoint}
	}
	return c.Retry, false
}

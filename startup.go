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
	initialized     bool
	contact         time.Time
	lastHandshakeAt time.Time
	start           time.Time
	unroutableSince time.Time
	netChangedAt    time.Time
	route           endpointRoute
	routeKnown      bool
	backoffUntil    time.Time
	last            snapshot
	original        netip.AddrPort
	tried           []netip.AddrPort
}

func recentHandshake(t, now time.Time) bool {
	age := now.Sub(t)
	return t.Unix() > 0 && age >= 0 && age <= 180*time.Second
}

// A notification must never truncate an in-flight trial or erase its history.
func (m *manager) notifyDNSChange() {
	m.backoff = m.c.Retry
	if !m.boot.backoffUntil.IsZero() {
		m.boot.backoffUntil = time.Time{}
		m.boot.tried = nil
	}
}

func (m *manager) checkRoute(s snapshot, now time.Time) bool {
	b := &m.boot
	rc, ok := m.sys.(routeChecker)
	if !ok || !s.Endpoint.IsValid() {
		return false
	}
	route, known := rc.routeTo(s)
	if !known {
		b.unroutableSince = time.Time{}
		return false
	}
	if b.routeKnown && route != b.route && route.Index > 0 {
		// Only an actual change of path to this peer can shorten a healthy timeout.
		if !b.contact.IsZero() && b.contact.Before(now) && (b.netChangedAt.IsZero() || !b.contact.Before(b.netChangedAt)) {
			b.netChangedAt = now
		}
		m.notifyDNSChange()
	}
	b.route, b.routeKnown = route, true
	return route.Index == 0
}

func (m *manager) startup(ctx context.Context, now time.Time) (time.Duration, bool) {
	b := &m.boot
	c := m.c
	if m.backoff <= 0 {
		m.backoff = c.Retry
	}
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
		var tried []netip.AddrPort
		if s.Endpoint.IsValid() {
			tried = []netip.AddrPort{s.Endpoint}
		}
		*b = bootState{initialized: true, start: now, last: s, original: s.Endpoint, tried: tried}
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
		if age < 0 && age >= -5*time.Second {
			age = 0
		}
		if age >= 0 && age < limit {
			b.contact = now.Add(-age)
			b.lastHandshakeAt = b.contact
		}
	} else if valid && !s.Handshake.Equal(b.last.Handshake) {
		b.contact = now
		b.lastHandshakeAt = now
	} else if valid && s.RX > b.last.RX && !b.lastHandshakeAt.IsZero() && now.Sub(b.lastHandshakeAt) < 180*time.Second {
		b.contact = now
	}
	b.last = s

	candidates := m.sources.list(c, s.Endpoint, now)
	if b.original.IsValid() && !slices.Contains(candidates, b.original) {
		candidates = append(candidates, b.original)
	}
	paths := m.sys.paths(candidates, s)

	unroutable := m.checkRoute(s, now)
	if unroutable {
		if b.unroutableSince.IsZero() {
			b.unroutableSince = now
		}
	} else {
		b.unroutableSince = time.Time{}
	}

	fastRouteFailover := !s.Endpoint.IsValid() || (unroutable && now.Sub(b.unroutableSince) >= 2*time.Second && len(paths) > 0)
	if fastRouteFailover {
		b.contact = time.Time{}
		b.start = time.Time{}
		b.backoffUntil = time.Time{}
		if s.Endpoint.IsValid() {
			b.tried = []netip.AddrPort{s.Endpoint}
		} else {
			b.tried = nil
		}
		if unroutable {
			m.note("route to %s lost; switching to available alternative", s.Endpoint)
		}
	} else if unroutable && len(paths) > 0 {
		m.note("route to %s unavailable; confirming before failover", s.Endpoint)
		return min(2*time.Second, c.Retry), false
	}

	probeWindow := max(c.Trial, s.Keepalive+10*time.Second)
	if watch && !b.contact.IsZero() && !b.netChangedAt.IsZero() && b.contact.Before(b.netChangedAt) {
		if now.Sub(b.netChangedAt) >= probeWindow {
			b.contact = time.Time{}
			b.start = time.Time{}
			m.note("no WireGuard reply since network change via %s; probing alternatives", s.Endpoint)
		}
	}

	if !b.contact.IsZero() && now.Sub(b.contact) < limit {
		left := limit - now.Sub(b.contact)
		if watch && !b.netChangedAt.IsZero() && b.contact.Before(b.netChangedAt) {
			if rem := probeWindow - now.Sub(b.netChangedAt); rem > 0 && rem < left {
				left = rem
			}
		}
		if s.Endpoint.IsValid() && (b.original != s.Endpoint || len(b.tried) != 1) {
			b.original = s.Endpoint
			b.tried = []netip.AddrPort{s.Endpoint}
		}
		b.backoffUntil = time.Time{}
		m.backoff = c.Retry
		m.success(s)
		if !watch {
			return 0, true
		}
		return min(c.Interval, left), true
	}
	if s.Endpoint.IsValid() && s.Keepalive == 0 && s.TX == 0 && !valid {
		m.note("waiting for outbound tunnel traffic; PersistentKeepalive is off")
		return c.Retry, false
	}
	window := c.Trial
	if s.Keepalive > 0 && (s.TX == 0 || valid) {
		window = max(window, s.Keepalive+5*time.Second)
	}
	if s.Endpoint.IsValid() && !b.start.IsZero() {
		if elapsed := now.Sub(b.start); b.contact.IsZero() && elapsed < window {
			m.note("waiting for handshake via %s", s.Endpoint)
			return min(2*time.Second, window-elapsed), false
		}
	}
	if !m.apply || len(paths) == 0 {
		m.note("waiting for handshake via %s; available alternatives=%d apply=%v", s.Endpoint, len(paths), m.apply)
		return c.Retry, false
	}
	if !b.backoffUntil.IsZero() {
		if rem := b.backoffUntil.Sub(now); rem > 0 {
			return rem, false
		}
		b.backoffUntil = time.Time{}
		if s.Endpoint.IsValid() {
			b.tried = []netip.AddrPort{s.Endpoint}
		} else {
			b.tried = nil
		}
	}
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
		if !b.original.IsValid() {
			b.original = p.Endpoint
		}
		b.last.Endpoint = p.Endpoint
		b.routeKnown = false
		b.netChangedAt = time.Time{}
		b.contact = time.Time{}
		b.start = now
		b.unroutableSince = time.Time{}
		b.tried = append(b.tried, p.Endpoint)
		m.note("waiting for handshake after switching to %s", p.Endpoint)
		return 2 * time.Second, false
	}
	pause := max(m.backoff, c.Retry)
	m.backoff = min(2*pause, c.MaxRetry)
	b.backoffUntil = now.Add(pause)
	if s.TX > 0 && s.Keepalive > 0 {
		m.note("no WireGuard handshake via any endpoint; retrying in %v (check UDP connectivity or system clock sync)", pause)
	} else {
		m.note("no working endpoint yet; retrying in %v", pause)
	}
	return pause, false
}

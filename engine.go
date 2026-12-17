package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"time"
)

type snapshot struct {
	ID        int
	Local     string
	Endpoint  netip.AddrPort
	RX, TX    int64
	Keepalive time.Duration
	Handshake time.Time
	Mark      int
}

func (s snapshot) same(t snapshot) bool {
	return s.ID == t.ID && s.Local == t.Local && s.Endpoint == t.Endpoint && s.Mark == t.Mark
}

type path struct {
	Endpoint netip.AddrPort
	Via      string // empty = let the Linux routing policy choose
}

type system interface {
	read() (snapshot, error)
	ping(context.Context, time.Duration) (bool, error)
	set(snapshot, netip.AddrPort) error
	paths([]netip.AddrPort, snapshot) []path
	route(path) error
	release() error
	activeRoute() bool
}

type manager struct {
	c           Config
	sys         system
	apply       bool
	sources     sourceList
	cachePath   string
	prior       snapshot
	misses      int
	backoff     time.Duration
	message     string
	noEchoSince time.Time
	boot        bootState
	retryLink   time.Time
}

func (m *manager) note(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if line != m.message {
		log.Print(line)
		m.message = line
	}
}

func (m *manager) success(s snapshot) {
	m.misses = 0
	m.noEchoSince = time.Time{}
	m.backoff = m.c.Retry
	if m.c.target.IsValid() {
		m.note("confirmed tunnel reply via %s", s.Endpoint)
	} else {
		m.note("confirmed WireGuard handshake via %s", s.Endpoint)
	}
	if !m.apply || m.c.CacheTTL == 0 || !public(s.Endpoint.Addr()) || s.Endpoint.Port() != m.c.Port {
		return
	}
	old := m.sources.last
	age := time.Since(old.Verified)
	if s.Endpoint == old.Endpoint && age >= 0 && age < min(6*time.Hour, m.c.CacheTTL/2) {
		return
	}
	v := lastGood{m.c.Peer, m.c.Host, s.Endpoint, time.Now()}
	m.sources.last = v
	if err := atomicWrite(m.cachePath, v); err != nil {
		log.Printf("cache write failed: %v", err)
	}
}

// Return a success only if the same peer/endpoint is still present after the
// echo. Do not turn a local socket or permission error into a failover.
func (m *manager) measure(ctx context.Context, s snapshot, timeout time.Duration) (snapshot, bool, error) {
	ok, err := m.sys.ping(ctx, timeout)
	if err != nil {
		return s, false, err
	}
	after, err := m.sys.read()
	if err != nil {
		return s, false, err
	}
	if !s.same(after) {
		return after, false, errors.New("interface or endpoint changed during probe")
	}
	return after, ok, nil
}

func (m *manager) attempt(ctx context.Context, old snapshot, p path) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	before, err := m.sys.read()
	if err != nil {
		return false, err
	}
	if !before.same(old) {
		return false, errors.New("peer changed before trial")
	}
	if err = m.sys.route(p); err != nil {
		return false, err
	}
	trial := old
	trial.Endpoint = p.Endpoint
	changed, committed := false, false
	defer func() {
		if committed {
			return
		}
		if err := m.sys.release(); err != nil {
			log.Printf("route cleanup: %v", err)
		}
		if changed && old.Endpoint.IsValid() {
			// set compares interface and peer again; never overwrite external roaming.
			if e := m.sys.set(trial, old.Endpoint); e != nil {
				log.Printf("rollback skipped or failed: %v", e)
			}
		}
	}()
	if p.Endpoint != old.Endpoint {
		if err = m.sys.set(old, p.Endpoint); err != nil {
			return false, err
		}
		changed = true
	}
	log.Printf("trial endpoint=%s uplink=%q", p.Endpoint, p.Via)
	end := time.Now().Add(m.c.Trial)
	for time.Now().Before(end) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		after, ok, e := m.measure(ctx, trial, min(m.c.Timeout, time.Until(end)))
		if e != nil {
			return false, e
		}
		if ok {
			committed = true
			m.prior = after
			m.success(after)
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(min(time.Second, time.Until(end))):
		}
	}
	log.Printf("no tunnel reply via %s; reverting trial", p.Endpoint)
	return false, nil
}

// One failed family never stops the recovery loop. Only one trial can run at a time.
func (m *manager) step(ctx context.Context) (time.Duration, bool) {
	c := m.c
	if (c.StartupOnly || c.Mode == "watchdog") && !c.target.IsValid() && c.WireGuard != "" {
		return m.startup(ctx, time.Now())
	}
	s, err := m.sys.read()
	if err != nil {
		if m.apply && m.sys.activeRoute() {
			if e := m.sys.release(); e != nil {
				m.note("route cleanup: %v", e)
			}
		}
		m.misses = 0
		m.note("waiting for configured peer: %v", err)
		return c.Retry, false
	}
	if !s.same(m.prior) {
		m.misses = 0
		m.noEchoSince = time.Time{}
		m.backoff = c.Retry
		if m.apply && m.sys.activeRoute() {
			if e := m.sys.release(); e != nil {
				m.note("route cleanup: %v", e)
				return c.Retry, false
			}
		}
	}
	// A managed route may have been invalidated by DHCP. Recheck it on failure.
	prev := m.prior
	m.prior = s
	after, ok, err := m.measure(ctx, s, c.Timeout)
	if err != nil {
		m.note("probe unavailable: %v", err)
		return c.Retry, false
	}
	m.prior = after
	if ok {
		m.success(after)
		return c.Interval, true
	}
	if ctx.Err() != nil {
		return c.Retry, false
	}
	// A fresh authenticated exchange is evidence against changing the endpoint
	// because of ICMP filtering. A stale handshake timestamp alone proves nothing.
	if m.noEchoSince.IsZero() {
		m.noEchoSince = time.Now()
	}
	// A single stream of inbound bytes does not prove bidirectional reachability.
	// Give it one rekey window. Only a new handshake can extend that grace.
	fresh := !after.Handshake.IsZero() && (!after.Handshake.Equal(s.Handshake) || (prev.same(after) && !after.Handshake.Equal(prev.Handshake)))
	if fresh {
		m.noEchoSince = time.Now()
	}
	if fresh || ((after.RX > s.RX || prev.same(after) && after.RX > prev.RX) && time.Since(m.noEchoSince) < 150*time.Second) {
		m.misses = 0
		m.note("peer traffic but no echo; holding %s", s.Endpoint)
		return c.Retry, false
	}
	m.misses++
	if m.misses < c.Failures {
		m.note("miss %d/%d via %s", m.misses, c.Failures, s.Endpoint)
		return c.Retry, false
	}
	if m.apply && m.sys.activeRoute() {
		if e := m.sys.release(); e != nil {
			m.note("route cleanup: %v", e)
			return c.Retry, false
		}
		m.misses = 0
		m.note("retrying system route")
		return c.Retry, false
	}
	list := m.sources.list(c, s.Endpoint, time.Now())
	paths := m.sys.paths(list, s)
	if !m.apply {
		m.note("observe: no echo via %s; possible trials: %v", s.Endpoint, paths)
		return c.Interval, false
	}
	for i, p := range paths {
		if i > 0 {
			// The original uplink may have recovered while the last trial ran.
			if ctx.Err() != nil || m.sys.activeRoute() {
				return c.Retry, false
			}
			original, readErr := m.sys.read()
			if readErr != nil || !original.same(s) {
				return c.Retry, false
			}
			verified, ok, probeErr := m.measure(ctx, original, c.Timeout)
			if probeErr != nil {
				return c.Retry, false
			}
			if ok {
				m.success(verified)
				m.prior = verified
				return c.Interval, true
			}
		}
		good, e := m.attempt(ctx, s, p)
		if e != nil {
			m.note("trial aborted: %v", e)
			if ctx.Err() != nil || m.sys.activeRoute() {
				return c.Retry, false
			}
			continue
		}
		if good {
			return c.Interval, true
		}
	}
	pause := max(m.backoff, c.Retry)
	m.backoff = min(2*pause, c.MaxRetry)
	m.note("no working alternative; checking again in %v", pause)
	return pause, false
}

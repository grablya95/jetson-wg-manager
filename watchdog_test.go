package main

import (
	"context"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

type watchedFake struct {
	*fake
	starts, keepalives int
	routable           func(netip.AddrPort) bool
	routeIndex         int
	unknownRoute       bool
}

func (w *watchedFake) ensureLink(context.Context) error { w.starts++; return nil }
func (w *watchedFake) ensureKeepalive(s snapshot) error {
	w.keepalives++
	w.s.Keepalive = 25 * time.Second
	return nil
}
func (w *watchedFake) routeTo(s snapshot) (endpointRoute, bool) {
	if w.unknownRoute {
		return endpointRoute{}, false
	}
	if w.routable != nil && !w.routable(s.Endpoint) {
		return endpointRoute{}, true
	}
	return endpointRoute{Index: w.routeIndex + 1}, true
}
func (w *watchedFake) paths(candidates []netip.AddrPort, s snapshot) []path {
	var ps []path
	for _, candidate := range candidates {
		if candidate != s.Endpoint && (w.routable == nil || w.routable(candidate)) {
			ps = append(ps, path{Endpoint: candidate})
		}
	}
	return ps
}
func newWatch(t *testing.T) (*manager, *watchedFake) {
	t.Helper()
	c, err := fixture(t, testConf, "")
	if err != nil {
		t.Fatal(err)
	}
	m, f := makeManager()
	w := &watchedFake{fake: f}
	m.c = c
	m.sys = w
	m.cachePath = t.TempDir() + "/state.json"
	w.s.Keepalive = 21 * time.Second
	return m, w
}
func TestWatchRecoversWithoutDNS(t *testing.T) {
	for _, pair := range [][2]netip.AddrPort{{v4, v6}, {v6, v4}} {
		m, w := newWatch(t)
		now := time.Now()
		w.s.Handshake = now
		w.s.Endpoint = pair[0]
		stale := now.Add(-96 * time.Hour)
		m.sources.saved = dnsConfig{Peer: m.c.Peer, Port: m.c.Port, Host: m.c.Host, A: []netip.Addr{v4.Addr()}, AAAA: []netip.Addr{v6.Addr()}, Updated4: stale, Updated6: stale}
		for _, sec := range []int{0, 30, 90, 179} {
			if d, up := m.startup(t.Context(), now.Add(time.Duration(sec)*time.Second)); !up || d <= 0 || d > 30*time.Second {
				t.Fatal(d, up)
			}
		}
		if len(w.changes) > 0 || w.keepalives != 0 || w.starts != 0 {
			t.Fatal("healthy peer changed")
		}
		if _, up := m.startup(t.Context(), now.Add(180*time.Second)); up || !slices.Equal(w.changes, []netip.AddrPort{pair[1]}) {
			t.Fatal("no offline failover", w.changes)
		}
		if _, up := m.startup(t.Context(), now.Add(183*time.Second)); up {
			t.Fatal("old handshake counted")
		}
		w.s.Handshake = now.Add(184 * time.Second)
		if d, up := m.startup(t.Context(), now.Add(185*time.Second)); !up || d != 30*time.Second {
			t.Fatal("did not resume monitoring", d)
		}
		w.s.RX += 1024
		if _, up := m.startup(t.Context(), now.Add(335*time.Second)); !up {
			t.Fatal("missed incoming traffic")
		}
		if _, up := m.startup(t.Context(), now.Add(515*time.Second)); up || w.s.Endpoint != pair[0] {
			t.Fatal("second outage not handled")
		}
	}
}
func TestMissingDeviceAndLateNetwork(t *testing.T) {
	m, w := newWatch(t)
	now := time.Now()
	w.errRead = os.ErrNotExist
	for _, sec := range []int{0, 1, 5, 29, 30, 60, 3600} {
		m.startup(t.Context(), now.Add(time.Duration(sec)*time.Second))
	}
	if w.starts != 4 || len(w.changes) != 0 {
		t.Fatal("retry throttle", w.starts)
	}
	w.errRead = nil
	w.s.Keepalive = 0
	m.startup(t.Context(), now.Add(3601*time.Second))
	if w.keepalives != 1 {
		t.Fatal("idle peer not activated")
	}
	w.s.Handshake = now.Add(3602 * time.Second)
	if _, up := m.startup(t.Context(), now.Add(3603*time.Second)); !up || w.keepalives != 1 {
		t.Fatal("late recovery")
	}
	w.errRead = os.ErrNotExist
	m.startup(t.Context(), now.Add(3604*time.Second))
	if w.starts != 5 {
		t.Fatal("retry after second loss")
	}
}
func TestWatchReadOnly(t *testing.T) {
	m, w := newWatch(t)
	m.apply = false
	w.errRead = os.ErrNotExist
	m.step(t.Context())
	w.errRead = nil
	w.s.Keepalive = 0
	m.step(t.Context())
	if w.starts != 0 || w.keepalives != 0 || len(w.changes) > 0 {
		t.Fatal("write in observe mode")
	}
}
func TestLinkRecoveryPolicy(t *testing.T) {
	for _, tt := range []struct {
		state             string
		exists, up, owned bool
		want              string
	}{
		{"inactive", false, false, false, "start"}, {"failed", false, false, false, "start"},
		{"active", false, false, false, "restart"}, {"activating", false, false, false, ""},
		{"deactivating", false, false, false, ""}, {"active", true, false, true, "up"},
		{"active", true, false, false, ""}, {"active", true, true, true, ""}, {"failed", true, false, true, ""},
	} {
		if got := recoveryAction(tt.state, tt.exists, tt.up, tt.owned); got != tt.want {
			t.Fatal(tt, got)
		}
	}
}
func TestWatchOfflineHosts(t *testing.T) {
	m, _ := newWatch(t)
	c := m.c
	now := time.Now()
	d := dnsConfig{Peer: c.Peer, Host: c.Host, Port: c.Port, A: []netip.Addr{v4.Addr()}, AAAA: []netip.Addr{v6.Addr()}, Updated4: now.Add(-72 * time.Hour), Updated6: now.Add(8 * time.Hour)}
	if len(hostsCopy(nil, c, d, lastGood{}, now)) == 0 {
		t.Fatal("no offline startup")
	}
	c.UseStale = false
	if len(hostsCopy(nil, c, d, lastGood{}, now)) > 0 {
		t.Fatal("TTL ignored")
	}
	c.UseStale = true
	c.CacheTTL = 0
	if len(hostsCopy(nil, c, d, lastGood{}, now)) > 0 {
		t.Fatal("cache disabled")
	}
}
func TestUpgradeDefaults(t *testing.T) {
	old := []byte("# Имя и порт сервера берутся из Endpoint, ключ из PublicKey.\nwireguard_config: /etc/wireguard/wg0.conf\nstartup_only: true\n")
	if !previousDefaults(old) || previousDefaults(append(old, '#')) || previousDefaults(defaults) {
		t.Fatal("incorrect migration selection")
	}
	for _, extra := range []string{"mode: watchdog\nstartup_only: true", "mode: watchdog\nfailure_timeout: 20s", "mode: invalid"} {
		if _, err := fixture(t, testConf, extra); err == nil {
			t.Fatal("accepted", extra)
		}
	}
	legacy, err := fixture(t, testConf, "startup_only: true")
	if err != nil || !legacy.StartupOnly || legacy.Mode != "startup" {
		t.Fatal(err, legacy.Mode)
	}
	if slices.Contains(splitLines(unit), "RemainAfterExit=yes") {
		t.Fatal("watchdog unit must not set RemainAfterExit=yes")
	}
}

func splitLines(b []byte) []string {
	var lines []string
	start := 0
	for i, c := range b {
		if c == '\n' {
			lines = append(lines, string(b[start:i]))
			start = i + 1
		}
	}
	if start < len(b) {
		lines = append(lines, string(b[start:]))
	}
	return lines
}

func TestFastRouteLossFailover(t *testing.T) {
	m, w := newWatch(t)
	now := time.Now()
	w.s.Handshake = now
	w.s.Endpoint = v4
	m.sources.v4 = []netip.Addr{v4.Addr()}
	m.sources.v6 = []netip.Addr{v6.Addr()}
	m.sources.t4, m.sources.t6 = now, now
	// Healthy at t=0.
	if _, up := m.startup(t.Context(), now); !up {
		t.Fatal("expected healthy initial state")
	}
	// IPv4 route disappears; 1s flap should not switch immediately.
	w.routable = func(ep netip.AddrPort) bool { return ep == v6 }
	if d, up := m.startup(t.Context(), now.Add(5*time.Second)); up || len(w.changes) != 0 || d != 2*time.Second {
		t.Fatal("unexpected flap action", d, up, w.changes)
	}
	// After 2s unroutable confirmation, switches to IPv6 immediately without waiting 180s.
	if _, up := m.startup(t.Context(), now.Add(7*time.Second)); up || !slices.Equal(w.changes, []netip.AddrPort{v6}) {
		t.Fatal("expected fast route-loss switch", w.changes)
	}
}

func TestNetworkChangeFastProbe(t *testing.T) {
	m, w := newWatch(t)
	now := time.Now()
	w.s.Handshake = now
	w.s.Endpoint = v4
	m.sources.v4 = []netip.Addr{v4.Addr()}
	m.sources.v6 = []netip.Addr{v6.Addr()}
	m.sources.t4, m.sources.t6 = now, now
	if _, up := m.startup(t.Context(), now); !up {
		t.Fatal("expected healthy start")
	}
	// Network event at t=10s; silent peer should be probed after Keepalive+10s (31s), not 180s.
	w.routeIndex++
	m.startup(t.Context(), now.Add(10*time.Second))
	if d, up := m.startup(t.Context(), now.Add(20*time.Second)); !up || d > 21*time.Second || len(w.changes) != 0 {
		t.Fatal("premature switch or wrong delay", d, up, w.changes)
	}
	if _, up := m.startup(t.Context(), now.Add(41*time.Second)); up || !slices.Equal(w.changes, []netip.AddrPort{v6}) {
		t.Fatal("expected switch after silent network change", w.changes)
	}
	// If traffic/handshake arrives after network change, connection stays put.
	w.s.Handshake = now.Add(42 * time.Second)
	if _, up := m.startup(t.Context(), now.Add(43*time.Second)); !up {
		t.Fatal("expected recovery")
	}
	w.routeIndex++
	m.startup(t.Context(), now.Add(50*time.Second))
	w.s.RX += 256
	if _, up := m.startup(t.Context(), now.Add(85*time.Second)); !up || len(w.changes) != 1 {
		t.Fatal("disturbed working peer after RX", w.changes)
	}
}

func TestInitialEmptyEndpointAndBackoff(t *testing.T) {
	m, w := newWatch(t)
	now := time.Now()
	w.s.Endpoint = netip.AddrPort{}
	m.sources.v4 = []netip.Addr{v4.Addr()}
	m.sources.v6 = []netip.Addr{v6.Addr()}
	m.sources.t4, m.sources.t6 = now, now
	// Immediately assigns first candidate when runtime peer has no endpoint.
	if _, up := m.startup(t.Context(), now); up || !slices.Equal(w.changes, []netip.AddrPort{v4}) {
		t.Fatal("expected immediate endpoint assignment", w.changes)
	}
	// Exhausting all endpoints enters exponential backoff instead of thrashing.
	if _, up := m.startup(t.Context(), now.Add(30*time.Second)); up || !slices.Equal(w.changes, []netip.AddrPort{v4, v6}) {
		t.Fatal("expected second candidate", w.changes)
	}
	d1, _ := m.startup(t.Context(), now.Add(60*time.Second))
	if d1 != 5*time.Second {
		t.Fatalf("expected 5s initial backoff, got %v", d1)
	}
	// Next round tries v4 again, then backs off to 10s.
	m.startup(t.Context(), now.Add(65*time.Second))
	d2, _ := m.startup(t.Context(), now.Add(95*time.Second))
	if d2 != 10*time.Second {
		t.Fatalf("expected 10s backoff, got %v", d2)
	}
	// Actual path changes can end a pause between rounds.
	w.routeIndex++
	if d3, _ := m.startup(t.Context(), now.Add(97*time.Second)); d3 != 2*time.Second {
		t.Fatalf("expected immediate retry after network change, got %v", d3)
	}
}

func TestRXWithoutHandshakeBounded(t *testing.T) {
	m, w := newWatch(t)
	now := time.Now()
	w.s.Handshake = now
	w.s.Endpoint = v4
	m.sources.v4 = []netip.Addr{v4.Addr()}
	m.sources.v6 = []netip.Addr{v6.Addr()}
	m.sources.t4, m.sources.t6 = now, now
	m.startup(t.Context(), now)
	// RX within 180s keeps tunnel alive.
	w.s.RX += 100
	if _, up := m.startup(t.Context(), now.Add(150*time.Second)); !up {
		t.Fatal("expected RX within 180s to hold")
	}
	// RX past 180s from last handshake cannot extend contact forever.
	w.s.RX += 100
	if _, up := m.startup(t.Context(), now.Add(331*time.Second)); up || !slices.Equal(w.changes, []netip.AddrPort{v6}) {
		t.Fatal("stale handshake with RX should fail over", w.changes)
	}
}

func TestHostsCopyOrdersRoutableFirst(t *testing.T) {
	m, _ := newWatch(t)
	c := m.c
	now := time.Now()
	d := dnsConfig{Peer: c.Peer, Host: c.Host, Port: c.Port, A: []netip.Addr{v4.Addr()}, AAAA: []netip.Addr{v6.Addr()}, Updated4: now, Updated6: now}
	last := lastGood{Peer: c.Peer, Host: c.Host, Endpoint: v4, Verified: now}
	// Only IPv6 is routable -> IPv6 must appear before IPv4 in hosts file.
	b := hostsCopyWithRoutes(nil, c, d, last, now, func(a netip.Addr) bool { return a == v6.Addr() })
	s := string(b)
	i6 := strings.Index(s, v6.Addr().String())
	i4 := strings.Index(s, v4.Addr().String())
	if i6 < 0 || i4 < 0 || i6 > i4 {
		t.Fatalf("expected IPv6 before IPv4, got:\n%s", s)
	}
}

func TestEventStormPreservesTrial(t *testing.T) {
	m, w := newWatch(t)
	now := time.Now()
	w.s.TX = 148
	m.sources.v4 = []netip.Addr{v4.Addr()}
	m.sources.v6 = []netip.Addr{v6.Addr()}
	m.sources.t4, m.sources.t6 = now, now
	for sec := 0; sec < 24; sec++ {
		// Even a new gateway and DNS refresh may not abort a trial.
		w.routeIndex++
		m.notifyDNSChange()
		m.startup(t.Context(), now.Add(time.Duration(sec)*time.Second))
		if len(w.changes) != sec/12 {
			t.Fatal(sec, w.changes)
		}
	}
}
func TestUnrelatedEventsAndLookupErrors(t *testing.T) {
	m, w := newWatch(t)
	now := time.Now()
	w.s.Handshake = now
	m.sources.v6 = []netip.Addr{v6.Addr()}
	m.sources.t6 = now
	for sec := 0; sec < 180; sec++ {
		// Netlink can wake the loop without changing the selected path.
		w.unknownRoute = sec >= 8 && sec < 50
		if _, ok := m.startup(t.Context(), now.Add(time.Duration(sec)*time.Second)); !ok || len(w.changes) != 0 {
			t.Fatal(sec, w.changes)
		}
	}
}
func TestOldUnitMigration(t *testing.T) {
	path := t.TempDir() + "/manager.service"
	old := strings.Replace(string(unit), "Type=simple\n", "Type=simple\nRemainAfterExit=yes\n", 1)
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(path, old)
	ok, legacy, err := inspectUnit(path)
	if !ok || err != nil || string(legacy) != old {
		t.Fatal("old unit", err)
	}
	for range 2 {
		if err := saveUnitBackup(path, legacy); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := os.ReadFile(path + ".pre-upgrade"); err != nil || string(b) != old {
		t.Fatal("backup", err)
	}
	write(path+".pre-upgrade", "custom")
	if saveUnitBackup(path, legacy) == nil {
		t.Fatal("overwrote custom backup")
	}
	write(path, old+"# custom\n")
	if _, _, err := inspectUnit(path); err == nil {
		t.Fatal("accepted custom unit")
	}
	write(path, string(unit))
	if ok, prev, err := inspectUnit(path); !ok || prev != nil || err != nil {
		t.Fatal("reinstall", err)
	}
}

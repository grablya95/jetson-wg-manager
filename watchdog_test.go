package main

import (
	"context"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"
)

type watchedFake struct {
	*fake
	starts, keepalives int
}

func (w *watchedFake) ensureLink(context.Context) error { w.starts++; return nil }
func (w *watchedFake) ensureKeepalive(s snapshot) error {
	w.keepalives++
	w.s.Keepalive = 25 * time.Second
	return nil
}
func (w *watchedFake) paths(candidates []netip.AddrPort, s snapshot) []path {
	var ps []path
	for _, candidate := range candidates {
		if candidate != s.Endpoint {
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
}

package main

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

var v4 = netip.MustParseAddrPort("192.0.2.1:51820")
var v6 = netip.MustParseAddrPort("[2001:db8::1]:51820")
var moved = netip.MustParseAddrPort("198.51.100.9:51820")

type fake struct {
	s                snapshot
	good             netip.AddrPort
	choices          []path
	changes          []netip.AddrPort
	afterProbe       func()
	errRead, errPing error
	routeOn          bool
	via              string
}

func (f *fake) read() (snapshot, error) { return f.s, f.errRead }
func (f *fake) ping(ctx context.Context, d time.Duration) (bool, error) {
	if f.afterProbe != nil {
		f.afterProbe()
	}
	return f.s.Endpoint == f.good && (f.via == "" || f.routeOn), f.errPing
}
func (f *fake) set(old snapshot, p netip.AddrPort) error {
	if !old.same(f.s) {
		return errors.New("external change")
	}
	f.changes = append(f.changes, p)
	f.s.Endpoint = p
	return nil
}
func (f *fake) paths(_ []netip.AddrPort, _ snapshot) []path { return f.choices }
func (f *fake) route(p path) error                          { f.routeOn = p.Via != ""; return nil }
func (f *fake) release() error                              { f.routeOn = false; return nil }
func (f *fake) activeRoute() bool                           { return f.routeOn }
func makeManager() (*manager, *fake) {
	f := &fake{s: snapshot{ID: 5, Endpoint: v4}, good: v6, choices: []path{{Endpoint: v6}}}
	return &manager{c: Config{Trial: time.Second, Timeout: time.Second, Interval: 10 * time.Second, Retry: 5 * time.Second, MaxRetry: 30 * time.Second, Failures: 3, Port: 51820}, sys: f, apply: true}, f
}
func TestObserveNeverWrites(t *testing.T) {
	m, f := makeManager()
	m.apply = false
	for range 6 {
		m.step(t.Context())
	}
	if len(f.changes) > 0 || f.routeOn {
		t.Fatal("unexpected write")
	}
}
func TestBothDirections(t *testing.T) {
	for _, pair := range [][2]netip.AddrPort{{v4, v6}, {v6, v4}} {
		m, f := makeManager()
		f.s.Endpoint, f.good = pair[0], pair[1]
		f.choices = []path{{Endpoint: f.good}}
		for range 2 {
			m.step(t.Context())
		}
		if len(f.changes) != 0 {
			t.Fatal("premature switch")
		}
		for range 5 {
			if _, ok := m.step(t.Context()); !ok {
				t.Fatal("failed to stay connected")
			}
		}
		if !slices.Equal(f.changes, []netip.AddrPort{pair[1]}) {
			t.Fatal(f.changes)
		}
	}
}
func TestLossResets(t *testing.T) {
	m, f := makeManager()
	for range 2 {
		m.step(t.Context())
	}
	f.good = v4
	m.step(t.Context())
	f.good = v6
	for range 2 {
		m.step(t.Context())
	}
	if len(f.changes) > 0 {
		t.Fatal("misses were not consecutive")
	}
}
func TestUnavailableAndRecovery(t *testing.T) {
	m, f := makeManager()
	f.errRead = os.ErrNotExist
	for range 4 {
		m.step(t.Context())
	}
	f.errRead = nil
	f.choices = nil
	for range 9 {
		d, _ := m.step(t.Context())
		if d > m.c.MaxRetry {
			t.Fatal(d)
		}
	}
	if len(f.changes) > 0 {
		t.Fatal("switched without a route")
	}
	f.choices = []path{{Endpoint: v6}}
	if _, up := m.step(t.Context()); !up {
		t.Fatal("no recovery")
	}
}
func TestFailedTrialRollsBack(t *testing.T) {
	m, f := makeManager()
	m.c.Trial = 0
	ok, err := m.attempt(t.Context(), f.s, path{v6, "eth1"})
	if ok || err != nil || f.routeOn || !slices.Equal(f.changes, []netip.AddrPort{v6, v4}) {
		t.Fatal(ok, err, f)
	}
}
func TestRoamingWins(t *testing.T) {
	m, f := makeManager()
	f.afterProbe = func() { f.s.Endpoint = moved }
	ok, err := m.attempt(t.Context(), f.s, path{v6, "eth1"})
	if ok || err == nil || f.routeOn || f.s.Endpoint != moved || len(f.changes) != 1 {
		t.Fatal(ok, err, f)
	}
}
func TestProbeErrorIsNotAnOutage(t *testing.T) {
	m, f := makeManager()
	f.errPing = os.ErrPermission
	for range 6 {
		m.step(t.Context())
	}
	if len(f.changes) > 0 {
		t.Fatal("mutation after local failure")
	}
}
func TestActiveTrafficAndHandshake(t *testing.T) {
	m, f := makeManager()
	f.afterProbe = func() { f.s.RX += 100 }
	for range 6 {
		m.step(t.Context())
	}
	if m.misses != 0 || len(f.changes) > 0 {
		t.Fatal("ignored RX")
	}
	m.noEchoSince = time.Now().Add(-151 * time.Second)
	m.step(t.Context())
	if m.misses != 1 {
		t.Fatal("one-way stream suppressed checks forever")
	}
	f.afterProbe = func() { f.s.Handshake = time.Now() }
	m.step(t.Context())
	if m.misses != 0 {
		t.Fatal("ignored a new handshake")
	}
}
func TestTemporaryPath(t *testing.T) {
	m, f := makeManager()
	f.via = "eth1"
	f.good = v4
	f.choices = []path{{v4, "eth1"}}
	for range 5 {
		m.step(t.Context())
	}
	if !f.routeOn || len(f.changes) != 0 {
		t.Fatal("same IP, different path")
	}
	f.errRead = os.ErrNotExist
	m.step(t.Context())
	if f.routeOn {
		t.Fatal("orphaned lease")
	}
}
func TestCandidateOrderTTLAndCache(t *testing.T) {
	c := Config{Port: v4.Port(), Peer: "test", Refresh: time.Minute, CacheTTL: time.Hour, pins: []netip.Addr{v4.Addr()}}
	now := time.Now()
	file := filepath.Join(t.TempDir(), "verified")
	if err := atomicWrite(file, lastGood{c.Peer, "", moved, now}); err != nil {
		t.Fatal(err)
	}
	s := sourceList{last: readLast(file, c)}
	s.update(answer{false, []netip.Addr{v6.Addr(), v6.Addr(), netip.MustParseAddr("::1")}}, now)
	s.update(answer{true, []netip.Addr{netip.MustParseAddr("10.1.1.1")}}, now)
	if got := s.list(c, v4, now); !slices.Equal(got, []netip.AddrPort{v6, moved, v4}) {
		t.Fatal(got)
	}
	if got := s.list(c, v4, now.Add(2*time.Hour)); !slices.Equal(got, []netip.AddrPort{v4}) {
		t.Fatal(got)
	}
	c.Peer = "different"
	if readLast(file, c).Endpoint.IsValid() {
		t.Fatal("foreign cache accepted")
	}
}
func TestConfig(t *testing.T) {
	b, err := os.ReadFile("config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c, err := parseConfig(b)
	if err != nil || len(c.pins) != 2 || c.Timeout != 2*time.Second {
		t.Fatal(err)
	}
	if _, err := readConfig("config.template.yaml"); err == nil {
		t.Fatal("unfilled template accepted")
	}
	for _, s := range []string{"unknown_field: true", "port: 22", "---\ninterface: wg1"} {
		if _, err := parseConfig(append(b, []byte("\n"+s)...)); err == nil {
			t.Fatal(s)
		}
	}
}

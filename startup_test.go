package main

import (
	"bytes"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const testPeer = "hSDwCYkwp1R0i33ctD73Wg2/Og0mOBr066SpjqqbTmo="
const testConf = "[Interface]\r\nPrivateKey = SECRET\r\nPostUp = never-run-this\n[Peer]\nPublicKey = " + testPeer + " # server\nPresharedKey = SECRET\nEndpoint = Vpn.Example.org:51820 # edge\nPersistentKeepalive = 21\n"

func fixture(t *testing.T, body, extra string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wg0.conf")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return parseConfig([]byte("wireguard_config: '" + strings.ReplaceAll(path, "'", "''") + "'\n" + extra))
}
func TestImportAutomatic(t *testing.T) {
	c, e := fixture(t, testConf, "")
	if e != nil || c.Peer != testPeer || c.Host != "vpn.example.org" || c.Port != 51820 || c.Interface != "wg0" || c.target.IsValid() || c.StartupOnly || c.Mode != "watchdog" {
		t.Fatal(e)
	}
	for _, addr := range []netip.AddrPort{v4, v6} {
		c, e = fixture(t, strings.Replace(testConf, "Vpn.Example.org:51820", addr.String(), 1), "")
		if e != nil || len(c.pins) != 1 || c.pins[0] != addr.Addr() || c.Host != "" {
			t.Fatal(e)
		}
	}
}
func TestImportRejectAmbiguity(t *testing.T) {
	multi := testConf + "\n[Peer]\nPublicKey=other\nEndpoint=example.org:1234\n"
	for _, body := range []string{multi, "[Interface]\nPrivateKey=SECRET\n", testConf + "Endpoint=abc:1\n", strings.Replace(testConf, ":51820", ":SECRET", 1)} {
		if _, err := fixture(t, body, ""); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatal("invalid input or sensitive error")
		}
	}
	if _, err := fixture(t, multi, "peer_public_key: "+testPeer); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture(t, testConf, "startup_only: false"); err == nil {
		t.Fatal("continuous mode requires an explicit probe")
	}
}
func TestStartupHandshake(t *testing.T) {
	now := time.Now()
	for _, pair := range [][2]netip.AddrPort{{v4, v6}, {v6, v4}} {
		m, f := makeManager()
		m.c.StartupOnly = true
		m.c.WireGuard = defaultWG
		f.errPing = os.ErrPermission
		f.s.Endpoint = pair[0]
		f.s.TX = 148
		f.choices = []path{{Endpoint: pair[1]}}
		if _, ok := m.startup(t.Context(), now); ok || len(f.changes) != 0 {
			t.Fatal("premature success")
		}
		if _, ok := m.startup(t.Context(), now.Add(2*time.Second)); ok || !slices.Equal(f.changes, []netip.AddrPort{pair[1]}) {
			t.Fatal(f.changes)
		}
		f.s.Handshake = now.Add(3 * time.Second)
		if _, ok := m.startup(t.Context(), now.Add(4*time.Second)); !ok || len(f.changes) != 1 {
			t.Fatal("no success")
		}
	}
}
func TestAlreadyConnectedOrIdle(t *testing.T) {
	now := time.Now()
	m, f := makeManager()
	m.c.StartupOnly = true
	m.c.WireGuard = defaultWG
	f.errPing = os.ErrPermission
	f.s.Handshake = now.Add(-10 * time.Second)
	if _, ok := m.step(t.Context()); !ok || len(f.changes) > 0 {
		t.Fatal("disturbed connected peer")
	}
	m, f = makeManager()
	for _, at := range []time.Time{now, now.Add(time.Minute)} {
		if _, ok := m.startup(t.Context(), at); ok || len(f.changes) > 0 {
			t.Fatal("changed idle peer without traffic")
		}
	}
	f.s.Handshake = now.Add(-time.Hour)
	if _, ok := m.startup(t.Context(), now.Add(2*time.Minute)); !ok {
		t.Fatal("new handshake despite clock jump should count")
	}
}
func TestOldHandshakeNotReused(t *testing.T) {
	now := time.Now()
	m, f := makeManager()
	f.s.Handshake = now.Add(-time.Hour)
	for _, at := range []time.Time{now, now.Add(time.Minute), now.Add(61 * time.Second)} {
		if _, ok := m.startup(t.Context(), at); ok {
			t.Fatal("accepted stale handshake")
		}
	}
	if len(f.changes) != 1 {
		t.Fatal(f.changes)
	}
}
func TestPersistentAnswersAndBootstrap(t *testing.T) {
	c, err := fixture(t, testConf, "")
	if err != nil {
		t.Fatal(err)
	}
	c.UseStale = false
	file := filepath.Join(t.TempDir(), "dns-cache.yaml")
	d := loadDNS(file, c)
	now := time.Now()
	for _, a := range []answer{{true, []netip.Addr{v4.Addr(), v4.Addr(), netip.MustParseAddr("127.0.0.1")}}, {false, []netip.Addr{v6.Addr()}}, {true, nil}, {false, nil}} {
		if err := d.remember(file, c, a, now); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := os.ReadFile(file)
	if bytes.Contains(raw, []byte("SECRET")) {
		t.Fatal("private material persisted")
	}
	saved := loadDNS(file, c)
	if len(saved.A) != 1 || len(saved.AAAA) != 1 {
		t.Fatal(string(raw))
	}
	orig := []byte("127.0.0.1 localhost\n")
	data := hostsCopy(orig, c, saved, lastGood{}, now)
	if !bytes.HasPrefix(data, orig) || !bytes.Contains(data, []byte("192.0.2.1\tvpn.example.org")) || !bytes.Contains(data, []byte("2001:db8::1\tvpn.example.org")) {
		t.Fatal(string(data))
	}
	if hostsCopy(data, c, saved, lastGood{}, now) != nil || hostsCopy(orig, c, saved, lastGood{}, now.Add(25*time.Hour)) != nil {
		t.Fatal("overrode hosts or expired addresses")
	}
	if err := saved.remember(file, c, answer{true, []netip.Addr{moved.Addr()}}, now.Add(20*time.Hour)); err != nil {
		t.Fatal(err)
	}
	list := sourceList{saved: loadDNS(file, c)}
	if got := list.list(c, v6, now.Add(25*time.Hour)); !slices.Equal(got, []netip.AddrPort{moved}) {
		t.Fatal(got)
	}
	c.Peer = "other"
	if len(loadDNS(file, c).A) > 0 {
		t.Fatal("reused another peer's addresses")
	}
}
func TestInstallFiles(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "config.yaml")
	if err := installFile(p, defaults, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := checkDestination(p, defaults); !ok || err != nil {
		t.Fatal(err)
	}
	if _, err := checkDestination(p, unit); err == nil {
		t.Fatal("custom config not protected")
	}
	if !bytes.Contains(unit, []byte("config.yaml -apply")) || !bytes.Contains(defaults, []byte("mode: watchdog")) {
		t.Fatal("wrong defaults")
	}
}

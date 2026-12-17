package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const defaultConfig = "/etc/wg-endpoint-manager/config.yaml"
const defaultWG = "/etc/wireguard/wg0.conf"

type Config struct {
	Mode           string        `yaml:"mode"`
	FailureTimeout time.Duration `yaml:"failure_timeout"`
	UseStale       bool          `yaml:"use_stale_cache"`
	WireGuard      string        `yaml:"wireguard_config"`

	Interface   string        `yaml:"interface"`
	Peer        string        `yaml:"peer_public_key"`
	Probe       string        `yaml:"tunnel_ip"`
	Host        string        `yaml:"hostname"`
	Port        uint16        `yaml:"port"`
	Static      []string      `yaml:"fallback_ips"`
	Uplinks     []string      `yaml:"alternate_uplinks"`
	Interval    time.Duration `yaml:"check_interval"`
	Timeout     time.Duration `yaml:"ping_timeout"`
	Failures    int           `yaml:"failed_checks"`
	Trial       time.Duration `yaml:"trial_timeout"`
	Retry       time.Duration `yaml:"retry_interval"`
	MaxRetry    time.Duration `yaml:"max_retry_interval"`
	Refresh     time.Duration `yaml:"dns_refresh"`
	CacheTTL    time.Duration `yaml:"cache_ttl"`
	StartupOnly bool          `yaml:"startup_only"`

	key    wgtypes.Key
	target netip.Addr
	pins   []netip.Addr
}

var ifaceName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,14}$`)
var dnsName = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func readConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if path == defaultConfig && errors.Is(err, os.ErrNotExist) {
		return parseConfig([]byte("wireguard_config: " + defaultWG))
	}
	if err != nil {
		return Config{}, err
	}
	return parseConfig(b)
}
func parseConfig(b []byte) (Config, error) {
	c := Config{UseStale: true, FailureTimeout: 180 * time.Second, Interval: 30 * time.Second, Timeout: 2 * time.Second, Failures: 3,
		Trial: 12 * time.Second, Retry: 5 * time.Second, MaxRetry: 30 * time.Second, Refresh: 5 * time.Minute, CacheTTL: 24 * time.Hour}
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil {
		return c, err
	}
	if d.Decode(new(any)) != io.EOF {
		return c, errors.New("expected exactly one YAML document")
	}
	if c.WireGuard == "" && c.Interface == "" && c.Host == "" && c.Port == 0 {
		c.WireGuard = defaultWG
	}
	var fields map[string]any
	if err := yaml.Unmarshal(b, &fields); err != nil {
		return c, err
	}
	if _, legacy := fields["startup_only"]; legacy {
		if c.Mode != "" {
			return c, errors.New("use either mode or startup_only")
		}
		if c.StartupOnly {
			c.Mode = "startup"
		} else {
			c.Mode = "icmp"
		}
	}
	if c.Mode == "" {
		if c.Probe != "" {
			c.Mode = "icmp"
		} else {
			c.Mode = "watchdog"
		}
	}
	switch c.Mode {
	case "watchdog":
		if c.WireGuard == "" || c.Probe != "" || len(c.Uplinks) > 0 || c.FailureTimeout < 150*time.Second || c.FailureTimeout > time.Hour || c.Interval > c.FailureTimeout/2 {
			return c, errors.New("watchdog requires wireguard_config, no ICMP target or uplinks, failure_timeout 150s..1h and check_interval <= half of it")
		}
	case "startup":
		c.StartupOnly = true
	case "icmp":
	default:
		return c, errors.New("mode must be watchdog, startup or icmp")
	}
	if c.WireGuard != "" {
		if err := c.importPeer(); err != nil {
			return c, err
		}
	}
	k, err := wgtypes.ParseKey(c.Peer)
	if err != nil || k == (wgtypes.Key{}) {
		return c, errors.New("invalid peer_public_key")
	}
	c.key = k
	if !ifaceName.MatchString(c.Interface) || c.Port == 0 {
		return c, errors.New("invalid interface or port")
	}
	ip, err := netip.ParseAddr(c.Probe)
	if c.Probe == "" && (c.StartupOnly || c.Mode == "watchdog") && c.WireGuard != "" {
		ip = netip.Addr{}
	} else if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return c, errors.New("tunnel_ip must be an IPv4 unicast address of the remote peer")
	}
	c.target = ip
	c.Host = strings.TrimSuffix(strings.ToLower(c.Host), ".")
	if c.Host != "" && (!dnsName.MatchString(c.Host) || len(c.Host) > 253) {
		return c, errors.New("invalid hostname")
	}
	if len(c.Static) > 6 || (len(c.Static) == 0 && c.Host == "") {
		return c, errors.New("expected hostname or up to six fallback_ips")
	}
	for _, s := range c.Static {
		a, e := netip.ParseAddr(s)
		if e != nil || a.Zone() != "" || a.Is4In6() || !a.IsGlobalUnicast() || a == ip {
			return c, fmt.Errorf("invalid fallback address %q", s)
		}
		c.pins = append(c.pins, a)
	}
	if len(c.Uplinks) > 4 || (len(c.Uplinks) > 0 && len(c.Static) == 0) {
		return c, errors.New("alternate_uplinks requires pinned IPs and at most four interfaces")
	}
	if c.StartupOnly && len(c.Uplinks) > 0 {
		return c, errors.New("startup_only cannot own temporary routes")
	}
	for _, v := range c.Uplinks {
		if !ifaceName.MatchString(v) || v == c.Interface || v == "lo" {
			return c, errors.New("bad alternate uplink name")
		}
	}
	s := time.Second
	if c.Failures < 2 || c.Failures > 10 || c.Interval < 3*s || c.Interval > 10*time.Minute ||
		c.Timeout < s || c.Timeout > 10*s || c.Trial < 2*c.Timeout+s || c.Trial > 60*s ||
		c.Retry < 2*s || c.MaxRetry < c.Retry || c.MaxRetry > 10*time.Minute ||
		c.Refresh < 30*s || c.Refresh > 24*time.Hour || (c.CacheTTL != 0 && c.CacheTTL < time.Minute) || c.CacheTTL > 30*24*time.Hour {
		return c, errors.New("invalid retry, ping, DNS, cache or timing limits; see README")
	}
	return c, nil
}

package main

import (
	"net/netip"
	"os"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"
)

// Additional machine-managed configuration. The two DNS families expire
// independently. An empty answer never deletes the other working address.
type dnsConfig struct {
	Host     string       `yaml:"hostname"`
	Peer     string       `yaml:"peer_public_key"`
	Port     uint16       `yaml:"port"`
	A        []netip.Addr `yaml:"A,omitempty"`
	AAAA     []netip.Addr `yaml:"AAAA,omitempty"`
	Updated4 time.Time    `yaml:"updated_ipv4,omitempty"`
	Updated6 time.Time    `yaml:"updated_ipv6,omitempty"`
}

func loadDNS(file string, c Config) dnsConfig {
	blank := dnsConfig{Host: c.Host, Peer: c.Peer, Port: c.Port}
	var d dnsConfig
	if c.CacheTTL == 0 || c.Host == "" {
		return blank
	}
	b, err := os.ReadFile(file)
	if err != nil || yaml.Unmarshal(b, &d) != nil || d.Host != c.Host || d.Port != c.Port || d.Peer != c.Peer {
		return blank
	}
	d.A = filterDNS(answer{true, d.A})
	d.AAAA = filterDNS(answer{false, d.AAAA})
	return d
}
func filterDNS(a answer) []netip.Addr {
	var out []netip.Addr
	for _, v := range a.ips {
		ip := v.Unmap()
		if ip.Is4() == a.v4 && public(ip) && !slices.Contains(out, ip) {
			out = append(out, ip)
		}
		if len(out) == 3 {
			break
		}
	}
	return out
}

func (d *dnsConfig) remember(file string, c Config, a answer, now time.Time) error {
	if c.CacheTTL == 0 || c.Host == "" {
		return nil
	}
	ips := filterDNS(a)
	if len(ips) == 0 {
		return nil
	}
	next := *d
	list, stamp := &next.AAAA, &next.Updated6
	if a.v4 {
		list, stamp = &next.A, &next.Updated4
	}
	age := now.Sub(*stamp)
	if slices.Equal(*list, ips) && age >= 0 && age < min(c.CacheTTL/2, time.Hour) {
		return nil
	}
	*list, *stamp = ips, now.UTC()
	b, err := yaml.Marshal(next)
	if err != nil {
		return err
	}
	if err = writeBytes(file, b); err != nil {
		return err
	}
	*d = next
	return nil
}

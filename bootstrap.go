package main

import (
	"bytes"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const hostsFile = "/run/wg-endpoint-manager/hosts"

func dnsPath(c Config) string {
	if c.Interface == "wg0" {
		return "/var/lib/wg-endpoint-manager/dns-cache.yaml"
	}
	return filepath.Join("/var/lib/wg-endpoint-manager", c.Interface+"-dns.yaml")
}

// Preserve explicit system mappings. Do not write to /etc/hosts. A systemd
// service-local mount makes this copy visible to wg-quick only at startup.
func hostsCopy(original []byte, c Config, d dnsConfig, last lastGood, now time.Time) []byte {
	if c.Host == "" || !dnsName.MatchString(c.Host) || c.Host != d.Host || c.Peer != d.Peer || c.Port != d.Port || c.CacheTTL <= 0 {
		return nil
	}
	for _, line := range strings.Split(string(original), "\n") {
		entry, _, _ := strings.Cut(line, "#")
		for i, name := range strings.Fields(entry) {
			if i > 0 && strings.EqualFold(strings.TrimSuffix(name, "."), c.Host) {
				return nil
			}
		}
	}
	sources := sourceList{saved: d, last: last}
	var out bytes.Buffer
	for _, ep := range sources.list(c, netip.AddrPort{}, now) {
		if !public(ep.Addr()) {
			continue
		}
		fmt.Fprintf(&out, "%s\t%s\n", ep.Addr(), c.Host)
	}
	if out.Len() == 0 {
		return nil
	}
	return append(append(bytes.Clone(original), '\n'), out.Bytes()...)
}
func prepareHosts() error {
	if err := os.Remove(hostsFile); err != nil && !os.IsNotExist(err) {
		return err
	}
	c, err := readConfig(defaultConfig)
	if err != nil {
		return err
	}
	if c.Interface != "wg0" || c.WireGuard != defaultWG || c.Host == "" || (!c.StartupOnly && c.Mode != "watchdog") {
		return nil
	}
	data, err := os.ReadFile("/etc/hosts")
	if err != nil {
		return err
	}
	last := readLast("/var/lib/wg-endpoint-manager/wg0.json", c)
	b := hostsCopy(data, c, loadDNS(dnsPath(c), c), last, time.Now())
	if len(b) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(hostsFile), 0700); err != nil {
		return err
	}
	return writeBytes(hostsFile, b)
}

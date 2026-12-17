package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Inspect only public peer settings. Never execute hooks or include raw lines
// in errors: the input also contains PrivateKey and PresharedKey.
func (c *Config) importPeer() error {
	name := strings.TrimSuffix(filepath.Base(c.WireGuard), ".conf")
	if !filepath.IsAbs(c.WireGuard) || !strings.HasSuffix(c.WireGuard, ".conf") || !ifaceName.MatchString(name) || (c.Interface != "" && c.Interface != name) {
		return errors.New("wireguard_config must be an absolute <interface>.conf path matching interface")
	}
	if c.Host != "" || c.Port != 0 {
		return errors.New("hostname and port are read from wireguard_config")
	}
	c.Interface = name
	file, err := os.Open(c.WireGuard)
	if err != nil {
		return err
	}
	defer file.Close()
	type peer struct{ key, endpoint string }
	var peers []peer
	var current *peer
	sc := bufio.NewScanner(file)
	sc.Buffer(nil, 1024*1024)
	for sc.Scan() {
		raw, _, _ := strings.Cut(sc.Text(), "#")
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[") {
			current = nil
			if strings.EqualFold(line, "[Peer]") {
				peers = append(peers, peer{})
				current = &peers[len(peers)-1]
			}
			continue
		}
		if current == nil {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		var field *string
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "publickey":
			field = &current.key
		case "endpoint":
			field = &current.endpoint
		default:
			continue
		}
		if *field != "" || strings.TrimSpace(v) == "" {
			return errors.New("empty or repeated peer setting")
		}
		*field = strings.TrimSpace(v)
	}
	if err = sc.Err(); err != nil {
		return err
	}
	var selected *peer
	for i, p := range peers {
		if p.endpoint == "" || c.Peer != "" && p.key != c.Peer {
			continue
		}
		if selected != nil {
			return errors.New("multiple peers with Endpoint: set peer_public_key in config.yaml")
		}
		selected = &peers[i]
	}
	if selected == nil || selected.key == "" {
		return errors.New("expected a peer with PublicKey and Endpoint")
	}
	c.Peer = selected.key
	host, port, err := net.SplitHostPort(selected.endpoint)
	if err != nil || host == "" {
		return errors.New("invalid Endpoint: expected host:port or [IPv6]:port")
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return fmt.Errorf("invalid Endpoint port in %s", c.WireGuard)
	}
	c.Port = uint16(n)
	if ip, e := netip.ParseAddr(host); e == nil {
		c.Static = append([]string{ip.String()}, c.Static...)
	} else {
		c.Host = host
	}
	return nil
}

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"syscall"
	"time"

	nl "github.com/vishvananda/netlink"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

type linuxSystem struct {
	c         Config
	ownerFile string
	owned     *routeLease
}

// wgctrl is opened anew so a WireGuard module loaded after the service is visible.
func (l *linuxSystem) read() (snapshot, error) {
	var s snapshot
	dev, err := net.InterfaceByName(l.c.Interface)
	if err != nil {
		return s, err
	}
	if dev.Flags&net.FlagUp == 0 {
		return s, errors.New("interface is down")
	}
	client, err := wgctrl.New()
	if err != nil {
		return s, err
	}
	defer client.Close()
	d, err := client.Device(l.c.Interface)
	if err != nil {
		return s, err
	}
	if d.Type != wgtypes.LinuxKernel {
		return s, errors.New("only Linux kernel WireGuard is supported")
	}
	owner := -1
	if l.c.target.IsValid() {
		dest := net.IP(l.c.target.AsSlice())
		rt, err := nl.RouteGet(dest)
		if err != nil || len(rt) == 0 || rt[0].LinkIndex != dev.Index || rt[0].Type != unix.RTN_UNICAST {
			return s, errors.New("tunnel_ip must route to the configured tunnel")
		}
		// WireGuard selects the longest matching AllowedIPs entry.
		best := -1
		for i, p := range d.Peers {
			for _, network := range p.AllowedIPs {
				n, _ := network.Mask.Size()
				if n > best && network.Contains(dest) {
					best, owner = n, i
				}
			}
		}
		if owner < 0 || d.Peers[owner].PublicKey != l.c.key {
			return s, errors.New("configured peer does not own tunnel_ip")
		}
	} else {
		for i := range d.Peers {
			if d.Peers[i].PublicKey == l.c.key {
				owner = i
				break
			}
		}
		if owner < 0 {
			return s, errors.New("configured public key not present on interface")
		}
	}
	p := d.Peers[owner]
	var ep netip.AddrPort
	if p.Endpoint == nil {
		if l.c.target.IsValid() {
			return s, errors.New("no initial endpoint; use a numeric Endpoint in wg0.conf")
		}
	} else {
		a := p.Endpoint.AddrPort()
		if !a.IsValid() || a.Addr().Zone() != "" || a.Port() == 0 {
			return s, errors.New("invalid runtime endpoint")
		}
		ep = netip.AddrPortFrom(a.Addr().Unmap(), a.Port())
	}
	s = snapshot{ID: dev.Index, Local: d.PublicKey.String(), Mark: d.FirewallMark, Endpoint: ep, Handshake: p.LastHandshakeTime, RX: p.ReceiveBytes, TX: p.TransmitBytes, Keepalive: p.PersistentKeepaliveInterval}
	return s, nil
}

func (l *linuxSystem) routeTo(s snapshot) (endpointRoute, bool) {
	routes, err := nl.RouteGetWithOptions(net.IP(s.Endpoint.Addr().AsSlice()), &nl.RouteGetOptions{Mark: uint32(s.Mark)})
	if err != nil {
		return endpointRoute{}, errors.Is(err, unix.ENETUNREACH) || errors.Is(err, unix.EHOSTUNREACH)
	}
	if len(routes) == 0 {
		return endpointRoute{}, false
	}
	r := routes[0]
	if r.Type != unix.RTN_UNICAST || r.LinkIndex == s.ID {
		return endpointRoute{}, true
	}
	if r.LinkIndex <= 0 {
		return endpointRoute{}, false
	}
	return endpointRoute{Index: r.LinkIndex, Gateway: addr(r.Gw), Source: addr(r.Src)}, true
}

func (l *linuxSystem) set(expect snapshot, ep netip.AddrPort) error {
	s, err := l.read()
	if err != nil {
		return err
	}
	if !s.same(expect) || !l.c.target.IsValid() && (!s.Handshake.Equal(expect.Handshake) || s.RX > expect.RX) {
		return errors.New("runtime peer changed; skip write")
	}
	client, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer client.Close()
	return client.ConfigureDevice(l.c.Interface, wgtypes.Config{
		Peers: []wgtypes.PeerConfig{{PublicKey: l.c.key, UpdateOnly: true, Endpoint: net.UDPAddrFromAddrPort(ep)}},
	})
}

// Linux raw ICMP. Binding the socket prevents probes from following a route
// through the LAN if wg0 disappears. No shell, ping binary or DNS involved.
func (l *linuxSystem) ping(ctx context.Context, timeout time.Duration) (bool, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var bindErr error
		if err := c.Control(func(fd uintptr) {
			bindErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, l.c.Interface)
		}); err != nil {
			return err
		}
		return bindErr
	}}
	sock, err := lc.ListenPacket(ctx, "ip4:icmp", "0.0.0.0")
	if err != nil {
		return false, fmt.Errorf("open ICMP socket: %w", err)
	}
	defer sock.Close()
	if err = sock.SetDeadline(time.Now().Add(timeout)); err != nil {
		return false, err
	}
	stop := context.AfterFunc(ctx, func() { sock.Close() })
	defer stop()
	var nonce [20]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return false, err
	}
	msg := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{
		ID: int(binary.BigEndian.Uint16(nonce[:2])), Seq: int(binary.BigEndian.Uint16(nonce[2:4])), Data: nonce[4:],
	}}
	wire, err := msg.Marshal(nil)
	if err != nil {
		return false, err
	}
	dst := &net.IPAddr{IP: net.IP(l.c.target.AsSlice())}
	if _, err = sock.WriteTo(wire, dst); err != nil {
		if errors.Is(err, unix.ENETUNREACH) || errors.Is(err, unix.EHOSTUNREACH) || errors.Is(err, unix.EDESTADDRREQ) {
			return false, nil
		}
		return false, err
	}
	var buf [1500]byte
	for {
		n, from, e := sock.ReadFrom(buf[:])
		if errors.Is(e, os.ErrDeadlineExceeded) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		if n == len(wire) && buf[0] == 0 && buf[1] == 0 && bytes.Equal(buf[4:n], wire[4:]) && from.String() == dst.String() {
			return true, nil
		}
	}
}

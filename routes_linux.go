package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"slices"

	nl "github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Only used for explicitly enabled alternate uplinks. Never replace an
// existing route, touch a default route or add a route for a DNS answer.
const routeProto = 242
const routeMetric = 42642

func init() {
	routeFilter = func(a netip.Addr) bool {
		return lookup(a, 0) > 0
	}
}

type routeLease struct {
	Address netip.Addr
	Gateway netip.Addr
	Index   int
	Uplink  string
}

func family(a netip.Addr) int {
	if a.Is4() {
		return nl.FAMILY_V4
	}
	return nl.FAMILY_V6
}
func addr(ip net.IP) netip.Addr {
	a, _ := netip.AddrFromSlice(ip)
	return a.Unmap()
}
func lookup(a netip.Addr, mark int) int {
	routes, err := nl.RouteGetWithOptions(net.IP(a.AsSlice()), &nl.RouteGetOptions{Mark: uint32(mark)})
	if err != nil || len(routes) == 0 || routes[0].Type != unix.RTN_UNICAST {
		return 0
	}
	return routes[0].LinkIndex
}
func exact(r nl.Route, a netip.Addr) bool {
	if r.Dst == nil {
		return false
	}
	n, _ := r.Dst.Mask.Size()
	return n == a.BitLen() && addr(r.Dst.IP) == a
}
func alternate(a netip.Addr, name string) (routeLease, bool) {
	var v routeLease
	iface, e := net.InterfaceByName(name)
	if e != nil || iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
		return v, false
	}
	rs, e := nl.RouteList(nil, family(a))
	if e != nil {
		return v, false
	}
	best := -1
	for _, r := range rs {
		if exact(r, a) {
			return routeLease{}, false
		}
		if r.Dst != nil {
			if n, _ := r.Dst.Mask.Size(); n != 0 {
				continue
			}
		}
		if r.Table != unix.RT_TABLE_MAIN || r.LinkIndex != iface.Index || r.Type != unix.RTN_UNICAST || len(r.MultiPath) != 0 {
			continue
		}
		gw := addr(r.Gw)
		if !gw.IsValid() || gw.IsUnspecified() || gw.BitLen() != a.BitLen() {
			continue
		}
		if best == -1 || r.Priority < best {
			best = r.Priority
			v = routeLease{a, gw, iface.Index, name}
		}
	}
	return v, best >= 0
}
func (l *linuxSystem) paths(ips []netip.AddrPort, s snapshot) []path {
	var normal, other []path
	for _, ep := range ips {
		a := ep.Addr()
		index := lookup(a, s.Mark)
		if index == s.ID {
			continue
		}
		if index > 0 && ep != s.Endpoint {
			normal = append(normal, path{Endpoint: ep})
		}
		if s.Mark != 0 || !slices.Contains(l.c.pins, a) {
			continue
		}
		for _, name := range l.c.Uplinks {
			if v, ok := alternate(a, name); ok && v.Index != index && v.Index != s.ID {
				p := path{ep, name}
				if !slices.Contains(other, p) {
					other = append(other, p)
				}
			}
		}
	}
	return append(normal, other...)
}
func (v routeLease) route() nl.Route {
	a := v.Address
	return nl.Route{Dst: &net.IPNet{IP: net.IP(a.AsSlice()), Mask: net.CIDRMask(a.BitLen(), a.BitLen())},
		Gw: net.IP(v.Gateway.AsSlice()), LinkIndex: v.Index, Table: unix.RT_TABLE_MAIN,
		Type: unix.RTN_UNICAST, Protocol: routeProto, Priority: routeMetric, Scope: nl.SCOPE_UNIVERSE}
}
func (l *linuxSystem) activeRoute() bool { return l.owned != nil }

func (l *linuxSystem) route(p path) error {
	if l.owned != nil {
		return errors.New("route from previous trial still active")
	}
	if p.Via == "" {
		return nil
	}
	a := p.Endpoint.Addr()
	v, ok := alternate(a, p.Via)
	if !ok || !slices.Contains(l.c.pins, a) || !slices.Contains(l.c.Uplinks, p.Via) {
		return errors.New("alternate gateway unavailable")
	}
	if err := atomicWrite(l.ownerFile, v); err != nil {
		return err
	}
	r := v.route()
	if err := nl.RouteAdd(&r); err != nil {
		os.Remove(l.ownerFile)
		return fmt.Errorf("add %s via %s: %w", a, p.Via, err)
	}
	l.owned = &v
	if lookup(a, 0) != v.Index {
		if err := l.release(); err != nil {
			return err
		}
		return errors.New("host route shadowed by routing policy")
	}
	log.Printf("temporary host route for %s via %s", a, v.Uplink)
	return nil
}

func (l *linuxSystem) recoverRoute() error {
	b, e := os.ReadFile(l.ownerFile)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	var v routeLease
	if json.Unmarshal(b, &v) != nil || !v.Address.IsGlobalUnicast() || v.Index <= 0 || v.Gateway.BitLen() != v.Address.BitLen() {
		return errors.New("invalid route journal")
	}
	l.owned = &v
	return l.release()
}
func (l *linuxSystem) release() error {
	v := l.owned
	if v == nil {
		return nil
	}
	rs, err := nl.RouteList(nil, family(v.Address))
	if err != nil {
		return err
	}
	for _, r := range rs {
		if r.Table == unix.RT_TABLE_MAIN && exact(r, v.Address) && r.Protocol == routeProto && r.Priority == routeMetric &&
			r.LinkIndex == v.Index && addr(r.Gw) == v.Gateway && r.Type == unix.RTN_UNICAST {
			x := v.route()
			if err = nl.RouteDel(&x); err != nil && !errors.Is(err, unix.ESRCH) {
				return err
			}
			log.Printf("removed managed route for %s via %s", v.Address, v.Uplink)
		}
	}
	if e := os.Remove(l.ownerFile); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	l.owned = nil
	return nil
}

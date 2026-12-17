package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	nl "github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const wgUnit = "wg-quick@wg0.service"

func (l *linuxSystem) ensureLink(parent context.Context) error {
	if l.c.Interface != "wg0" || l.c.WireGuard != defaultWG {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, supervisorTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--no-pager", "--property=ActiveState", "--value", wgUnit).Output()
	if err != nil {
		return fmt.Errorf("query %s: %w", wgUnit, err)
	}
	state := strings.TrimSpace(string(out))
	iface, err := net.InterfaceByName("wg0")
	if err == nil {
		if iface.Flags&net.FlagUp != 0 || state != "active" {
			return nil
		}
		// Only bring up an administratively down device managed by wg-quick
		// if the expected WireGuard peer and link index still match.
		client, e := wgctrl.New()
		if e != nil {
			return e
		}
		defer client.Close()
		d, e := client.Device("wg0")
		if e != nil {
			return e
		}
		owned := false
		for _, p := range d.Peers {
			if p.PublicKey == l.c.key {
				owned = true
			}
		}
		if d.Type != wgtypes.LinuxKernel || recoveryAction(state, true, false, owned) != "up" {
			return nil
		}
		link, e := nl.LinkByIndex(iface.Index)
		if e != nil {
			return e
		}
		if link.Attrs().Name != "wg0" || link.Attrs().Flags&net.FlagUp != 0 {
			return nil
		}
		log.Print("bringing existing wg0 link up")
		return nl.LinkSetUp(link)
	}
	action := recoveryAction(state, false, false, false)
	if action == "" {
		return nil
	}
	if err = prepareHosts(); err != nil {
		log.Printf("refreshing cached hosts: %v", err)
	}
	// Don't treat a netlink error or an interface that reappeared as absence.
	if _, err = os.Stat("/sys/class/net"); err != nil {
		return err
	}
	if _, err = os.Stat("/sys/class/net/wg0"); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	log.Printf("wg0 missing: systemctl %s %s", action, wgUnit)
	out, err = exec.CommandContext(ctx, "systemctl", "--no-block", "--job-mode=fail", action, wgUnit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w (%s)", action, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// With no payload and keepalive disabled WireGuard may never initiate a
// handshake. Leave every existing nonzero keepalive interval alone.
func (l *linuxSystem) ensureKeepalive(expect snapshot) error {
	s, err := l.read()
	if err != nil {
		return err
	}
	if !s.same(expect) || s.Keepalive != 0 {
		return errors.New("runtime peer changed")
	}
	client, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer client.Close()
	interval := 25 * time.Second
	err = client.ConfigureDevice(l.c.Interface, wgtypes.Config{Peers: []wgtypes.PeerConfig{{
		PublicKey: l.c.key, UpdateOnly: true, PersistentKeepaliveInterval: &interval,
	}}})
	if err == nil {
		log.Print("watchdog enabled runtime keepalive (25s) for idle peer")
	}
	return err
}

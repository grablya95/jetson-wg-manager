package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	nl "github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func wake(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Changes merely trigger a probe. Ignore our own route changes and coalesce
// bursts. The periodic check also works if netlink subscriptions are lost.
func watch(ctx context.Context, iface string, events chan<- struct{}) {
	links := make(chan nl.LinkUpdate, 16)
	addrs := make(chan nl.AddrUpdate, 16)
	routes := make(chan nl.RouteUpdate, 32)
	if e := nl.LinkSubscribe(links, ctx.Done()); e != nil {
		log.Println("link events:", e)
		links = nil
	}
	if e := nl.AddrSubscribe(addrs, ctx.Done()); e != nil {
		log.Println("address events:", e)
		addrs = nil
	}
	if e := nl.RouteSubscribe(routes, ctx.Done()); e != nil {
		log.Println("route events:", e)
		routes = nil
	}
	for {
		select {
		case <-ctx.Done():
			return
		case l, ok := <-links:
			if !ok {
				links = nil
				continue
			}
			if l.Link != nil && l.Link.Attrs().Name == iface {
				continue
			}
		case a, ok := <-addrs:
			if !ok {
				addrs = nil
				continue
			}
			if link, err := nl.LinkByIndex(a.LinkIndex); err == nil && link.Attrs().Name == iface {
				continue
			}
		case r, ok := <-routes:
			if !ok {
				routes = nil
				continue
			}
			if r.Protocol == routeProto || r.Table != unix.RT_TABLE_MAIN {
				continue
			}
			if r.Dst != nil {
				if bits, _ := r.Dst.Mask.Size(); bits != 0 {
					continue
				}
			}
		}
		wake(events)
	}
}
func lock(dir string) (*os.File, error) {
	if e := os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	f, err := os.OpenFile(filepath.Join(dir, "manager.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("exclusive manager lock: %w", err)
	}
	return f, nil
}
func run(ctx context.Context) (err error) {
	prepare := flag.Bool("prepare-hosts", false, "prepare the service-local hosts file for wg-quick")
	install := flag.Bool("install", false, "install and start the systemd manager")
	conf := flag.String("config", defaultConfig, "YAML configuration")
	apply := flag.Bool("apply", false, "allow live endpoint updates and configured temporary routes")
	check := flag.Bool("check", false, "parse and validate the configuration offline")
	once := flag.Bool("once", false, "check handshake or perform a configured ICMP probe without changing the peer")
	cleanup := flag.Bool("cleanup", false, "only clean the single journaled temporary route (requires -apply)")
	flag.Parse()
	if *prepare {
		if flag.NArg() != 0 || flag.NFlag() != 1 {
			return errors.New("use -prepare-hosts by itself")
		}
		return prepareHosts()
	}
	if *install {
		if flag.NArg() != 0 || flag.NFlag() != 1 {
			return errors.New("use -install by itself")
		}
		return installService()
	}
	if flag.NArg() > 0 || *check && (*apply || *once) || *once && *apply || *cleanup && !*apply {
		return errors.New("invalid combination of arguments")
	}
	const root = "/run/wg-endpoint-manager"
	l := &linuxSystem{ownerFile: filepath.Join(root, "route.json")}
	if *apply {
		f, e := lock(root)
		if e != nil {
			return e
		}
		defer f.Close()
		if *cleanup {
			return l.recoverRoute()
		}
	}
	c, e := readConfig(*conf)
	if e != nil {
		return e
	}
	if *check {
		fmt.Printf("OK interface=%s mode=%s hostname=%s port=%d\n", c.Interface, c.Mode, c.Host, c.Port)
		return nil
	}
	l.c = c
	if *once {
		s, e := l.read()
		if e != nil {
			return e
		}
		log.Printf("interface=%s endpoint=%s last_handshake=%v rx=%d", c.Interface, s.Endpoint, s.Handshake, s.RX)
		if !c.target.IsValid() {
			if recentHandshake(s.Handshake, time.Now()) {
				return nil
			}
			return errors.New("no recent WireGuard handshake")
		}
		m := manager{sys: l}
		_, ok, err := m.measure(ctx, s, c.Timeout)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("no echo from tunnel_ip; verify the target before enabling switches")
		}
		log.Println("tunnel reply confirmed")
		return nil
	}
	state := filepath.Join("/var/lib/wg-endpoint-manager", c.Interface+".json")
	if *apply {
		if err = l.recoverRoute(); err != nil {
			return err
		}
		defer func() {
			if e := l.release(); e != nil {
				err = errors.Join(err, e)
			}
		}()
		if c.CacheTTL > 0 {
			if err = os.MkdirAll(filepath.Dir(state), 0700); err != nil {
				return err
			}
		}
	}
	m := manager{c: c, sys: l, apply: *apply, cachePath: state}
	m.sources.last = readLast(state, c)
	dnsFile := dnsPath(c)
	m.sources.saved = loadDNS(dnsFile, c)
	var seen4, seen6 bool
	receive := func(a answer) bool {
		if a.v4 {
			seen4 = true
		} else {
			seen6 = true
		}
		now := time.Now()
		changed := m.sources.update(a, now)
		if *apply {
			if e := m.sources.saved.remember(dnsFile, c, a, now); e != nil {
				log.Printf("DNS config write: %v", e)
			}
		}
		return changed
	}
	log.Printf("interface=%s apply=%v mode=%s fallback_ips=%v alternate_uplinks=%v", c.Interface, *apply, c.Mode, c.pins, c.Uplinks)
	events := make(chan struct{}, 1)
	dns := make(chan answer, 2)
	if c.Host != "" {
		go resolve(ctx, c, true, dns)
		go resolve(ctx, c, false, dns)
	}
	go watch(ctx, c.Interface, events)

	for ctx.Err() == nil {
		delay, up := m.step(ctx)
		if up && c.StartupOnly {
			log.Print("connected; no more endpoint changes")
			if *apply && c.WireGuard == defaultWG && *conf == defaultConfig {
				if err := os.Remove(hostsFile); err != nil && !os.IsNotExist(err) {
					log.Printf("temporary hosts cleanup: %v", err)
				}
			}
			// Only finish pending DNS queries. No further peer reads or writes.
			if *apply && c.Host != "" && c.CacheTTL > 0 {
				limit := time.NewTimer(5 * time.Second)
				defer limit.Stop()
				for !seen4 || !seen6 {
					select {
					case <-ctx.Done():
						return nil
					case <-limit.C:
						return nil
					case a := <-dns:
						receive(a)
					}
				}
			}
			return nil
		}
		next := time.Now().Add(delay)
		earliest := time.Now().Add(min(c.Retry, 3*time.Second))
	wait:
		for ctx.Err() == nil {
			if !time.Now().Before(next) {
				break wait
			}
			select {
			case <-ctx.Done():
				return nil
			case <-events:
				// An event only wakes the monitor. Re-evaluate the actual endpoint route.
				if next.After(earliest) {
					next = earliest
				}
			case a := <-dns:
				if receive(a) && !up {
					m.notifyDNSChange()
					if next.After(earliest) {
						next = earliest
					}
				}
			case <-time.After(time.Until(next)):
				break wait
			}
		}
	}
	return nil
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

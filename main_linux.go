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
func watch(ctx context.Context, events chan<- struct{}) {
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
		case _, ok := <-links:
			if !ok {
				links = nil
				continue
			}
		case _, ok := <-addrs:
			if !ok {
				addrs = nil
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
	conf := flag.String("config", "/etc/wg-endpoint-manager/config.yaml", "YAML configuration")
	apply := flag.Bool("apply", false, "allow live endpoint updates and configured temporary routes")
	check := flag.Bool("check", false, "parse and validate the configuration offline")
	once := flag.Bool("once", false, "one read-only ICMP probe; no endpoint or route changes")
	cleanup := flag.Bool("cleanup", false, "only clean the single journaled temporary route (requires -apply)")
	flag.Parse()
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
		fmt.Printf("OK interface=%s probe=%s port=%d alternate_uplinks=%v\n", c.Interface, c.target, c.Port, c.Uplinks)
		return nil
	}
	l.c = c
	if *once {
		s, e := l.read()
		if e != nil {
			return e
		}
		log.Printf("interface=%s endpoint=%s last_handshake=%v rx=%d", c.Interface, s.Endpoint, s.Handshake, s.RX)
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
	log.Printf("interface=%s apply=%v startup_only=%v fallback_ips=%v alternate_uplinks=%v", c.Interface, *apply, c.StartupOnly, c.pins, c.Uplinks)
	events := make(chan struct{}, 1)
	dns := make(chan answer, 2)
	if c.Host != "" {
		go resolve(ctx, c, true, dns)
		go resolve(ctx, c, false, dns)
	}
	go watch(ctx, events)

	for ctx.Err() == nil {
		delay, up := m.step(ctx)
		if up && c.StartupOnly {
			return nil
		}
		next := time.Now().Add(delay)
		earliest := time.Now().Add(min(c.Retry, 3*time.Second))
	wait:
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return nil
			case <-events:
				if next.After(earliest) {
					next = earliest
				}
			case a := <-dns:
				if m.sources.update(a, time.Now()) && !up && next.After(earliest) {
					next = earliest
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

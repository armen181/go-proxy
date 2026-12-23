package main

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
)

// Watchdog: systemd restarts the daemon when it stops reporting (WatchdogSec in
// the unit). A crash was always followed by a restart; a daemon that hangs is
// alive for systemd and would stay as it is. It reports only while its own
// health page answers.

// watchdogEvery is how often to report, from the environment systemd sets, or
// 0 when it does not watch this process.
func watchdogEvery(getenv func(string) string, pid int) time.Duration {
	usec, err := strconv.ParseInt(getenv("WATCHDOG_USEC"), 10, 64)
	if err != nil || usec <= 0 || getenv("NOTIFY_SOCKET") == "" {
		return 0
	}
	if p := getenv("WATCHDOG_PID"); p != "" && p != strconv.Itoa(pid) {
		return 0
	}
	return time.Duration(usec) * time.Microsecond / 4
}

// runWatchdog reports to systemd every `every` while healthy says so.
func runWatchdog(ctx context.Context, socket string, every time.Duration, healthy func(context.Context) error) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		hctx, cancel := context.WithTimeout(ctx, every)
		err := healthy(hctx)
		cancel()
		if err == nil {
			err = notifySystemd(socket, "WATCHDOG=1")
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("WARN watchdog: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func notifySystemd(socket, state string) error {
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	_, err = c.Write([]byte(state))
	return err
}

// healthProbe asks the daemon's own health page over the network, and touch,
// which takes the locks every request needs.
func healthProbe(addr string, touch func()) func(context.Context) error {
	hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	return func(ctx context.Context) error {
		done := make(chan struct{})
		go func() { touch(); close(done) }()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil)
		if err != nil {
			return err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return err
		}
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// probeAddr is where the daemon reaches a listener of its own.
func probeAddr(ln net.Listener) string {
	a, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return ln.Addr().String()
	}
	host := a.IP.String()
	if a.IP.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(a.Port))
}

// startWatchdog starts reporting when systemd asks for it.
func startWatchdog(ctx context.Context, ln net.Listener, touch func()) {
	every := watchdogEvery(os.Getenv, os.Getpid())
	if every <= 0 {
		return
	}
	log.Printf("goproxyd: systemd watchdog on, reporting every %s", every)
	go runWatchdog(ctx, os.Getenv("NOTIFY_SOCKET"), every, healthProbe(probeAddr(ln), touch))
}

package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cargadgetd/cargadgetd/internal/cfg"
	"github.com/cargadgetd/cargadgetd/internal/wifi"
	"github.com/cargadgetd/cargadgetd/internal/wpp"
)

type wppOutcome int

const (
	wppAbsent wppOutcome = iota
	wppRetry
	wppHandshake
	wppSession
)

// wppNext decides the next step. A finished projection dials again at once.
// A handshake that reached the head unit gets two more dials, because that
// unit is already waiting. Only a peer that was not there blocks on BlueZ.
func wppNext(out wppOutcome, misses int) (wait bool, next int) {
	switch out {
	case wppSession:
		return false, 0
	case wppHandshake:
		misses++
		if misses < 3 {
			return false, misses
		}
		return true, 0
	default:
		return true, 0
	}
}

// logAudioProfile records what PulseAudio made of the Bluetooth connection:
// whether it created the card and, if so, which profile it picked. Two seconds
// after the request, without blocking the dial for long.
func logAudioProfile() {
	time.Sleep(2 * time.Second)
	out, err := exec.Command("pactl", "list", "short", "cards").Output()
	if err != nil {
		log.Printf("bt audio: pactl: %v", err)
		return
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for _, l := range lines {
		if strings.Contains(l, "bluez") {
			log.Printf("bt audio: card %s", l)
			return
		}
	}
	log.Printf("bt audio: no bluez card yet (%d cards)", len(lines))
}

func runWPP(serve func(io.ReadWriteCloser, string)) {
	peer := strings.TrimSpace(cfg.Get().Daemon.Peer)
	if peer == "" {
		log.Printf("wpp: daemon.peer is empty")
		return
	}
	misses := 0
	for {
		out := runWPPOnce(peer, serve)
		if out == wppRetry {
			log.Printf("wpp: link busy, dialing again")
			time.Sleep(time.Second)
			continue
		}
		var wait bool
		wait, misses = wppNext(out, misses)
		if !wait {
			if out == wppSession {
				log.Printf("wpp: session ended")
			} else {
				log.Printf("wpp: handshake failed, dialing again")
			}
			continue
		}
		log.Printf("wpp: waiting for bluetooth")
		if err := wpp.Wait(peer); err != nil {
			logWPP(err)
			return
		}
	}
}

// runWPPOnce dials and runs one session. wppAbsent means the head unit was not reached.
func runWPPOnce(peer string, serve func(io.ReadWriteCloser, string)) wppOutcome {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Bluetooth first, Android Auto second: the phone connects to the car as a
	// phone and a media device (the two icons on its screen), and only then is
	// the AA channel dialed over that connection.
	if cfg.Get().Music.A2DP {
		if err := wpp.ConnectAudio(ctx, peer); err != nil {
			log.Printf("bt audio: %v", err)
		} else {
			log.Printf("bt audio: %s connected (phone + media profiles)", peer)
			logAudioProfile()
		}
	}
	rw, err := wpp.Dial(ctx, peer)
	if err != nil {
		logWPP(err)
		if wpp.Temporary(err) {
			return wppRetry
		}
		return wppAbsent
	}
	defer rw.Close()
	var gal galSession
	gal.cancel = cancel
	err = wpp.Drive(ctx, rw, func(current func() wpp.Setup) error {
		s := current()
		return wifi.Join(ctx, s.SSID, s.Pass)
	}, func(current func() wpp.Setup) error {
		c, err := dialProjection(ctx, current)
		if err != nil {
			return err
		}
		return gal.start(c, func() {
			serve(c, c.RemoteAddr().String())
		})
	}, func(s wpp.Setup) error {
		c, err := dialSetup(ctx, s)
		if err != nil {
			return err
		}
		log.Printf("wpp: projection follows %s", c.RemoteAddr())
		return gal.start(c, func() {
			serve(c, c.RemoteAddr().String())
		})
	})
	if gal.running() {
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("wpp: bluetooth control closed, projection stays up")
		}
		gal.wait()
		return wppSession
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, errGALClosed) {
		logWPP(err)
	}
	return wppHandshake
}

func dialProjection(ctx context.Context, current func() wpp.Setup) (net.Conn, error) {
	d := net.Dialer{Timeout: 14 * time.Second}
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
		}
		s := current()
		addr := net.JoinHostPort(s.IP, strconv.Itoa(s.Port))
		c, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			return c, nil
		}
		last = err
		if attempt == 2 || !projRetry(err) {
			return nil, err
		}
		log.Printf("wpp: dial tcp %s: %v - retrying", addr, err)
	}
	return nil, last
}

func dialSetup(ctx context.Context, s wpp.Setup) (net.Conn, error) {
	d := net.Dialer{Timeout: 8 * time.Second}
	addr := net.JoinHostPort(s.IP, strconv.Itoa(s.Port))
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func projRetry(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "connection refused") ||
		strings.Contains(s, "no route to host") ||
		strings.Contains(s, "network is unreachable") ||
		strings.Contains(s, "i/o timeout")
}

func logWPP(err error) {
	msg := err.Error()
	if strings.HasPrefix(msg, "wpp:") {
		log.Print(msg)
		return
	}
	log.Printf("wpp: %v", err)
}

var errGALClosed = errors.New("wpp: bluetooth session closed")

type galSession struct {
	mu       sync.Mutex
	stopped  bool
	finished bool
	gen      int
	cancel   func()
	c        io.Closer
	done     chan struct{}
}

func (g *galSession) start(c net.Conn, serve func()) error {
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		_ = c.Close()
		return errGALClosed
	}
	if g.c != nil {
		_ = g.c.Close()
	}
	g.gen++
	gen := g.gen
	g.c = c
	if g.done == nil {
		g.done = make(chan struct{})
	}
	done := g.done
	cancel := g.cancel
	g.mu.Unlock()
	go func() {
		serve()
		g.mu.Lock()
		last := gen == g.gen && !g.finished
		if last {
			g.finished = true
		}
		g.mu.Unlock()
		if !last {
			return
		}
		close(done)
		if cancel != nil {
			cancel()
		}
	}()
	return nil
}

func (g *galSession) running() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.done != nil
}

func (g *galSession) wait() {
	g.mu.Lock()
	done := g.done
	g.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (g *galSession) stop() {
	g.mu.Lock()
	g.stopped = true
	c, done := g.c, g.done
	g.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
	if done != nil {
		<-done
	}
}

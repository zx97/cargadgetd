package wireless

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"
)

// Controller runs the wireless bootstrap on demand and exposes start/stop.
// The status page keeps working while the connection attempts run.
type Controller struct {
	Opt    Options
	Status *Status
	Serve  func(net.Conn)

	start chan struct{}
	mu    sync.Mutex
	// running is true while Dial or Serve is active.
	running bool
	// stopped is set by Stop, so a natural session end reconnects but a user
	// Stop does not.
	stopped bool
	cancel  context.CancelFunc
	conn    net.Conn
	// attempts counts connection cycles since start, for the log.
	attempts int
	// idle throttles the "what are we waiting for" line between cycles.
	idle idleVoice
}

// idleVoice writes the waiting sentence at most every 30 s, and immediately
// when it changes. A retry cycle runs every few seconds, so without this a car
// parked overnight would write the same line thousands of times and bury the
// session that does start.
type idleVoice struct {
	mu   sync.Mutex
	last time.Time
	text string
}

func (v *idleVoice) say(text string, logf func(string, ...any)) {
	if text == "" || logf == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if text == v.text && time.Since(v.last) < 30*time.Second {
		return
	}
	v.text, v.last = text, time.Now()
	logf("waiting: %s", text)
}

// reset forgets the last sentence, so the next wait says it again at once.
func (v *idleVoice) reset() {
	v.mu.Lock()
	v.text = ""
	v.mu.Unlock()
}

// NewController builds a controller and wires the status into Options.
func NewController(opt Options, st *Status, serve func(net.Conn)) *Controller {
	if st == nil {
		st = NewStatus()
	}
	opt.Status = st
	return &Controller{
		Opt:    opt,
		Status: st,
		Serve:  serve,
		start:  make(chan struct{}, 1),
	}
}

// Run starts once, then reconnects after a natural end until Stop or ctx.
func (c *Controller) Run(ctx context.Context) {
	c.Start()
	for {
		select {
		case <-ctx.Done():
			c.Stop()
			return
		case <-c.start:
		}
		if ctx.Err() != nil {
			return
		}
		c.Status.Reset()
		c.Status.Running(true)
		attemptStart := time.Now()
		c.attempts++
		c.logf("attempt #%d: start (device=%q addr=%q channel=%d)", c.attempts, c.Opt.Name, c.Opt.Address, c.Opt.Channel)
		c.Status.Step("Attempt #%d", c.attempts)

		runCtx, cancel := context.WithCancel(ctx)
		c.mu.Lock()
		c.cancel = cancel
		c.running = true
		c.mu.Unlock()

		conn, err := Dial(runCtx, c.Opt)
		if err != nil {
			c.logf("attempt #%d: FAILED after %s: %v", c.attempts, sinceText(attemptStart), err)
			c.Status.Step("Failed: %v", err)
			c.Status.Error(err)
			c.Status.Set("Connection", false, err.Error())
			c.finish()
		} else {
			c.logf("attempt #%d: connected after %s", c.attempts, sinceText(attemptStart))
			c.Status.Step("Connected in %s", sinceText(attemptStart))
			c.mu.Lock()
			c.conn = conn
			c.mu.Unlock()
			sessionStart := time.Now()
			if c.Serve != nil {
				c.Serve(conn)
			} else {
				_ = conn.Close()
			}
			c.logf("session: ended after %s", sinceText(sessionStart))
			c.finish()
			// The head unit dropped the projection: put the phone back on its
			// own network instead of leaving it on the car's AP.
			RestoreHomeWiFi(c.Opt.logf)
		}

		c.mu.Lock()
		stopped := c.stopped
		c.mu.Unlock()
		if stopped {
			continue
		}
		// Never give up: wait for the car to move (Bluetooth link, AP in range)
		// and restart the whole cycle as soon as it does, or after max.
		// The head unit's wireless window is short and its service only exists
		// while it is in its AA screen: retry almost immediately instead of
		// waiting fifteen seconds and missing it.
		const maxWait = 3 * time.Second
		reason, waiting := WaitForChange(ctx, c.Opt, maxWait, c.Opt.logf)
		if reason != "" {
			c.idle.reset()
			c.logf("attempt #%d: situation changed (%s), starting a new cycle now", c.attempts, reason)
		} else {
			c.idle.say(waiting, c.Opt.logf)
		}
		if ctx.Err() != nil {
			return
		}
		c.Start()
	}
}

// logf forwards to the options logger, if any.
func (c *Controller) logf(format string, args ...any) {
	c.Opt.logf(format, args...)
}

func (c *Controller) finish() {
	c.mu.Lock()
	cancel := c.cancel
	c.cancel = nil
	c.conn = nil
	c.running = false
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.Status.Running(false)
	// The projection is over: the page must stop claiming it is connected.
	c.Status.SessionUp(false)
	c.Status.Set("Android Auto session", false, "ended")
}

// Start requests a connection attempt. It is a no-op while already running.
func (c *Controller) Start() {
	c.mu.Lock()
	c.stopped = false
	running := c.running
	c.mu.Unlock()
	if running {
		return
	}
	select {
	case c.start <- struct{}{}:
	default:
	}
}

// Stop cancels the current attempt/session and prevents auto-reconnect.
func (c *Controller) Stop() {
	c.mu.Lock()
	c.stopped = true
	cancel := c.cancel
	conn := c.conn
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if conn != nil {
		_ = conn.Close()
	}
}

// JoinWiFi asks ConnMan to join the SSID received from the head unit.
func (c *Controller) JoinWiFi() error {
	ssid := c.Status.WiFiWant()
	if ssid == "" {
		return fmt.Errorf("unknown SSID: the WPP handshake has not delivered the network name yet")
	}
	return connmanConnect(ssid)
}

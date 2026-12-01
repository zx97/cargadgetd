// Command cargadgetd-autostart starts the wireless daemon when a car appears and
// stops it when the car is gone, so the phone does not keep a daemon (and its
// vendor encoder) alive around the clock.
//
// Why this exists: the daemon pages the paired head unit every cycle to find out
// whether it is there, warms the encoder at start-up, and holds a thread stack
// per session. Running it permanently costs battery for nothing - the phone
// spends most of its life away from the car, and a head unit that is switched
// off cannot be reached anyway. This watcher costs one D-Bus match and a cached
// property read every 30 seconds; it starts the daemon only when a paired
// audio/video device actually reports Connected.
//
// It is deliberately small and separate: the daemon must not depend on it, and
// `wireless-toggle.sh` still starts the daemon by hand for a bench run.
package main

import (
	"flag"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	bluezService = "org.bluez"
	deviceIface  = "org.bluez.Device1"
)

func main() {
	var (
		bin      = flag.String("bin", "/home/defaultuser/cargadgetd-deploy/bin/cargadgetd-md", "daemon binary")
		logFile  = flag.String("log-file", "/home/defaultuser/wireless.log", "daemon log file")
		control  = flag.String("control", "tcp://127.0.0.1:9278", "daemon control address")
		certs    = flag.String("certs", "/home/defaultuser/cargadgetd-deploy/reversegearhead.so", "certificate plugin passed to the daemon")
		iface    = flag.String("iface", "wlan0", "Wi-Fi interface for the wireless path")
		poll     = flag.Duration("poll", 30*time.Second, "how often to re-read BlueZ as a safety net")
		offAfter = flag.Duration("off-after", 60*time.Second, "stop the daemon after the car has been away this long")
		dryRun   = flag.Bool("dry-run", false, "log the decisions, never start or stop anything")
		ownLog   = flag.String("self-log", "", "append this watcher's own log here (systemd user journals are not always available)")
	)
	flag.Parse()

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if *ownLog != "" {
		if f, err := os.OpenFile(*ownLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			log.SetOutput(f)
			defer f.Close()
		}
	}
	log.Printf("autostart: watching paired head units (poll=%s off-after=%s dry-run=%v)", *poll, *offAfter, *dryRun)

	conn, err := dbus.SystemBus()
	if err != nil {
		log.Fatalf("autostart: system bus: %v", err)
	}
	if err := conn.AddMatchSignal(
		dbus.WithMatchSender(bluezService),
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
	); err != nil {
		log.Fatalf("autostart: match PropertiesChanged: %v", err)
	}
	if err := conn.AddMatchSignal(
		dbus.WithMatchSender(bluezService),
		dbus.WithMatchInterface("org.freedesktop.DBus.ObjectManager"),
		dbus.WithMatchMember("InterfacesAdded"),
	); err != nil {
		log.Fatalf("autostart: match InterfacesAdded: %v", err)
	}

	sig := make(chan *dbus.Signal, 16)
	conn.Signal(sig)

	w := &watcher{bin: *bin, logFile: *logFile, control: *control, certs: *certs, iface: *iface, dryRun: *dryRun, off: *offAfter}
	tick := time.NewTicker(*poll)
	defer tick.Stop()

	w.evaluate("start")
	for {
		select {
		case s := <-sig:
			if s == nil {
				continue
			}
			if affectsDevice(s) {
				w.evaluate("signal")
			}
		case <-tick.C:
			w.evaluate("poll")
		}
	}
}

// affectsDevice reports whether a BlueZ signal is about a Device1 object.
func affectsDevice(s *dbus.Signal) bool {
	if strings.Contains(string(s.Path), "/dev_") {
		return true
	}
	if s.Name == "org.freedesktop.DBus.ObjectManager.InterfacesAdded" && len(s.Body) > 1 {
		if ifaces, ok := s.Body[1].(map[string]map[string]dbus.Variant); ok {
			_, has := ifaces[deviceIface]
			return has
		}
	}
	return false
}

type watcher struct {
	bin, logFile, control, certs, iface string
	dryRun                              bool
	off                                 time.Duration

	mu       sync.Mutex
	saidIdle bool
	started  time.Time
	cmd      *exec.Cmd
	absentAt time.Time // when no car was last seen; zero while one is present
}

// evaluate starts or stops the daemon according to what BlueZ reports.
func (w *watcher) evaluate(why string) {
	car, name, err := connectedCar()
	if err != nil {
		log.Printf("autostart: %v", err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if car {
		w.saidIdle = false
		w.absentAt = time.Time{}
		if w.cmd != nil {
			return
		}
		log.Printf("autostart: %s connected (%s); starting the daemon", name, why)
		w.start()
		return
	}

	if w.cmd == nil {
		w.absentAt = time.Time{}
		if !w.saidIdle {
			w.saidIdle = true
			log.Printf("autostart: no car connected (%s); the daemon stays stopped", why)
		}
		return
	}
	if w.absentAt.IsZero() {
		w.absentAt = time.Now()
		log.Printf("autostart: no car connected; stopping the daemon in %s unless one appears", w.offAfter())
		return
	}
	if time.Since(w.absentAt) < w.offAfter() {
		return
	}
	log.Printf("autostart: no car for %s; stopping the daemon", w.offAfter())
	w.stop()
}

func (w *watcher) offAfter() time.Duration {
	if w.off <= 0 {
		return 60 * time.Second
	}
	return w.off
}

func (w *watcher) start() {
	if w.dryRun {
		return
	}
	f, err := os.OpenFile(w.logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Printf("autostart: log file: %v", err)
		return
	}
	defer f.Close()
	cmd := exec.Command(w.bin,
		"-wireless",
		"-wireless-iface", w.iface,
		"-log-file", w.logFile,
		"-control", w.control,
		"-certs", w.certs,
	)
	cmd.Stdout, cmd.Stderr = f, f
	// Own process group: the daemon must not die with this watcher, and a
	// Ctrl-C on a terminal must not take the projection down.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		log.Printf("autostart: start daemon: %v", err)
		return
	}
	w.cmd = cmd
	w.started = time.Now()
	go func(c *exec.Cmd) {
		err := c.Wait()
		w.mu.Lock()
		if w.cmd == c {
			w.cmd = nil
		}
		w.mu.Unlock()
		log.Printf("autostart: daemon exited after %s: %v", time.Since(w.started).Round(time.Second), err)
	}(cmd)
}

func (w *watcher) stop() {
	if w.cmd == nil || w.cmd.Process == nil || w.dryRun {
		return
	}
	// The daemon leaves its AP and restores the home network on SIGTERM.
	_ = w.cmd.Process.Signal(syscall.SIGTERM)
}

// connectedCar reports whether a paired audio/video device is connected over
// Bluetooth right now. Only the class is used: a computer or a phone can be
// connected too, and starting the projection for them would be wasted work.
func connectedCar() (bool, string, error) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return false, "", err
	}
	var managed map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object(bluezService, "/").
		Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).
		Store(&managed); err != nil {
		return false, "", err
	}
	for path, ifaces := range managed {
		props, ok := ifaces[deviceIface]
		if !ok {
			continue
		}
		if !variantBool(props["Paired"]) || !variantBool(props["Connected"]) {
			continue
		}
		c, _ := props["Class"].Value().(uint32)
		if (c>>8)&0x1f != 0x04 { // audio/video major class
			continue
		}
		name := variantString(props["Name"])
		if name == "" {
			name = variantString(props["Alias"])
		}
		if name == "" {
			name = filepath.Base(string(path))
		}
		return true, name, nil
	}
	return false, "", nil
}

func variantBool(v dbus.Variant) bool {
	b, _ := v.Value().(bool)
	return b
}

func variantString(v dbus.Variant) string {
	s, _ := v.Value().(string)
	return s
}

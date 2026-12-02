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
		offAfter = flag.Duration("off-after", 10*time.Second, "stop the daemon after the car has been away this long (never while a session is served)")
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
	// pairedSeen is the set of bonded car kits at the previous evaluation;
	// comparing it is how a pairing and an unpairing are recognised. seeded is
	// false until the first evaluation, so the bonds present at start-up are not
	// mistaken for fresh pairings.
	pairedSeen map[string]bool
	seeded     bool
	started    time.Time
	cmd        *exec.Cmd
	absentAt   time.Time // when no car was last seen; zero while one is present
}

// evaluate starts or stops the daemon according to what BlueZ reports.
func (w *watcher) evaluate(why string) {
	st, err := readCarState()
	if err != nil {
		log.Printf("autostart: %v", err)
		return
	}
	fresh := false
	unpaired := false
	for addr := range st.paired {
		if !w.pairedSeen[addr] {
			fresh = true
		}
	}
	for addr := range w.pairedSeen {
		if !st.paired[addr] {
			unpaired = true
		}
	}
	first := !w.seeded
	w.seeded = true
	w.pairedSeen = st.paired

	w.mu.Lock()
	defer w.mu.Unlock()

	if unpaired && !st.present {
		// The bond is gone: the unit cannot be dialled any more, whatever the
		// session state is.
		if w.cmd != nil {
			log.Printf("autostart: the car was unpaired (%s); stopping the daemon", why)
			w.stop()
		}
		return
	}

	if fresh && !first {
		log.Printf("autostart: a car kit was just paired (%s); starting the daemon", why)
	}

	car, name := st.present, st.name
	if car || (fresh && !first) {
		w.saidIdle = false
		w.absentAt = time.Time{}
		if w.cmd != nil {
			return
		}
		if name == "" {
			name = "a newly paired car kit"
		}
		log.Printf("autostart: %s (%s); starting the daemon", name, why)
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
	if sessionActive() {
		// The car's Bluetooth link is gone but a session is still being served:
		// the session's own watchdogs decide when it ends, and the next poll
		// will stop the daemon then.
		return
	}
	log.Printf("autostart: no car for %s; stopping the daemon", w.offAfter())
	w.stop()
}

func (w *watcher) offAfter() time.Duration {
	if w.off <= 0 {
		return 10 * time.Second
	}
	return w.off
}

// sessionActive reads the marker the daemon keeps while it serves a projection.
// A Bluetooth link can drop during a session that runs over Wi-Fi; stopping the
// daemon then would take the projection down for no reason.
func sessionActive() bool {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "cargadgetd-session"))
	return err == nil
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

// carState is what BlueZ says about car kits right now.
//
// A paired device that is merely listed is NOT presence: BlueZ keeps the bond in
// its cache with the unit switched off. Presence is Connected, plus the two
// lifecycle events the owner asked for: a new bond (pairing) starts the daemon,
// a bond that disappears (unpairing) stops it.
type carState struct {
	present bool
	name    string
	paired  map[string]bool // bonded audio/video devices, by address
}

func readCarState() (carState, error) {
	st := carState{paired: map[string]bool{}}
	conn, err := dbus.SystemBus()
	if err != nil {
		return st, err
	}
	var managed map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object(bluezService, "/").
		Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).
		Store(&managed); err != nil {
		return st, err
	}
	for _, ifaces := range managed {
		props, ok := ifaces[deviceIface]
		if !ok {
			continue
		}
		c, _ := props["Class"].Value().(uint32)
		if (c>>8)&0x1f != 0x04 { // audio/video major class
			continue
		}
		addr := variantString(props["Address"])
		name := variantString(props["Name"])
		if name == "" {
			name = variantString(props["Alias"])
		}
		if variantBool(props["Paired"]) {
			st.paired[addr] = true
		}
		if variantBool(props["Connected"]) {
			st.present = true
			st.name = name
		}
	}
	return st, nil
}

func variantBool(v dbus.Variant) bool {
	b, _ := v.Value().(bool)
	return b
}

func variantString(v dbus.Variant) string {
	s, _ := v.Value().(string)
	return s
}

// Package wireless connects the MD to a head unit the way a phone does for
// Wireless Android Auto: Bluetooth RFCOMM for the WPP credential handshake,
// the head unit's Wi-Fi AP, then a TCP connection where the phone is still the
// TLS server.
package wireless

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cargadgetd/cargadgetd/internal/cfg"
	"github.com/godbus/dbus/v5"
)

const (
	bluezService     = "org.bluez"
	bluezDeviceIface = "org.bluez.Device1"
	// aaUUIDText is the Android Auto service class UUID the head unit exposes.
	aaUUIDText = "4de17a00-52cb-11e6-bdf4-0800200c9a66"
)

// Device is a device known to BlueZ.
type Device struct {
	Path             dbus.ObjectPath
	Adapter          dbus.ObjectPath
	Address          string
	Name             string
	Paired           bool
	Bonded           bool
	Trusted          bool
	Connected        bool
	ServicesResolved bool
	UUIDs            []string
	// Class is the Bluetooth class of device. It is what separates a head unit
	// from another phone: the paired phones answer the AA RFCOMM probe too, and
	// one of them holding candidate 1 kept the real unit out of its window.
	Class uint32
}

// LooksLikeHeadUnit reports whether the class of device says audio/video —
// which is what a car kit is (0x200404 hands-free, 0x240404 car audio). A PC is
// major 0x01, a phone 0x02: neither is ever the car, and dialling them wastes
// the real unit's window.
func (d *Device) LooksLikeHeadUnit() bool {
	return (d.Class>>8)&0x1f == 0x04
}

// FindDevice returns the paired device matching address (exact) or name
// (case-insensitive substring). With both empty it returns the best candidate
// from FindDevices.
func FindDevice(name, address string) (*Device, error) {
	devs, err := FindDevices(name, address)
	if err != nil {
		return nil, err
	}
	return devs[0], nil
}

// managedObjects reads BlueZ's object tree with a bounded context. BlueZ can stop
// answering on the system bus, and an unbounded Call froze the whole daemon with
// no log line (SIGQUIT dump: the main goroutine sat in Device1.Connect for forty
// minutes without writing anything).
func managedObjects(conn *dbus.Conn) (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, error) {
	var managed map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := conn.Object(bluezService, "/").
		CallWithContext(cctx, "org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).
		Store(&managed)
	if cctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("bluez: GetManagedObjects did not answer within 10s")
	}
	return managed, err
}

// FindDevices returns the paired devices to try, best first. With a selector it
// returns only the match. Without one every paired device is a candidate, the
// one advertising the Android Auto UUID first: a head unit that is switched off
// must not stop the daemon from finding another one that is on.
func FindDevices(name, address string) ([]*Device, error) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return nil, fmt.Errorf("system bus: %w", err)
	}
	managed, err := managedObjects(conn)
	if err != nil {
		return nil, fmt.Errorf("bluez managed objects: %w", err)
	}
	var all []*Device
	for path, ifaces := range managed {
		props, ok := ifaces[bluezDeviceIface]
		if !ok {
			continue
		}
		d := &Device{Path: path}
		d.Address = variantString(props["Address"])
		d.Name = variantString(props["Name"])
		if d.Name == "" {
			d.Name = variantString(props["Alias"])
		}
		d.Paired = variantBool(props["Paired"])
		d.Bonded = variantBool(props["Bonded"])
		d.Trusted = variantBool(props["Trusted"])
		d.Connected = variantBool(props["Connected"])
		if v, ok := props["Class"]; ok {
			if c, ok := v.Value().(uint32); ok {
				d.Class = c
			}
		}
		d.ServicesResolved = variantBool(props["ServicesResolved"])
		if v, ok := props["Adapter"]; ok {
			d.Adapter, _ = v.Value().(dbus.ObjectPath)
		}
		if v, ok := props["UUIDs"]; ok {
			if uuids, ok := v.Value().([]string); ok {
				d.UUIDs = uuids
			}
		}
		all = append(all, d)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Address < all[j].Address })

	var picked []*Device
	for _, d := range all {
		if !d.Paired {
			continue
		}
		switch {
		case address != "":
			if strings.EqualFold(d.Address, address) {
				picked = append(picked, d)
			}
		case name != "":
			if strings.Contains(strings.ToUpper(d.Name), strings.ToUpper(name)) {
				picked = append(picked, d)
			}
		default:
			picked = append(picked, d)
		}
	}
	if len(picked) == 0 {
		var seen []string
		for _, d := range all {
			seen = append(seen, fmt.Sprintf("%s (%s paired=%v)", d.Name, d.Address, d.Paired))
		}
		return nil, fmt.Errorf("no paired Bluetooth device matches name=%q address=%q; seen: %s",
			name, address, strings.Join(seen, ", "))
	}
	orderCandidates(picked)
	return plausibleOnly(picked), nil
}

// orderCandidates sorts paired devices the way dialling wants them: the one the
// phone is connected to first, then AA-UUID devices, then by address.
//
// Connected first is not a nicety: it is the only state that means "this head
// unit is here, now". A paired unit that is parked far away must never take
// precedence (measured 2026-11-26: candidate 1 was the MULTIVAN, connected=false,
// while the lab unit was connected=true at candidate 2, and the attempt went to
// the one that could not answer).
func orderCandidates(ds []*Device) {
	// absent is read once: a comparator may not mutate the shared map, and the
	// map is small (a handful of paired devices).
	absent := make(map[string]bool, len(ds))
	for _, d := range ds {
		absent[d.Address] = absentNow(d.Address)
	}
	good := LastGood()
	sort.SliceStable(ds, func(i, j int) bool {
		// Only an audio/video device can be the car, whatever its connection
		// state: the user's PC and his own handset both answered the AA probe
		// and stole candidate 1 (measured 2026-11-26 and 27). The rule has to
		// dominate the "recently silent" flag too: a head unit that is switched
		// off still belongs in front of a PC that happens to be connected, and
		// applying the demotion afterwards put that PC first on the bench
		// (measured 2026-11-28).
		if hi, hj := ds[i].LooksLikeHeadUnit(), ds[j].LooksLikeHeadUnit(); hi != hj {
			return hi
		}
		// The unit whose Bluetooth link is up is the one in front of you: a
		// paired car that is switched on keeps the ACL link to the phone, while
		// the one in the car park or in the basement cannot. This is the rule the
		// project wants instead of any pin: nothing is configured, the device
		// that is actually there wins.
		if ds[i].Connected != ds[j].Connected {
			return ds[i].Connected
		}
		// Then the unit that carried the last session, before the "recently
		// silent" flag: an expired mark would otherwise send the next cycle back
		// to a unit that is not connected any more.
		if gi, gj := ds[i].Address == good, ds[j].Address == good; gi != gj {
			return gi
		}
		if absent[ds[i].Address] != absent[ds[j].Address] {
			return !absent[ds[i].Address]
		}
		ai := hasUUID(ds[i].UUIDs, aaUUIDText)
		aj := hasUUID(ds[j].UUIDs, aaUUIDText)
		if ai != aj {
			return ai
		}
		return ds[i].Address < ds[j].Address
	})
}

// plausibleOnly drops paired audio/video devices that cannot be the car in front
// of the phone: a headset is audio/video like a car kit, but it is not connected,
// was never used and advertises no Android Auto UUID. Dialling it cost 20s of
// BlueZ connect timeout and left the adapter busy for the next cycle (measured on
// a VW MIB3: 40s cycles alternating with br-connection-busy, while the van was
// right there).
//
// A device is plausible when it is connected over Bluetooth (a car that is on
// keeps the ACL link, and a unit in pairing mode is connected too), or it is the
// unit that carried the last session, or it advertises the Android Auto UUID.
//
// If nothing is plausible the full list is returned: pruning must never leave the
// daemon with nothing to try after a fresh pairing.
func plausibleOnly(ds []*Device) []*Device {
	if len(ds) == 0 {
		return ds
	}
	good := LastGood()
	keep := make([]*Device, 0, len(ds))
	for _, d := range ds {
		if d.Connected || d.Address == good || hasUUID(d.UUIDs, aaUUIDText) {
			keep = append(keep, d)
		}
	}
	if len(keep) == 0 {
		return ds
	}
	return keep
}

func variantString(v dbus.Variant) string {
	s, _ := v.Value().(string)
	return s
}

func variantBool(v dbus.Variant) bool {
	b, _ := v.Value().(bool)
	return b
}

func hasUUID(uuids []string, want string) bool {
	for _, u := range uuids {
		if strings.EqualFold(u, want) {
			return true
		}
	}
	return false
}

// Connect brings up the Bluetooth link and the head unit's profiles (HFP/A2DP)
// before the RFCOMM connect. The AA handshake needs the car's HFP AG link.
//
// The call is bounded. BlueZ accepts org.bluez.Device1.Connect and then may never
// answer - typically when the peer stops answering the page - and a bare Call
// blocks the caller for ever: a SIGQUIT dump on the bench showed the main
// goroutine stuck here for forty minutes without a single log line. A timeout
// turns that silent freeze into an ordinary failure the retry loop can act on.
func (d *Device) Connect(ctx context.Context) error {
	conn, err := dbus.SystemBus()
	if err != nil {
		return fmt.Errorf("system bus: %w", err)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- conn.Object(bluezService, d.Path).
			CallWithContext(cctx, "org.bluez.Device1.Connect", 0).Err
	}()
	page := pageWindow()
	if page <= 0 {
		return d.answer(cctx, done)
	}
	select {
	case err := <-done:
		if cctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("bluez: connect %s did not answer within 20s", d.Address)
		}
		return err
	case <-time.After(page):
	}
	// The unit has not answered within the page window. BlueZ's page lasts as
	// long as the controller's page timeout (7.7 s measured), and
	// Device1.Disconnect cancels it at once: a call that would have taken 7.7 s
	// returned 2.03 s after the Disconnect. Asking BlueZ to stop is what lets the
	// next candidate have the controller, and the next attempt start sooner.
	//
	// Only when nothing came up: a unit that answered inside the window must not
	// have its fresh link torn down.
	if connected, cerr := d.connected(conn); cerr == nil && connected {
		return d.answer(cctx, done)
	}
	_ = conn.Object(bluezService, d.Path).Call("org.bluez.Device1.Disconnect", 0).Err
	err = d.answer(cctx, done)
	if err == nil {
		err = errPageCancelled
	}
	return fmt.Errorf("%w after %s", errPageCancelled, page)
}

// answer waits for the Connect reply, turning the 20 s deadline into a word.
func (d *Device) answer(cctx context.Context, done <-chan error) error {
	err := <-done
	if cctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("bluez: connect %s did not answer within 20s", d.Address)
	}
	return err
}

// connected reads Device1.Connected once.
func (d *Device) connected(conn *dbus.Conn) (bool, error) {
	var v dbus.Variant
	if err := conn.Object(bluezService, d.Path).
		Call("org.freedesktop.DBus.Properties.Get", 0, bluezDeviceIface, "Connected").
		Store(&v); err != nil {
		return false, err
	}
	b, _ := v.Value().(bool)
	return b, nil
}

// errPageCancelled says the unit did not answer our page within the window. It
// is its own error so the caller can skip the grace period: a link that never
// started is not about to come up.
var errPageCancelled = errors.New("page cancelled: no answer")

// pageWindow is how long a page may last before it is cancelled.
// CARGADGETD_PAGE_TIMEOUT_MS overrides it (0 = never cancel, wait for BlueZ).
//
// Five seconds is below the 7.7 s BlueZ takes on this controller and far above
// the fraction of a second a unit in page-scan range needs; it is a knob rather
// than a constant because a head unit that answers a page slowly would need it
// raised, and only the car can say.
func pageWindow() time.Duration {
	v := strings.TrimSpace(os.Getenv("CARGADGETD_PAGE_TIMEOUT_MS"))
	if v == "" {
		return 5 * time.Second
	}
	ms, err := strconv.Atoi(v)
	if err != nil || ms < 0 {
		return 5 * time.Second
	}
	return time.Duration(ms) * time.Millisecond
}

// AdapterSetup powers the adapter, disables the discoverable/pairable timeouts
// and turns both flags on. It must run as root: Sailfish answers
// org.freedesktop.DBus.Error.AuthFailed to Adapter1 property writes from a
// normal user session, so the daemon reaches this through the setuid helper.
func AdapterSetup(adapter dbus.ObjectPath) error {
	if adapter == "" {
		return fmt.Errorf("adapter path unknown")
	}
	conn, err := dbus.SystemBus()
	if err != nil {
		return fmt.Errorf("system bus: %w", err)
	}
	writes := []struct {
		prop string
		v    any
	}{
		{"Powered", true},
		// A zero timeout means "no timeout": otherwise BlueZ reverts
		// Discoverable after DiscoverableTimeout (900 s here, 180 s on
		// stock BlueZ) and the phone vanishes from the head unit's list.
		{"DiscoverableTimeout", uint32(0)},
		{"PairableTimeout", uint32(0)},
		{"Pairable", true},
		{"Discoverable", true},
	}
	for _, w := range writes {
		err := conn.Object(bluezService, adapter).
			Call("org.freedesktop.DBus.Properties.Set", 0,
				"org.bluez.Adapter1", w.prop, dbus.MakeVariant(w.v)).Err
		if err != nil {
			return fmt.Errorf("%s=%v: %s", w.prop, w.v, dbusErrText(err))
		}
	}
	return nil
}

// adapterReady reports whether the adapter already has every property
// AdapterSetup would write, and does so without needing root.
//
// The zero timeouts matter: BlueZ reverts Discoverable after
// DiscoverableTimeout, which would silently make the phone disappear from the
// head unit's pairing list.
func adapterReady(adapter dbus.ObjectPath) (bool, string) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return false, ""
	}
	props, err := adapterProps(conn, adapter)
	if err != nil {
		return false, ""
	}
	powered, discoverable, pairable := variantBool(props["Powered"]), variantBool(props["Discoverable"]), variantBool(props["Pairable"])
	if !powered || !discoverable || !pairable {
		return false, ""
	}
	if variantUint32(props["DiscoverableTimeout"]) != 0 || variantUint32(props["PairableTimeout"]) != 0 {
		return false, ""
	}
	return true, fmt.Sprintf("powered=%v discoverable=%v pairable=%v timeouts=0", powered, discoverable, pairable)
}

// adapterProps reads org.bluez.Adapter1 with a bound, so a wedged BlueZ cannot
// freeze the cycle.
func adapterProps(conn *dbus.Conn, adapter dbus.ObjectPath) (map[string]dbus.Variant, error) {
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var props map[string]dbus.Variant
	err := conn.Object(bluezService, adapter).
		CallWithContext(cctx, "org.freedesktop.DBus.Properties.GetAll", 0, "org.bluez.Adapter1").
		Store(&props)
	return props, err
}

// variantUint32 reads a uint32 property, zero when absent or another type.
func variantUint32(v dbus.Variant) uint32 {
	n, _ := v.Value().(uint32)
	return n
}

// dbusErrText names the D-Bus error when its body is empty (Sailfish answers
// AuthFailed with no message), so the log line stays useful.
func dbusErrText(err error) string {
	if err == nil {
		return "<nil>"
	}
	derr, ok := err.(dbus.Error)
	if !ok {
		ptr, isPtr := err.(*dbus.Error)
		if !isPtr {
			return err.Error()
		}
		derr = *ptr
	}
	if len(derr.Body) == 0 || derr.Body[0] == "" {
		return derr.Name
	}
	return fmt.Sprintf("%s: %v", derr.Name, derr.Body[0])
}

// EnsureAdapter powers the Bluetooth adapter and makes it discoverable so the
// head unit can find the phone for the first wireless pairing. The D-Bus write
// needs root, so the setuid gadget helper is used when the direct call is
// refused.
//
// It returns whether the adapter is powered afterwards. A caller needs that to
// tell "the car is switched off" from "our own Bluetooth is off": paging with
// the adapter down costs seconds per candidate and blames the car.
func (d *Device) EnsureAdapter(logf func(string, ...any)) bool {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if d.Adapter == "" {
		logf("bluetooth: adapter path unknown")
		return false
	}
	// Read before writing: the setup writes need root, and the daemon pays for
	// the refused D-Bus call plus the setuid helper on every attempt (2.4s
	// measured). Once the adapter is powered and forever-discoverable there is
	// nothing to do.
	if ok, why := adapterReady(d.Adapter); ok {
		logf("bluetooth: adapter already configured (%s)", why)
		return true
	}
	if err := AdapterSetup(d.Adapter); err != nil {
		logf("bluetooth: adapter direct: %v", err)
		if bin := cfg.Get().Gadget.Bin; bin != "" {
			out, herr := exec.Command(bin, "-bt-adapter", string(d.Adapter)).CombinedOutput()
			if herr != nil {
				logf("bluetooth: adapter helper %s: %v (%s)", bin, herr, strings.TrimSpace(string(out)))
			} else {
				logf("bluetooth: adapter configured by the root helper")
			}
		} else {
			logf("bluetooth: no gadget binary configured for the root helper")
		}
	} else {
		logf("bluetooth: adapter configured")
	}

	conn, err := dbus.SystemBus()
	if err != nil {
		logf("bluetooth: adapter: %v", err)
		return false
	}
	props, err := adapterProps(conn, d.Adapter)
	if err != nil {
		logf("bluetooth: adapter properties: %v", err)
		return false
	}
	powered := variantBool(props["Powered"])
	logf("bluetooth: adapter address=%s powered=%v discoverable=%v pairable=%v discovering=%v",
		variantString(props["Address"]),
		powered,
		variantBool(props["Discoverable"]),
		variantBool(props["Pairable"]),
		variantBool(props["Discovering"]))
	return powered
}

// WaitConnected polls Device1.Connected until the ACL link is up, logging each
// state change so the log shows how long the link took (or that it never came).
func (d *Device) WaitConnected(timeout time.Duration, logf func(string, ...any)) bool {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	conn, err := dbus.SystemBus()
	if err != nil {
		logf("bluetooth: wait link: system bus: %v", err)
		return false
	}
	start := time.Now()
	deadline := start.Add(timeout)
	prev := "unknown"
	polls := 0
	for time.Now().Before(deadline) {
		var v dbus.Variant
		err := conn.Object(bluezService, d.Path).
			Call("org.freedesktop.DBus.Properties.Get", 0, bluezDeviceIface, "Connected").
			Store(&v)
		var state string
		if err == nil {
			if b, _ := v.Value().(bool); b {
				logf("bluetooth: link up after %s (%d polls)", sinceText(start), polls)
				return true
			}
			state = "down"
		} else {
			state = "error:" + dbusErrText(err)
		}
		if state != prev {
			logf("bluetooth: link %s after %s (%d polls)", state, sinceText(start), polls)
			prev = state
		}
		polls++
		time.Sleep(500 * time.Millisecond)
	}
	logf("bluetooth: link never came up within %s (%d polls, last=%s)", timeout, polls, prev)
	return false
}

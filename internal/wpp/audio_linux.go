//go:build linux

package wpp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// ConnectAudio asks BlueZ to connect the peer's services before Android Auto
// is dialed, so the head unit sees the phone as a phone (HFP) and a media
// device (A2DP) - the two Bluetooth icons on its screen - and the AA channel
// is added on top of an established connection instead of being its only
// reason to exist.
//
// Best-effort: a unit that is already connected or refuses a profile leaves
// the AA dial as it was, and the caller only logs the failure.
func ConnectAudio(ctx context.Context, mac string) error {
	mac = strings.TrimSpace(mac)
	if mac == "" {
		return fmt.Errorf("wpp: daemon.peer is empty")
	}
	adapter, _, err := findAdapter(ctx)
	if err != nil {
		return err
	}
	if err := requirePowered(ctx, adapter); err != nil {
		return err
	}
	if err := ensureDevice(ctx, adapter, mac); err != nil {
		return err
	}
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return fmt.Errorf("wpp: system bus: %w", err)
	}
	defer conn.Close()
	path := adapter + "/dev_" + devSuffix(mac)

	// The car may have paged us (a phone or headset connection): Connected is
	// already true and Device1.Connect would answer "Already Connected"
	// without touching the audio profiles. Only call it when the link is down.
	on, err := propBool(ctx, path, "org.bluez.Device1", "Connected")
	if err != nil {
		return fmt.Errorf("wpp: connected: %w", err)
	}
	if !on {
		obj := conn.Object("org.bluez", dbus.ObjectPath(path))
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := obj.CallWithContext(cctx, "org.bluez.Device1.Connect", 0).Err
		cancel()
		if err != nil && !alreadyConnected(err) {
			return fmt.Errorf("wpp: connect audio: %w", err)
		}
	}
	// Two seconds, not ten: on the VW MIB3 the peer's own SDP never resolves
	// through BlueZ (our raw SDP query finds the AA channel anyway), and every
	// dial attempt waited ten seconds for a flag that stayed false.
	return waitServicesResolved(ctx, conn, path, 2*time.Second)
}

// waitServicesResolved blocks until BlueZ has the peer's services (HFP, A2DP,
// AVRCP, ...) resolved, which is what the audio server needs before it can
// create the card. A timeout is not fatal: the dial can still succeed.
func waitServicesResolved(ctx context.Context, conn *dbus.Conn, path string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		v, err := propBoolOn(conn, path, "org.bluez.Device1", "ServicesResolved")
		if err == nil && v {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("wpp: services not resolved after %s", d)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func propBoolOn(conn *dbus.Conn, path, iface, name string) (bool, error) {
	var v dbus.Variant
	err := conn.Object("org.bluez", dbus.ObjectPath(path)).
		Call("org.freedesktop.DBus.Properties.Get", 0, iface, name).Store(&v)
	if err != nil {
		return false, err
	}
	b, ok := v.Value().(bool)
	if !ok {
		return false, fmt.Errorf("wpp: %s is %T", name, v.Value())
	}
	return b, nil
}

func alreadyConnected(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "already connected") || strings.Contains(s, "alreadyconnected")
}

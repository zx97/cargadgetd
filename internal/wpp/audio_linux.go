//go:build linux

package wpp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// A2DP profile UUIDs: the phone advertises the source, the head unit the sink.
const (
	a2dpSource = "0000110a-0000-1000-8000-00805f9b34fb"
	a2dpSink   = "0000110b-0000-1000-8000-00805f9b34fb"
)

// ConnectA2DP asks BlueZ to bring up the peer's Bluetooth audio profile, so the
// phone's own media goes to the unit over A2DP instead of through the Android
// Auto audio channel. It is best-effort: a unit that refuses A2DP leaves the AA
// audio channel as it was, and the caller only logs the failure.
func ConnectA2DP(ctx context.Context, mac string) error {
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
	obj := conn.Object("org.bluez", dbus.ObjectPath(adapter+"/dev_"+devSuffix(mac)))
	cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	// The Android Auto RFCOMM link already holds the Bluetooth connection, so a
	// plain Connect answers "Already Connected" without touching audio. Ask for
	// the A2DP profile directly; the remote UUID is what it advertises (sink),
	// the local one is ours (source). Try both, then the generic call.
	var last error
	for _, call := range []struct {
		method string
		args   []interface{}
	}{
		{"org.bluez.Device1.ConnectProfile", []interface{}{a2dpSink}},
		{"org.bluez.Device1.ConnectProfile", []interface{}{a2dpSource}},
		{"org.bluez.Device1.Connect", nil},
	} {
		err := obj.CallWithContext(cctx, call.method, 0, call.args...).Err
		if err == nil {
			return nil
		}
		last = err
	}
	if strings.Contains(strings.ToLower(errString(last)), "already connected") {
		// BlueZ counts the RFCOMM link as connected and may not expose a
		// dedicated "profile already up" error; let the sink check decide.
		return nil
	}
	return fmt.Errorf("wpp: a2dp connect: %w", last)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

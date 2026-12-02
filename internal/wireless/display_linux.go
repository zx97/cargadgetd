//go:build linux

package wireless

import (
	"fmt"
	"sync"

	"github.com/godbus/dbus/v5"
)

// mce is Sailfish's mode control entity: it owns display blanking, dimming and
// device suspend. A phone that blanks while Android Auto is projected suspends
// its CPU, the encode loop stops, and the car is left with a frozen picture -
// measured on the lab unit as "shell ... not responding" 27s into a session
// after the phone had gone to sleep.
const (
	mceService = "com.nokia.mce"
	mceIface   = "com.nokia.mce.request"
)

var mcePath = dbus.ObjectPath("/com/nokia/mce/request")

// keepaliveName identifies this daemon's request to mce.
const keepaliveName = "cargadgetd"

// KeepDisplayOn stops the phone from blanking, locking and suspending for the
// duration of a session, and returns the function that gives it back.
//
// Two mce requests, both allowed for the normal user on the system bus (verified
// on the phone: rc=0, no polkit prompt, so no root helper is involved):
//
//   - req_cpu_keepalive_start(name, true) keeps the CPU alive and asks for the
//     display to stay on; mce answers true when it accepts.
//   - req_display_blanking_pause pauses blanking as a second line of defence.
//
// A blanked phone suspends, the encode loop stops, and the car is left with a
// frozen picture — measured on the lab unit as "shell ... not responding" 27s
// into a session, right after the phone had locked.
func KeepDisplayOn(logf func(string, ...any)) (func(), error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	conn, err := dbus.SystemBus()
	if err != nil {
		return func() {}, fmt.Errorf("system bus: %w", err)
	}
	obj := conn.Object(mceService, mcePath)

	var accepted bool
	if err := obj.Call(mceIface+".req_cpu_keepalive_start", 0, keepaliveName, true).Store(&accepted); err != nil {
		return func() {}, fmt.Errorf("cpu keepalive: %w", err)
	}
	if !accepted {
		return func() {}, fmt.Errorf("cpu keepalive refused by mce")
	}
	if err := obj.Call(mceIface+".req_display_blanking_pause", 0).Err; err != nil {
		logf("display: blanking pause: %v", err)
	} else {
		logf("display: blanking paused and cpu kept alive — the phone will not lock while projecting")
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			if err := obj.Call(mceIface+".req_cpu_keepalive_stop", 0, keepaliveName).Err; err != nil {
				logf("display: cpu keepalive stop: %v", err)
			}
			if err := obj.Call(mceIface+".req_display_cancel_blanking_pause", 0).Err; err != nil {
				logf("display: cancel blanking pause: %v", err)
			} else {
				logf("display: blanking and keepalive released")
			}
		})
	}, nil
}

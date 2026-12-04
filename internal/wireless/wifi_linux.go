//go:build linux

package wireless

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// wifiSSID returns the SSID wlan0 is associated with, or "".
func wifiSSID(iface string) string {
	out, err := exec.Command("/usr/sbin/iw", "dev", iface, "link").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "SSID:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "SSID:"))
		}
	}
	return ""
}

// wifiIPv4 returns the first IPv4 address on iface, or "".
//
// An address is only reported while the interface is up. Taking it down leaves
// the lease attached (measured 2026-12-04: "ifconfig wlan0 down" kept
// inet 10.0.1.18 and iw said "Not connected"), and ConnMan went on reporting the
// technology Powered=true Connected=true with no carrier at all. A caller that
// asked "is the phone on the car's Wi-Fi?" was told yes by the stale address.
func wifiIPv4(iface string) string {
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return ""
	}
	if ifi.Flags&net.FlagUp == 0 {
		return ""
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil {
			return ipnet.IP.String()
		}
	}
	return ""
}

// logWiFi logs the current association and IPv4 address.
func logWiFi(iface string, logf func(string, ...any)) {
	if logf == nil {
		return
	}
	logf("wifi: %s current ssid=%q ip=%q", iface, wifiSSID(iface), wifiIPv4(iface))
}

// WatchLink reports the interface's association for the duration of a session.
//
// A Wi-Fi link that goes away mid-session is indistinguishable, from the
// session's point of view, from a head unit that stopped talking: the writes
// block, nothing arrives, and the silence watchdog eventually ends it. Having
// wlan0's SSID and address in the log is what tells those two apart without a
// second machine to look from. onLost, when set, runs as soon as the
// association disappears — the session is over by then.
func WatchLink(ctx context.Context, iface string, logf func(string, ...any), onLost func()) {
	if iface == "" || logf == nil {
		return
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	prev := ""
	prevState := ""
	lost := false
	for {
		ssid, ip := wifiSSID(iface), wifiIPv4(iface)
		cur := fmt.Sprintf("ssid=%q ip=%q", ssid, ip)
		state := connmanStateOf(ssid)
		// The service state matters on its own: ConnMan moves it to "ready"
		// when its Connect completes, and on this bench that completion is what
		// deauthenticates the station. Logging only at link changes hid the
		// transition itself.
		if state != prevState {
			logf("link: connman %q state %s → %s", ssid, orDash(prevState), orDash(state))
			prevState = state
		}
		if cur != prev {
			switch {
			case prev == "":
				logf("link: %s %s connman=%s", iface, cur, state)
			case ssid == "" || ip == "":
				logf("link: LOST %s %s connman=%s (was %s)", iface, cur, state, prev)
				if !lost && onLost != nil {
					lost = true
					onLost()
				}
			default:
				logf("link: %s moved to %s connman=%s (was %s)", iface, cur, state, prev)
			}
			prev = cur
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// orDash renders an empty state as "-" so the log stays readable.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// connmanStateOf returns ConnMan's State for the service named ssid, or "-".
func connmanStateOf(ssid string) string {
	if ssid == "" {
		return "-"
	}
	conn, err := dbus.SystemBus()
	if err != nil {
		return "?"
	}
	services, err := connmanWiFiServices()
	if err != nil {
		return "?"
	}
	for _, svc := range services {
		if strings.EqualFold(svc.Name, ssid) {
			return connmanServiceState(conn, svc.Path)
		}
	}
	return "none"
}

// defaultGateway returns the IPv4 gateway of iface, or "".
//
// A head unit hands out its own address as the default route of the access
// point it just made us join, and the Android Auto endpoint is that address on
// port 6730. Android Auto does not read it from the start request: its own log
// says "Launch projection 192.168.43.1 6730" as a constant. Reading the route is
// the portable way to find the same address when a unit never sends id=1.
func defaultGateway(iface string) string {
	if iface == "" {
		return ""
	}
	out, err := exec.Command("/usr/sbin/ip", "-4", "route", "show", "dev", iface).Output()
	if err != nil {
		out, err = exec.Command("/sbin/ip", "-4", "route", "show", "dev", iface).Output()
		if err != nil {
			return ""
		}
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) >= 3 && f[0] == "default" && f[1] == "via" {
			if ip := net.ParseIP(f[2]); ip != nil && ip.To4() != nil {
				return f[2]
			}
		}
	}
	return ""
}

// waitWifi blocks until iface is associated with want and has an IPv4 address.
// psk comes from the WPP handshake: with it the AP is provisioned on the spot,
// which is what a head unit whose SSID changes between sessions needs.
func waitWifi(ctx context.Context, iface, want, psk, wantIPPrefix string, timeout time.Duration, logf func(string, ...any), st *Status) error {
	start := time.Now()
	nextJoin := start
	prev := ""
	joins := 0
	// The interface's network before we touch it: a cancelled or failed join
	// leaves wlan0 with no SSID and no address, and the phone loses Wi-Fi
	// entirely until someone notices.
	homeSSID := wifiSSID(iface)
	if homeSSID != "" && !strings.EqualFold(homeSSID, want) {
		RememberHomeSSID(homeSSID)
	}
	// The join runs in its own goroutine: connmanJoin only returns once ConnMan
	// reports the service, which took 19-30s on the bench while the association
	// and the DHCP lease were already usable. Blocking here wasted the head unit's
	// whole window. One join at a time, cancelled when we leave.
	joinCtx, cancelJoins := context.WithCancel(ctx)
	defer cancelJoins()
	joinCh := make(chan error, 1)
	joinBusy := false

	joined := false
	defer func() {
		// Only on failure. Restoring unconditionally switched back to the home
		// network one second after a successful join, which looked exactly like
		// the head unit giving up.
		if joined || homeSSID == "" || strings.EqualFold(homeSSID, want) {
			return
		}
		if err := connmanJoin(homeSSID, ""); err != nil {
			logf("wifi: could not restore %q: %v", homeSSID, err)
			return
		}
		logf("wifi: restored %q", homeSSID)
	}()
	for {
		ssid := wifiSSID(iface)
		ip := wifiIPv4(iface)
		match := want == "" || strings.EqualFold(ssid, want)
		// The address must come from the head unit's own network: after a join
		// the interface keeps its previous lease for a moment, and taking that
		// as success made the TCP dial leave through the home router.
		ipOK := ip != "" && (wantIPPrefix == "" || strings.HasPrefix(ip, wantIPPrefix))
		if cur := fmt.Sprintf("ssid=%q ip=%q", ssid, ip); cur != prev {
			logf("wifi: %s now %s at +%s (want %q)", iface, cur, sinceText(start), want)
			prev = cur
		}
		st.Setf("Car Wi-Fi", match && ipOK, "current=%q want=%q ip=%q", ssid, want, ip)
		if match && ipOK {
			logf("wifi: %s ssid=%q ip=%s after %s", iface, ssid, ip, sinceText(start))
			st.Step("Wi-Fi joined: %q (%s)", ssid, ip)
			joined = true
			return nil
		}
		// A saved network does not switch while another one is preferred.
		// Ask ConnMan to connect the car's AP, then keep polling. Only while the
		// interface is not on the wanted SSID: re-issuing the join once the
		// association is up (waiting for DHCP) made the link flap on the bench.
		if want != "" && !match && !joinBusy && time.Now().After(nextJoin) {
			joinBusy = true
			joins++
			n := joins
			go func() {
				t := time.Now()
				err := connmanJoinCtx(joinCtx, want, psk)
				if err != nil {
					logf("wifi: join #%d %q failed after %s: %v", n, want, sinceText(t), err)
				} else {
					logf("wifi: join #%d %q accepted by ConnMan in %s", n, want, sinceText(t))
				}
				select {
				case joinCh <- err:
				default:
				}
			}()
		}
		if time.Since(start) > timeout {
			return fmt.Errorf("wifi: %s not on %q with IPv4 after %s (ssid=%q ip=%q, %d join calls)",
				iface, want, timeout, ssid, ip, joins)
		}
		select {
		case err := <-joinCh:
			joinBusy = false
			nextJoin = time.Now().Add(2 * time.Second)
			if err != nil {
				st.Set("Wi-Fi join", false, err.Error())
			} else {
				st.Set("Wi-Fi join", true, "accepted by ConnMan")
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

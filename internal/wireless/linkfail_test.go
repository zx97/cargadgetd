package wireless

import (
	"errors"
	"fmt"
	"testing"
)

// A page that was cancelled must not buy the four-second wait for a link that
// never started: the grace period is only for a page that came back empty while
// BlueZ might still be bringing the link up.
func TestHardLinkFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"page cancelled", fmt.Errorf("%w after 5s", errPageCancelled), true},
		{"bluez page timeout", errors.New("br-connection-page-timeout"), true},
		{"adapter not powered", errors.New("br-connection-adapter-not-powered"), true},
		{"unreachable", errors.New("Bluetooth unreachable (ignition on?)"), true},
		{"context cancelled", errors.New("context canceled"), false},
		{"in progress", errors.New("org.bluez.Error.InProgress"), false},
		{"refused", errors.New("br-connection-refused"), false},
	}
	for _, c := range cases {
		if got := hardLinkFailure(c.err); got != c.want {
			t.Errorf("%s: hardLinkFailure(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

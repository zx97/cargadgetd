package session

import "testing"

func TestNavFocusType(t *testing.T) {
	cases := []struct {
		name    string
		body    []byte
		typ     int
		present bool
	}{
		{"none", []byte{0x08, 0x00}, navFocusNone, true},
		{"projected", []byte{0x08, 0x01}, navFocusProjected, true},
		{"native", []byte{0x08, 0x02}, navFocusNative, true},
		{"empty request", nil, 0, false},
		{"unrelated field", []byte{0x10, 0x01}, 0, false},
	}
	for _, c := range cases {
		typ, present := navFocusType(c.body)
		if typ != c.typ || present != c.present {
			t.Errorf("%s: got (%d,%v), want (%d,%v)", c.name, typ, present, c.typ, c.present)
		}
	}
}

// The answer must not claim navigation when the head unit asked for none: that
// is what pinned the unit's volume control to the guidance stream.
func TestNavFocusAnswerFollowsTheRequest(t *testing.T) {
	for _, body := range [][]byte{{0x08, 0x00}, {0x08, 0x02}} {
		typ, present := navFocusType(body)
		if !present {
			t.Fatalf("body %x not parsed", body)
		}
		if typ == navFocusProjected {
			t.Fatalf("body %x parsed as projected", body)
		}
	}
}

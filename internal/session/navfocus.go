package session

import "fmt"

// NavigationFocusMessage.Type, from aap_protobuf: the head unit and the phone
// exchange this to say who is doing the navigating. It is not cosmetic: while
// the phone claims PROJECTED, a head unit points its volume knob at the
// guidance stream, so music volume cannot be changed (measured on a VW MIB3).
const (
	navFocusNone      = 0
	navFocusProjected = 1
	navFocusNative    = 2
)

// navFocusType reads field 1 (type) of a NavigationFocus message.
// present is false for an empty or malformed body, which keeps the caller able
// to fall back to its previous behaviour instead of guessing.
func navFocusType(body []byte) (typ int, present bool) {
	if len(body) < 2 || body[0] != 0x08 {
		return 0, false
	}
	v, n := readVarint(body[1:])
	if n == 0 {
		return 0, false
	}
	return int(v), true
}

func navFocusNameOfBody(body []byte) string {
	if t, ok := navFocusType(body); ok {
		return navFocusName(t)
	}
	return "unknown"
}

func navFocusName(t int) string {
	switch t {
	case navFocusNone:
		return "none"
	case navFocusProjected:
		return "projected"
	case navFocusNative:
		return "native"
	}
	return fmt.Sprintf("type=%d", t)
}

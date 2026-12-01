package session

import (
	"testing"
	"time"
)

func TestAudioFocusGrantedState(t *testing.T) {
	grants := []int{AudioFocusStateGain, AudioFocusStateGainTransient, AudioFocusStateGainMediaOnly, AudioFocusStateGainGuidanceOnly}
	for _, s := range grants {
		if !AudioFocusGrantedState(s) {
			t.Errorf("state %d must be a grant", s)
		}
	}
	for _, s := range []int{AudioFocusStateInvalid, AudioFocusStateLoss, AudioFocusStateLossTransient} {
		if AudioFocusGrantedState(s) {
			t.Errorf("state %d must not be a grant", s)
		}
	}
}

func TestAudioTopUp(t *testing.T) {
	tick := 33 * time.Millisecond
	cases := []struct {
		name    string
		elapsed time.Duration
		lead    int
		sent    int
		burst   int
		want    int
	}{
		{"first call primes the lead", 0, 3, 0, 4, 3},
		{"on schedule sends nothing", 100 * time.Millisecond, 3, 6, 4, 0},
		{"falling behind catches up", 200 * time.Millisecond, 3, 3, 4, 4},
		{"never bursts past the cap", 2 * time.Second, 3, 3, 4, 4},
		{"ahead sends nothing", 100 * time.Millisecond, 3, 10, 4, 0},
	}
	for _, c := range cases {
		if got := AudioTopUp(c.elapsed, tick, c.lead, c.sent, c.burst); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

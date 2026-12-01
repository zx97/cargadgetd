package session

import "time"

// AudioFocusRequestType: what the phone ASKS for. Four values only - there is no
// MEDIA_ONLY or GUIDANCE_REQUEST in the request enum; those exist only as
// states. Sending 5 here (as an earlier version did) asks for LOSS_TRANSIENT and
// the unit ignores it, which cost four 2s timeouts on a VW MIB3.
const (
	AudioFocusReqGain              = 1
	AudioFocusReqGainTransient     = 2
	AudioFocusReqGainTransientDuck = 3
	AudioFocusReqRelease           = 4
)

// AudioFocusState is what the head unit ANSWERS. It has one value more than the
// request enum: LOSS_TRANSIENT_CAN_DUCK sits at 4, which pushes LOSS_TRANSIENT
// to 5, GAIN_MEDIA_ONLY to 6 and GAIN_TRANSIENT_GUIDANCE_ONLY to 7.
const (
	AudioFocusStateInvalid           = 0
	AudioFocusStateGain              = 1
	AudioFocusStateGainTransient     = 2
	AudioFocusStateLoss              = 3
	AudioFocusStateLossTransientDuck = 4
	AudioFocusStateLossTransient     = 5
	AudioFocusStateGainMediaOnly     = 6
	AudioFocusStateGainGuidanceOnly  = 7
)

// AudioFocusGrantedState reports whether a state means "you may play".
//
// The previous test was "field 1 is non-zero", which counted LOSS (3) and
// LOSS_TRANSIENT (4) as grants. Measured on a VW MIB3: the unit revoked audio
// focus 18 s into the session (body 08031001) and the phone kept pushing PCM
// into a stream it no longer owned.
func AudioFocusGrantedState(state int) bool {
	switch state {
	case AudioFocusStateGain, AudioFocusStateGainTransient,
		AudioFocusStateGainMediaOnly, AudioFocusStateGainGuidanceOnly:
		return true
	}
	// LOSS_TRANSIENT_CAN_DUCK (4) would mean "keep playing, quieter"; the shell
	// has no per-stream gain, so it stops like the other losses rather than
	// ignoring the unit's request.
	return false
}

// AudioTopUp returns how many PCM chunks to send now so the head unit's sink
// stays lead chunks ahead of real time, capped at maxBurst.
//
// Sending exactly one 33 ms chunk per 30 fps video frame leaves no margin at
// all: every scheduling hiccup starves the sink. Measured on a VW MIB3, that
// produced five underflows in twenty seconds, and the unit answered by taking
// audio focus away — after which its volume control stayed on the guidance
// stream and music volume could not be changed.
func AudioTopUp(elapsed, tick time.Duration, lead, sent, maxBurst int) int {
	if tick <= 0 || lead < 0 {
		return 0
	}
	want := int(elapsed/tick) + lead
	need := want - sent
	if need <= 0 {
		return 0
	}
	if maxBurst > 0 && need > maxBurst {
		need = maxBurst
	}
	return need
}

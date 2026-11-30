package session

import "time"

// AudioFocusRequestType, from aap_protobuf: what the phone asks the head unit
// for. GAIN is generic ("I may play anything"), GAIN_MEDIA_ONLY says "music,
// not guidance" - and a unit that receives the generic one may present the
// stream as guidance, which is exactly the "volume stuck on navigation"
// symptom measured on a VW MIB3.
const (
	AudioFocusReqNone                  = 0
	AudioFocusReqGain                  = 1
	AudioFocusReqGainTransient         = 2
	AudioFocusReqLoss                  = 3
	AudioFocusReqLossTransient         = 4
	AudioFocusReqGainMediaOnly         = 5
	AudioFocusReqGainTransientGuidance = 6
)

// AudioFocusState, from aap_protobuf AudioFocusStateType.
const (
	AudioFocusNone                  = 0
	AudioFocusGain                  = 1
	AudioFocusGainTransient         = 2
	AudioFocusLoss                  = 3
	AudioFocusLossTransient         = 4
	AudioFocusGainMediaOnly         = 5
	AudioFocusGainTransientGuidance = 6
)

// AudioFocusGrantedState reports whether a state means "you may play".
//
// The previous test was "field 1 is non-zero", which counted LOSS (3) and
// LOSS_TRANSIENT (4) as grants. Measured on a VW MIB3: the unit revoked audio
// focus 18 s into the session (body 08031001) and the phone kept pushing PCM
// into a stream it no longer owned.
func AudioFocusGrantedState(state int) bool {
	switch state {
	case AudioFocusGain, AudioFocusGainTransient, AudioFocusGainMediaOnly, AudioFocusGainTransientGuidance:
		return true
	}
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

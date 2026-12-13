package main

import (
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cargadgetd/cargadgetd/internal/session"
	"github.com/cargadgetd/cargadgetd/internal/shell"
)

type pcmOut struct {
	md       *session.MD
	ui       *shell.Shell
	usb      bool
	want     bool
	tick     time.Duration
	channels int
	rate     int
	buf      []int16
	dump     *pcmDumper

	mu     sync.Mutex
	ts     uint64
	tsInit bool
	opened atomic.Bool
	openMu sync.Mutex

	// drainBuf takes audio out of the mixer while the unit has been handed its
	// own source back: without it PlayBlocking stalls the loopback, the queue
	// stays full of silence and SoundWithin never sees the player's audio, so the
	// focus is never asked for again.
	drainBuf []int16

	// The start of an announcement is the part that gets lost: the unit needs a
	// lead of audio after its StartInd, and the focus round trip happens while
	// the prompt is already sounding. hold stops the discard and collects the
	// newest second; pending carries it to the guidance stream once focus
	// arrives.
	hold    bool
	pending []int16
	frames  int // frames per tick
	lead    int // frames held before the guidance stream starts
	maxHold int // frames kept at most

	// Focus policy state, owned by focusTick (see there).
	silent       bool
	silentFrames int
	loudSince    time.Time
	askedAt      time.Time
	ducked       bool

	videoTS   atomic.Uint64
	coolUntil atomic.Int64
	coolN     atomic.Uint64
	kick      chan struct{}
}

func newPCMOut(md *session.MD, ui *shell.Shell, usb, want bool, tick time.Duration, channels, rate int, buf []int16) *pcmOut {
	return &pcmOut{
		md: md, ui: ui, usb: usb, want: want, tick: tick,
		channels: channels, rate: rate, buf: buf,
		dump: newPCMDumper("usb"),
		// Nothing is playing when the channel opens: start as silent so the
		// focus is handed back instead of held.
		silent:   true,
		drainBuf: make([]int16, len(buf)),
		kick:     make(chan struct{}, 1),
		frames:   len(buf) / channels,
		// 200 ms of lead, one second kept: the same shape carfish-lib settled on
		// for a real unit (kGuidancePrimeMs / kGuidanceMaxQueuedMs).
		lead:    rate / 5,
		maxHold: rate,
	}
}

func (p *pcmOut) close() { p.dump.close() }

func (p *pcmOut) arm() {
	p.ui.Mixer().SetOnPlay(func() {
		p.kickOpen()
	})
	go func() {
		for {
			select {
			case <-p.md.Done():
				return
			case <-p.kick:
				p.ensureOpen()
			}
		}
	}()
}

func (p *pcmOut) kickOpen() {
	if !p.want {
		return
	}
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

func (p *pcmOut) ensureOpen() {
	if !p.want {
		return
	}
	p.openMu.Lock()
	defer p.openMu.Unlock()
	if p.opened.Load() {
		return
	}
	if p.usb {
		_ = p.md.WaitVideoAcked(2 * time.Second)
	}
	if err := p.md.OpenAudio(); err != nil {
		log.Printf("audio: open failed: %v", err)
		return
	}
	p.opened.Store(true)
	if err := p.md.OpenGuideAudio(); err != nil {
		log.Printf("guidance channel: %v", err)
	}
	// Until proven otherwise, what follows is an announcement: it mixes over the
	// unit's own source instead of taking it over.
	p.md.SetGuideAudio(true)
	p.mu.Lock()
	p.tsInit = false
	p.mu.Unlock()
	log.Printf("audio: opened (silence until an app plays)")
}

func (p *pcmOut) send(chunks int, baseTS uint64) {
	if !p.want || !p.opened.Load() || !p.md.AudioFocusGranted() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.tsInit {
		p.ts = baseTS
		p.tsInit = true
		log.Printf("audio clock sync: audioTS=%d (video ts)", p.ts)
	}
	step := uint64(p.tick / time.Microsecond)
	// The held prompt goes first. Its first sample reaches the unit as soon as
	// the lead is there, before any live chunk of the same prompt.
	if p.hold {
		if len(p.pending) < p.lead*p.channels {
			// Still collecting the lead. Keep taking audio out of the mixer,
			// otherwise PlayBlocking stalls the loopback and the prompt stops
			// growing.
			p.ui.Mixer().Mix(p.buf)
			p.pending = append(p.pending, p.buf...)
			return
		}
		p.flushPrompt(step)
	}
	for i := 0; i < chunks; i++ {
		if p.usb && p.md.AudioInFlight() >= int(session.MaxUSBAudioInFlight) {
			return
		}
		p.ts += step
		p.ui.Mixer().Mix(p.buf)
		p.silent = isSilentPCM(p.buf)
		p.dump.write(p.buf, p.channels, p.rate)
		if err := p.md.SendPCM(p.ts, shell.PCM16LE(p.buf)); err != nil {
			if errors.Is(err, session.ErrNoAudioCredit) {
				return
			}
			log.Printf("send pcm: %v", err)
			return
		}
	}
}

// holdPrompt drains the mixer without losing the audio: it is what an
// announcement sounds into while the unit decides on the focus request.
func (p *pcmOut) holdPrompt() {
	p.ui.Mixer().Mix(p.drainBuf)
	if p.md.GuideChannel() == 0 {
		p.pending = p.pending[:0]
		return
	}
	keep := p.maxHold * p.channels
	if over := len(p.pending) + len(p.drainBuf) - keep; over > 0 && over <= len(p.pending) {
		over -= over % p.channels
		p.pending = append(p.pending[:0], p.pending[over:]...)
	}
	p.pending = append(p.pending, p.drainBuf...)
}

// flushPrompt starts the guidance stream and sends everything held, one tick at
// a time, so the unit sees a continuous stream from the first sample. Called
// with p.mu held.
func (p *pcmOut) flushPrompt(step uint64) {
	if len(p.pending) == 0 {
		return
	}
	if err := p.md.StartGuideAudio(); err != nil {
		log.Printf("audio: %v - dropping %dms of announcement", err, len(p.pending)*1000/(p.channels*p.rate))
		p.pending = p.pending[:0]
		p.hold = false
		return
	}
	for len(p.pending) > 0 {
		n := p.frames * p.channels
		if n > len(p.pending) {
			n = len(p.pending)
		}
		chunk := p.pending[:n]
		p.ts += step
		p.dump.write(chunk, p.channels, p.rate)
		if err := p.md.SendPCM(p.ts, shell.PCM16LE(chunk)); err != nil {
			if !errors.Is(err, session.ErrNoAudioCredit) {
				log.Printf("send pcm: %v", err)
			}
			break
		}
		p.pending = p.pending[n:]
	}
	p.pending = p.pending[:0]
	p.hold = false
}

func (p *pcmOut) withVideo(ts uint64) {
	if p.usb {
		return
	}
	p.focusTick()
	if !p.md.AudioFocusGranted() {
		if p.hold {
			p.holdPrompt()
		} else {
			p.ui.Mixer().Mix(p.drainBuf)
		}
	} else {
		p.send(1, ts)
	}
}

// focusTick owns the audio focus, once per audio tick, before send. Three things
// stay true:
//
//   - the unit gets its own source back after two seconds of silence, so the
//     driver keeps their volume and their other inputs;
//   - the audio is only asked for when there is something to hear. The music
//     loopback feeds silence continuously, so asking on every play() took the
//     unit's source back about a second after the driver had chosen it;
//   - a short sound ducks under the unit's source (MAY_DUCK); only music - four
//     seconds of continuous sound - asks to take that source over.
func (p *pcmOut) focusTick() {
	if !p.want || !p.opened.Load() {
		return
	}
	if !p.md.AudioFocusGranted() {
		if !p.ui.Mixer().SoundWithin(400 * time.Millisecond) {
			return
		}
		retry := time.Second
		if p.md.AudioFocusLostByUnit() {
			// The driver picked another source on the unit: worth one more try
			// for real sound, but not a fight.
			retry = 5 * time.Second
		}
		if time.Since(p.askedAt) < retry {
			return
		}
		p.askedAt = time.Now()
		log.Printf("audio: sound ready - asking the unit to duck its own source")
		if err := p.md.RequestDuckFocus(); err != nil {
			log.Printf("audio: focus request: %v", err)
			return
		}
		p.ducked = true
		// Only a unit with a guidance sink needs the hold: it is the start of an
		// announcement that the stream's lead protects. Without one, holding
		// would just delay the same audio on the media channel.
		p.hold = p.md.GuideChannel() != 0
		p.md.SetGuideAudio(true)
		p.mu.Lock()
		p.tsInit = false
		p.mu.Unlock()
		return
	}
	if p.silent {
		// A prompt shorter than the lead would otherwise wait for audio that
		// never comes: send what is held before handing the focus back.
		if p.hold {
			p.mu.Lock()
			p.flushPrompt(uint64(p.tick / time.Microsecond))
			p.mu.Unlock()
		}
		p.silentFrames++
		if p.silentFrames > 15 {
			p.loudSince = time.Time{}
		}
		if p.silentFrames == 60 {
			p.silentFrames = 0
			p.md.StopGuideAudio()
			if err := p.md.ReleaseAudioFocus(); err != nil {
				log.Printf("audio: focus release: %v", err)
			} else {
				log.Printf("audio: 2s idle - focus released, guidance stream closed, the car keeps its own source")
			}
		}
		return
	}
	p.silentFrames = 0
	if p.loudSince.IsZero() {
		p.loudSince = time.Now()
	}
	// Eight seconds, not four: a navigation announcement measured 2.3 to 4.4 s, and
	// at four the daemon took the unit's source on an ordinary prompt while the
	// unit had answered GAIN_TRANSIENT_GUIDANCE_ONLY. Past eight seconds it is
	// music: move to the media channel and ask for the source.
	if p.ducked && time.Since(p.loudSince) > 8*time.Second {
		log.Printf("audio: 8s of sound - music on the media channel, asking for the unit's source")
		p.hold = false
		p.pending = p.pending[:0]
		p.md.StopGuideAudio()
		p.md.SetGuideAudio(false)
		if err := p.md.UpgradeToGain(); err != nil {
			log.Printf("audio: focus upgrade: %v", err)
		} else {
			p.ducked = false
		}
	}
}

// isSilentPCM reports whether every sample is zero.
func isSilentPCM(pcm []int16) bool {
	for _, v := range pcm {
		if v != 0 {
			return false
		}
	}
	return true
}

func (p *pcmOut) startUSB() {
	if !p.usb || !p.want {
		return
	}
	go func() {
		tick := time.NewTicker(p.tick)
		defer tick.Stop()
		for {
			select {
			case <-p.md.Done():
				return
			case <-tick.C:
				p.focusTick()
				if !p.opened.Load() {
					continue
				}
				if !p.md.AudioFocusGranted() {
					if p.hold {
						p.holdPrompt()
					} else {
						p.ui.Mixer().Mix(p.drainBuf)
					}
					continue
				}
				if until := p.coolUntil.Load(); until != 0 && time.Now().UnixNano() < until {
					continue
				}
				p.send(1, p.videoTS.Load())
				if p.md.AudioInFlight() >= int(session.MaxUSBAudioInFlight) {
					if err := p.md.WaitAudioCredit(p.tick + 20*time.Millisecond); err != nil {
						p.stall("audio ticker")
					}
				}
			}
		}
	}()
}

func (p *pcmOut) stall(reason string) {
	p.md.AbandonAudioCredit(reason)
	n := p.coolN.Add(1)
	p.coolUntil.Store(time.Now().Add(2 * time.Second).UnixNano())
	if n <= 5 || n%25 == 0 {
		log.Printf("audio ack slow - cool-and-retry (n=%d)", n)
	}
}

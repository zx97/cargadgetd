package shell

import (
	"sync"
	"time"
)

// Mixer queues plugin PCM into the USB output format.
// Play is a FIFO: consecutive chunks from one stream are concatenated, not
// overlapping-added. (Saturating-add of each play() made music loopback into
// mush — every ~42ms chunk was mixed on top of the previous one.)
type Mixer struct {
	mu      sync.Mutex
	cond    *sync.Cond
	rate    int
	chans   int
	pending []int16
	onPlay  func()
	primed  bool // true after we have held one Mix-chunk ahead
	// underrun counts consecutive Mix calls with an empty queue, so the
	// prebuffer is only rebuilt after a real gap, not after jitter.
	underrun int
	closed   bool // PlayBlocking returns; session capture is stopping

	// last is the previous chunk actually written, used to hold audio when the
	// producer is late. heldFrames and shortChunks count what that cost, so the
	// daemon can say "the producer is late" instead of leaving us guessing.
	last        []int16
	heldFrames  uint64
	shortChunks uint64

	// lastSound is when non-silent PCM was last queued. The music loopback also
	// feeds silence, continuously, so "a plugin called Play" says nothing about
	// whether there is anything to hear - and asking the head unit for the audio
	// every time it does drags its source back to us every second.
	lastSound time.Time
}

func NewMixer(rate, chans int) *Mixer {
	if rate <= 0 {
		rate = 48000
	}
	if chans < 1 {
		chans = 2
	}
	m := &Mixer{rate: rate, chans: chans}
	m.cond = sync.NewCond(&m.mu)
	return m
}

func (m *Mixer) maxPending() int {
	// Capture blocks at this ceiling (~400ms) so Pulse pauses the player
	// instead of this FIFO dropping samples. Mix still waits for two full
	// chunks before it starts, and never emits a short one.
	n := m.rate * m.chans * 400 / 1000
	if n < m.chans*256 {
		n = m.chans * 256
	}
	return n
}

// Play queues PCM. nframes is frames (not samples). Converted to host rate/chans.
func (m *Mixer) Play(pcm []int16, nframes, channels, rate int) {
	m.enqueue(pcm, nframes, channels, rate, false)
}

// PlayBlocking queues PCM and waits when the FIFO is at its ceiling.
// Loopback capture uses this so a slow USB ack pauses the phone player
// instead of throwing away samples. Unblock wakes a waiter during shutdown.
func (m *Mixer) PlayBlocking(pcm []int16, nframes, channels, rate int) {
	m.enqueue(pcm, nframes, channels, rate, true)
}

// Unblock releases PlayBlocking waiters. Later PlayBlocking calls return
// without queueing. Safe to call more than once.
func (m *Mixer) Unblock() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	m.cond.Broadcast()
	m.mu.Unlock()
}

func (m *Mixer) enqueue(pcm []int16, nframes, channels, rate int, block bool) {
	if m == nil || nframes <= 0 || channels < 1 {
		return
	}
	if rate <= 0 {
		rate = m.rate
	}
	host := resample(pcm, nframes, channels, rate, m.rate, m.chans)
	if len(host) == 0 {
		return
	}
	m.mu.Lock()
	if block {
		for !m.closed && len(m.pending)+len(host) > m.maxPending() {
			m.cond.Wait()
		}
		if m.closed {
			m.mu.Unlock()
			return
		}
	}
	if !allZero(host) {
		m.lastSound = time.Now()
	}
	m.pending = append(m.pending, host...)
	if !block {
		if extra := len(m.pending) - m.maxPending(); extra > 0 {
			m.pending = m.pending[extra:]
		}
	}
	on := m.onPlay
	m.mu.Unlock()
	if on != nil {
		on() // must return quickly — no USB/OpenAudio on this stack
	}
}

// SetOnPlay is invoked after PCM is queued. The callback must not block
// (host OpenAudio runs on its own goroutine).
func (m *Mixer) SetOnPlay(fn func()) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onPlay = fn
	m.mu.Unlock()
}

// PCM16LE encodes interleaved s16le.
func PCM16LE(s []int16) []byte {
	out := make([]byte, len(s)*2)
	for i, v := range s {
		out[i*2] = byte(v)
		out[i*2+1] = byte(v >> 8)
	}
	return out
}

func (m *Mixer) Pending() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pending) > 0
}

// Mix writes one host-format chunk into dst (zeros dst first).
// Starts only after two full chunks are queued (one to send, one ahead).
//
// A producer is allowed to be late. When the queue runs short, the missing
// frames repeat the tail of the audio we do have, crossfaded over one
// millisecond, instead of padding with silence.
//
// Silence was measurably wrong. With the PCM the car receives recorded for 20 s
// of a 440 Hz tone, a producer that paced itself with "play 10 ms, sleep 10 ms"
// left an all-zero 10 ms block between two loud windows and sample deltas of
// 0.24 where a 0.25-amplitude 440 Hz sine cannot exceed 0.014: a hole, which is
// an audible click, and the car's sink had nothing to play for that instant.
// Repeating the tail keeps the waveform continuous. A producer that genuinely
// stops still unprimes after half a second of nothing (a held chunk must not
// become a 33 ms buzz).
func (m *Mixer) Mix(dst []int16) {
	for i := range dst {
		dst[i] = 0
	}
	if m == nil || len(dst) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	need := len(dst)
	if !m.primed {
		if len(m.pending) < need*2 {
			return
		}
		m.primed = true
	}
	n := copy(dst, m.pending)
	m.pending = m.pending[n:]
	if n == need {
		m.underrun = 0
		m.last = append(m.last[:0], dst...)
		m.cond.Broadcast()
		return
	}
	if n == 0 {
		// Nothing at all: give a slow producer half a second before the
		// prebuffer requirement comes back.
		m.underrun++
		if m.underrun > 15 {
			m.primed = false
			m.underrun = 0
		}
	} else {
		m.underrun = 0
	}
	m.fillShort(dst, n)
	if n > 0 {
		m.last = append(m.last[:0], dst...)
	}
	m.cond.Broadcast()
}

// SoundWithin reports whether non-silent PCM reached the mixer in the last d.
// Silence is excluded on purpose: a producer that keeps calling Play with zeros
// must not be able to take the head unit's audio source.
func (m *Mixer) SoundWithin(d time.Duration) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.lastSound.IsZero() && time.Since(m.lastSound) <= d
}

// allZero reports whether every sample is zero, without allocating.
func allZero(s []int16) bool {
	for _, v := range s {
		if v != 0 {
			return false
		}
	}
	return true
}

// Held reports frames of wrap-fill (held instead of silenced) and the number of
// short Mix calls that needed it.
func (m *Mixer) Held() (frames, shorts uint64) {
	if m == nil {
		return 0, 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.heldFrames, m.shortChunks
}

// fillShort completes a short Mix (n of len(dst) samples written) by repeating
// audio rather than leaving zeros. Everything here is counted in frames: n is a
// sample count, and mixing the two units writes past the end of dst on stereo.
func (m *Mixer) fillShort(dst []int16, n int) {
	ch := m.chans
	if ch < 1 {
		return
	}
	needF := len(dst) / ch
	haveF := n / ch
	fill := needF - haveF
	if fill <= 0 {
		return
	}
	// The frame to crossfade from: the last real sample pair before the seam.
	var seam []int16
	switch {
	case haveF > 0 && haveF*ch <= len(dst):
		seam = dst[(haveF-1)*ch : haveF*ch]
	case len(m.last) == len(dst):
		seam = m.last[(needF-1)*ch:]
	}
	var src []int16
	switch {
	case haveF >= fill:
		// Natural continuation: repeat the tail we just wrote.
		src = dst[(haveF-fill)*ch : haveF*ch]
	case len(m.last) == len(dst):
		// The queue was empty: repeat the previous chunk's tail.
		src = m.last[(needF-fill)*ch:]
	default:
		return // nothing behind the first chunk: silence is all we have
	}
	copy(dst[n:], src)
	// One millisecond of crossfade at the seam. It must start *from* the held
	// sample and reach the wrap, not the other way round: starting at the wrap
	// leaves the same step the fade was meant to remove (measured: 0.105 where a
	// 440 Hz sine allows 0.014).
	if len(seam) == ch && fill >= 2 {
		cf := m.rate / 1000
		if cf > fill {
			cf = fill
		}
		for i := 0; i < cf; i++ {
			a := float64(i) / float64(cf-1) // 0 = held sample, 1 = wrapped waveform
			for c := 0; c < ch; c++ {
				dst[(haveF+i)*ch+c] = int16((1-a)*float64(seam[c]) + a*float64(dst[(haveF+i)*ch+c]))
			}
		}
	}
	m.heldFrames += uint64(fill)
	m.shortChunks++
}

func resample(in []int16, nframes, inCh, inRate, outRate, outCh int) []int16 {
	if nframes*inCh > len(in) {
		nframes = len(in) / inCh
	}
	if nframes <= 0 {
		return nil
	}
	if inRate == outRate && inCh == outCh {
		out := make([]int16, nframes*outCh)
		copy(out, in[:nframes*inCh])
		return out
	}
	outFrames := int(int64(nframes) * int64(outRate) / int64(inRate))
	if outFrames < 1 {
		outFrames = 1
	}
	out := make([]int16, outFrames*outCh)
	for of := 0; of < outFrames; of++ {
		src := of * inRate / outRate
		if src >= nframes {
			src = nframes - 1
		}
		for c := 0; c < outCh; c++ {
			ic := c
			if ic >= inCh {
				ic = 0
			}
			out[of*outCh+c] = in[src*inCh+ic]
		}
	}
	return out
}

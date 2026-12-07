package shell

import (
	"testing"
	"time"
)

func TestMixerPlayIsSequentialNotOverlapping(t *testing.T) {
	m := NewMixer(48000, 1)
	m.Play([]int16{20000, 20000}, 2, 1, 48000)
	m.Play([]int16{20000, 20000}, 2, 1, 48000)
	dst := make([]int16, 2)
	m.Mix(dst)
	if dst[0] != 20000 || dst[1] != 20000 {
		t.Fatalf("first chunk overlapped? %v", dst)
	}
	m.Mix(dst)
	if dst[0] != 20000 || dst[1] != 20000 {
		t.Fatalf("second chunk %v", dst)
	}
	// Drained: the mixer repeats the last chunk instead of emitting a hole (a
	// zero block is an audible click; see TestMixerHoldsAudioWhenTheProducerIsLate).
	// A producer that really stops unprimes after half a second and goes silent.
	m.Mix(dst)
	if dst[0] != 20000 {
		t.Fatalf("after drain: %v", dst)
	}
}

func TestMixerStreamChunksStayInOrder(t *testing.T) {
	m := NewMixer(48000, 2)
	a := make([]int16, 4)
	b := make([]int16, 4)
	for i := range a {
		a[i] = 100
		b[i] = 200
	}
	m.Play(a, 2, 2, 48000)
	m.Play(b, 2, 2, 48000)
	dst := make([]int16, 4)
	m.Mix(dst)
	for i, v := range dst {
		if v != 100 {
			t.Fatalf("chunk0[%d]=%d", i, v)
		}
	}
	m.Mix(dst)
	for i, v := range dst {
		if v != 200 {
			t.Fatalf("chunk1[%d]=%d", i, v)
		}
	}
}

func TestMixerDropsOldestWhenAhead(t *testing.T) {
	m := NewMixer(8000, 1)
	n := m.maxPending()
	pcm := make([]int16, n+100)
	for i := range pcm {
		pcm[i] = int16(i)
	}
	m.Play(pcm, len(pcm), 1, 8000)
	if m.Pending() && len(m.pending) > n {
		t.Fatalf("pending %d max %d", len(m.pending), n)
	}
}

func TestMixerStereoFromMono(t *testing.T) {
	m := NewMixer(48000, 2)
	m.Play([]int16{1000, 2000}, 2, 1, 48000)
	m.Play([]int16{3000, 4000}, 2, 1, 48000)
	dst := make([]int16, 4)
	m.Mix(dst)
	if dst[0] != 1000 || dst[1] != 1000 || dst[2] != 2000 || dst[3] != 2000 {
		t.Fatalf("got %v", dst)
	}
}

func TestMixerPrebuffersOneChunk(t *testing.T) {
	m := NewMixer(48000, 1)
	m.Play([]int16{1, 2}, 2, 1, 48000)
	dst := make([]int16, 2)
	m.Mix(dst)
	if dst[0] != 0 || dst[1] != 0 {
		t.Fatalf("emitted before one-ahead: %v", dst)
	}
	m.Play([]int16{3, 4}, 2, 1, 48000)
	m.Mix(dst)
	if dst[0] != 1 || dst[1] != 2 {
		t.Fatalf("first chunk %v", dst)
	}
	if len(m.pending) != 2 || m.pending[0] != 3 || m.pending[1] != 4 {
		t.Fatalf("ahead leftover %v", m.pending)
	}
}

func TestPlayBlockingWaitsUntilMixFreesRoom(t *testing.T) {
	m := NewMixer(1000, 1)
	fill := make([]int16, m.maxPending())
	for i := range fill {
		fill[i] = 1
	}
	m.PlayBlocking(fill, len(fill), 1, 1000)
	done := make(chan struct{})
	go func() {
		m.PlayBlocking([]int16{9}, 1, 1, 1000)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("blocked play returned before Mix")
	case <-time.After(40 * time.Millisecond):
	}
	dst := make([]int16, 1)
	m.Mix(dst)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("play stayed blocked after Mix")
	}
	if dst[0] != 1 {
		t.Fatalf("mix %v", dst)
	}
}

func TestPlayBlockingUnblockDropsWaiter(t *testing.T) {
	m := NewMixer(1000, 1)
	fill := make([]int16, m.maxPending())
	m.PlayBlocking(fill, len(fill), 1, 1000)
	done := make(chan struct{})
	go func() {
		m.PlayBlocking([]int16{9}, 1, 1, 1000)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("returned before Unblock")
	case <-time.After(40 * time.Millisecond):
	}
	m.Unblock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Unblock did not wake play")
	}
	m.mu.Lock()
	n := len(m.pending)
	m.mu.Unlock()
	if n != len(fill) {
		t.Fatalf("queued the dropped chunk: %d", n)
	}
}

// A short buffer repeats the tail of the audio instead of padding with zeros.
// A hole in the stream is an audible click on the car, and silence is exactly
// what a producer running a fraction of a percent slow used to produce every few
// seconds: measured as an all-zero 10 ms block inside 20 s of a 440 Hz tone.
func TestMixerHoldsAudioWhenTheProducerIsLate(t *testing.T) {
	m := NewMixer(48000, 1)
	eight := func(v int16) []int16 {
		s := make([]int16, 8)
		for i := range s {
			s[i] = v + int16(i)
		}
		return s
	}
	a, b := eight(10), eight(20)
	m.Play(a, 8, 1, 48000)
	m.Play(b, 8, 1, 48000)
	dst := make([]int16, 8)
	m.Mix(dst)
	if dst[0] != 10 {
		t.Fatalf("first chunk %v", dst)
	}
	m.Mix(dst)
	if dst[0] != 20 {
		t.Fatalf("second chunk %v", dst)
	}
	// The producer stalls. The chunk must repeat audio, never go silent.
	m.Mix(dst)
	for i, v := range dst {
		if v == 0 {
			t.Fatalf("hole at dst[%d] instead of held audio: %v", i, dst)
		}
	}
	if f, s := m.Held(); f != 8 || s != 1 {
		t.Fatalf("held frames=%d shorts=%d", f, s)
	}
	// A partly filled queue keeps its real head and holds only the rest.
	m.Play(eight(30)[:3], 3, 1, 48000)
	m.Mix(dst)
	if dst[0] != 30 || dst[1] != 31 || dst[2] != 32 {
		t.Fatalf("head %v", dst[:3])
	}
	for i := 3; i < 8; i++ {
		if dst[i] == 0 {
			t.Fatalf("hole at dst[%d] after a partial queue: %v", i, dst)
		}
	}
	if f, s := m.Held(); f != 13 || s != 2 {
		t.Fatalf("held frames=%d shorts=%d", f, s)
	}
}

// Stereo regression: fillShort writes frames, and counting samples instead
// panicked the daemon the moment a real (stereo) session ran short.
func TestMixerHoldsStereoWithoutIndexingPastTheChunk(t *testing.T) {
	m := NewMixer(48000, 2)
	chunk := make([]int16, 2*2048) // 2048 frames, like the USB chunk
	for i := range chunk {
		chunk[i] = int16(100 + i%7)
	}
	m.Play(chunk, 2048, 2, 48000)
	m.Play(chunk, 2048, 2, 48000)
	dst := make([]int16, 2*2048)
	m.Mix(dst) // first chunk, both channels non-zero
	for i, v := range dst {
		if v == 0 {
			t.Fatalf("dst[%d] empty in the real chunk", i)
		}
	}
	m.Mix(dst) // second chunk
	// Half a chunk behind: the tail must be held, not zeroed.
	m.Play(chunk[:2*1000], 1000, 2, 48000)
	m.Mix(dst)
	for i, v := range dst {
		if v == 0 {
			t.Fatalf("dst[%d] hole after a short queue: %d", i, v)
		}
	}
	// Nothing queued at all: the previous chunk is repeated.
	m.Mix(dst)
	for i, v := range dst {
		if v == 0 {
			t.Fatalf("dst[%d] hole on an empty queue: %d", i, v)
		}
	}
	if f, _ := m.Held(); f == 0 {
		t.Fatal("held frames not reported")
	}
}

// A producer that stops for good must not become a 33 ms buzz. Holding is for a
// producer that is LATE, not for one that is gone: after half a second of an
// empty queue the mixer unprimes and Mix goes silent again.
func TestMixerStopsHoldingWhenTheProducerIsGone(t *testing.T) {
	m := NewMixer(48000, 1)
	chunk := make([]int16, 16)
	for i := range chunk {
		chunk[i] = 1000 + int16(i)
	}
	m.Play(chunk, 16, 1, 48000)
	m.Play(chunk, 16, 1, 48000)
	dst := make([]int16, 16)
	m.Mix(dst)
	m.Mix(dst)
	// Queue empty from here on. Hold for a while, then go quiet.
	for i := 0; i < 20; i++ {
		m.Mix(dst)
	}
	for i, v := range dst {
		if v != 0 {
			t.Fatalf("still holding after 20 empty chunks (dst[%d]=%d): a stopped producer would buzz", i, v)
		}
	}
	if f, s := m.Held(); f == 0 || s == 0 {
		t.Fatalf("held frames=%d shorts=%d, expected the hold before giving up", f, s)
	}
}

// Silence is not sound. The music loopback feeds silence continuously, and a
// focus request per play() took the head unit's source back from the driver
// about a second after they had chosen it (measured in the van, 2026-12-06).
func TestMixerSilenceIsNotSound(t *testing.T) {
	m := NewMixer(48000, 2)
	if m.SoundWithin(time.Second) {
		t.Fatal("a fresh mixer reports sound")
	}
	m.Play(make([]int16, 2*480), 480, 2, 48000)
	if m.SoundWithin(time.Second) {
		t.Fatal("silence counts as sound: that is what stole the unit's source")
	}
	loud := make([]int16, 2*480)
	for i := range loud {
		loud[i] = 1000
	}
	m.Play(loud, 480, 2, 48000)
	if !m.SoundWithin(time.Second) {
		t.Fatal("real audio not reported")
	}
	if m.SoundWithin(0) {
		t.Fatal("a zero window must report nothing")
	}
}

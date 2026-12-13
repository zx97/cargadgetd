package livevid

import (
	"image"
	"strings"

	"github.com/cargadgetd/cargadgetd/internal/videoenc"
)

// codec turns one RGBA frame into one Annex-B H.264 access unit.
type codec interface {
	Name() string
	Encode(*image.RGBA) ([]byte, error)
	Close() error
}

func openCodec(w, h, fps, bps int, want string) (codec, error) {
	switch strings.ToLower(strings.TrimSpace(want)) {
	case videoenc.Software:
		return newX264(w, h, fps)
	case videoenc.SoftwareFast:
		return newX264Fast(w, h, fps)
	case videoenc.Hardware:
		return newDroid(w, h, fps, bps)
	case videoenc.HardwareAlt:
		return newDroidAlt(w, h, fps, bps)
	default:
		return newDroid(w, h, fps, bps)
	}
}

const (
	minBps     = 250_000
	crispFloor = 1_500_000
	// defaultFrameBudget is the CBR target per frame in bytes: ~20KB (4.8 Mbps
	// at 30fps). A 720p hardware IDR at 1.5 Mbps was ~31KB, about 5x an
	// ordinary frame, so this lands a typical IDR near 100KB. A larger picture
	// is still sent: USB fragments it, and reopening the encoder to shrink it
	// killed Codec2. Software x264 stays CQP and ignores this.
	// Video.FrameBytes overrides it: a VW MIB3 over a phone hotspot answered
	// "send h264: send timeout" at this rate and held sessions at 6000.
	defaultFrameBudget = 20_000
)

func hwBitrate(w, h, fps, hintKBPS int) int {
	return hwBitrateFrameBudget(w, h, fps, hintKBPS, 0)
}

// hwBitrateFrameBudget is hwBitrate with an explicit per-frame budget: 0 keeps
// defaultFrameBudget.
func hwBitrateFrameBudget(w, h, fps, hintKBPS, budget int) int {
	_ = w
	_ = h
	if fps < 1 {
		fps = 30
	}
	if budget <= 0 {
		budget = defaultFrameBudget
	}
	bps := budget * 8 * fps
	if bps < crispFloor {
		bps = crispFloor
	}
	if bps > 6_000_000 {
		bps = 6_000_000
	}
	// Legacy hint only raises. A stale 400 kbps call site must not undo the floor.
	if hint := hintKBPS * 1000; hintKBPS > 1000 && hint > bps {
		bps = hint
	}
	return bps
}

// stepDown drops one quarter, but not below floor (and never below minBps).
func stepDown(bps, floor int) int {
	if bps <= 0 {
		return bps
	}
	if floor < minBps {
		floor = minBps
	}
	next := bps * 3 / 4
	if next < floor {
		next = floor
	}
	if next >= bps {
		return bps
	}
	return next
}

// stepUp raises one third, but not above ceiling.
func stepUp(bps, ceiling int) int {
	if bps <= 0 || ceiling <= bps {
		return bps
	}
	next := bps * 4 / 3
	if next > ceiling || next <= bps {
		next = ceiling
	}
	if next <= bps {
		return bps
	}
	return next
}

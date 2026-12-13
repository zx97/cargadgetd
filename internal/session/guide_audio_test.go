package session

import (
	"encoding/binary"
	"io"
	"log"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/cargadgetd/cargadgetd/internal/aapb"
)

func int32p(v int32) *int32 { return &v }

func uint32p(v uint32) *uint32 { return &v }

// audioSinkService builds one media sink exactly as the unit advertises it:
// a channel id, a stream type (1 guidance, 3 media) and its PCM configs.
func audioSinkService(id int32, streamType int32, cfg audioCfg) *aapb.Service {
	return &aapb.Service{
		Id: int32p(id),
		MediaSink: &aapb.MediaSinkService{
			CodecType:       int32p(1),
			AudioStreamType: int32p(streamType),
			AudioConfigurations: []*aapb.AudioConfiguration{{
				SamplingRateHz: uint32p(uint32(cfg.Rate)),
				BitsPerSample:  uint32p(uint32(cfg.Bits)),
				ChannelCount:   uint32p(uint32(cfg.Chans)),
			}},
		},
	}
}

// sdrGuide replays the audio part of the VW MIB3 SDR: ch5 media 48k/2ch and
// ch6 guidance 48k/1ch.
func sdrGuide(t *testing.T) *MD {
	t.Helper()
	m := NewMD(nil, nil, log.New(io.Discard, "", 0))
	m.videoStreaming.Store(true)
	body, err := proto.Marshal(&aapb.ServiceDiscoveryResponse{Services: []*aapb.Service{
		audioSinkService(5, AudioTypeMedia, audioCfg{Rate: 48000, Bits: 16, Chans: 2}),
		audioSinkService(6, AudioTypeGuidance, audioCfg{Rate: 48000, Bits: 16, Chans: 1}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	m.parseSDR(body)
	if m.AudioCh != 5 {
		t.Fatalf("media channel %d, want 5", m.AudioCh)
	}
	if m.GuideChannel() != 6 {
		t.Fatalf("guidance channel %d, want 6", m.GuideChannel())
	}
	if m.audioChans != 2 || m.guideChans != 1 {
		t.Fatalf("chans media=%d guidance=%d, want 2 and 1", m.audioChans, m.guideChans)
	}
	return m
}

// sendAndCapture runs SendPCM against a stand-in writer: it takes the queued
// message off the audio queue and completes it, so the send does not wait for
// the real writer goroutine.
func sendAndCapture(t *testing.T, m *MD, ts uint64, pcm []byte) outMsg {
	t.Helper()
	errc := make(chan error, 1)
	go func() { errc <- m.SendPCM(ts, pcm) }()
	select {
	case msg := <-m.audioQ:
		if msg.done != nil {
			msg.done <- nil
		}
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
		return msg
	case <-time.After(2 * time.Second):
		t.Fatal("SendPCM queued nothing on the audio queue")
	}
	return outMsg{}
}

// An announcement must leave on the guidance channel, downmixed to the mono
// sink the unit advertised; music goes back to the media channel untouched.
func TestGuidanceChannelCarriesAnnouncements(t *testing.T) {
	m := sdrGuide(t)
	m.guideReady.Store(true)

	// Before the stream is started the sink is open but idle: PCM would reach a
	// unit that was never told to play it, so it stays on media.
	m.SetGuideAudio(true)
	stereo := make([]byte, 8) // two frames: L=1000 R=3000
	for i := 0; i < 2; i++ {
		binary.LittleEndian.PutUint16(stereo[4*i:], 1000)
		binary.LittleEndian.PutUint16(stereo[4*i+2:], 3000)
	}
	msg := sendAndCapture(t, m, 0, stereo)
	if msg.channel != 5 {
		t.Fatalf("PCM on channel %d before the guidance stream started", msg.channel)
	}
	m.guideStarted.Store(true)
	msg = sendAndCapture(t, m, 1, stereo)
	if msg.channel != 6 {
		t.Fatalf("announcement on channel %d, want the guidance channel 6", msg.channel)
	}
	pcm := msg.payload[10:] // MediaWithTimestamp: 2 bytes type + 8 bytes stamp
	if len(pcm) != 4 {
		t.Fatalf("downmixed pcm len %d, want 4 (two mono frames)", len(pcm))
	}
	for i := 0; i < 2; i++ {
		if got := int16(binary.LittleEndian.Uint16(pcm[2*i:])); got != 2000 {
			t.Fatalf("frame %d = %d, want the 2000 average of L and R", i, got)
		}
	}

	m.SetGuideAudio(false)
	msg = sendAndCapture(t, m, 2, stereo)
	if msg.channel != 5 || len(msg.payload[10:]) != len(stereo) {
		t.Fatalf("music channel %d len %d, want 5 and untouched stereo", msg.channel, len(msg.payload[10:]))
	}
}

// A unit without a guidance sink keeps every stream on its media channel.
func TestNoGuidanceSinkKeepsMediaChannel(t *testing.T) {
	m := NewMD(nil, nil, log.New(io.Discard, "", 0))
	m.videoStreaming.Store(true)
	body, err := proto.Marshal(&aapb.ServiceDiscoveryResponse{Services: []*aapb.Service{
		audioSinkService(4, AudioTypeMedia, audioCfg{Rate: 48000, Bits: 16, Chans: 2}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	m.parseSDR(body)
	if m.GuideChannel() != 0 {
		t.Fatalf("guidance channel %d on a unit that advertises none", m.GuideChannel())
	}
	m.SetGuideAudio(true) // must stay a silent no-op
	stereo := make([]byte, 8)
	msg := sendAndCapture(t, m, 1, stereo)
	if msg.channel != m.AudioCh || len(msg.payload[10:]) != len(stereo) {
		t.Fatalf("channel %d len %d, want media %d untransformed", msg.channel, len(msg.payload[10:]), m.AudioCh)
	}
}

// The setup response on the guidance channel is what releases OpenGuideAudio;
// it must not be swallowed by the side-channel logger.
func TestGuidanceSetupResponseReleasesOpen(t *testing.T) {
	m := sdrGuide(t)
	if kind, ok := m.sideKind(6); ok {
		t.Fatalf("guidance channel is still a side channel (%q)", kind)
	}
	wait := m.armWait(m.setupWait, 6)
	if err := m.handle(6, 0, []byte{0x80, 0x03, 0x08, 0x00}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wait:
	default:
		t.Fatal("guidance setup response did not release the wait")
	}
}

// A guidance ACK returns the shared USB PCM credit; two lost ACKs would
// otherwise stall every later chunk on both sinks.
func TestGuidanceAckReturnsCredit(t *testing.T) {
	m := sdrGuide(t)
	m.usbBulk = true
	m.audioInFlight.Store(1)
	if err := m.handle(6, 0, []byte{0x80, 0x04}); err != nil {
		t.Fatal(err)
	}
	if got := m.audioInFlight.Load(); got != 0 {
		t.Fatalf("in flight %d after the ACK, want 0", got)
	}
	select {
	case <-m.audioCredit:
	default:
		t.Fatal("ACK did not return a credit")
	}
}

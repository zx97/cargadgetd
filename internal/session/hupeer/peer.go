// Package hupeer implements a minimal HU (head unit) peer for tests.
package hupeer

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"sync"
	"sync/atomic"

	"google.golang.org/protobuf/proto"

	"github.com/cargadgetd/cargadgetd/internal/aapb"
	"github.com/cargadgetd/cargadgetd/internal/frame"
	"github.com/cargadgetd/cargadgetd/internal/session"
	aassl "github.com/cargadgetd/cargadgetd/internal/ssl"
)

func mustProto(m proto.Message) []byte {
	b, err := proto.Marshal(m)
	if err != nil {
		return nil
	}
	return b
}

// chanGuidance is the channel the test head unit advertises its navigation
// voice on, next to the media sink on ChanAudio.
const chanGuidance uint8 = 5

// Peer speaks the HU side of AA over an io.ReadWriter.
type Peer struct {
	rw  io.ReadWriter
	ssl *aassl.Session
	log *log.Logger

	videoFrames int
	audioFrames int
	touchesSent int
	// guideEvents records what arrived on the guidance channel, in order, so a
	// test can check the stream is set up before data and closed at the end.
	guideEvents []string
	// SkipVideoAck, when set, receives video but does not MediaAck (n-ACK stall).
	SkipVideoAck atomic.Bool

	mu    sync.Mutex
	sendQ chan peerOut
}

type peerOut struct {
	channel, flags uint8
	payload        []byte
	done           chan error
}

// Frames returns how many video and audio frames this peer has received.
// The counters are updated by the reader goroutine, so tests must read them
// through this accessor rather than the fields.
func (p *Peer) Frames() (video, audio int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.videoFrames, p.audioFrames
}

// GuideEvents returns the guidance channel's traffic in arrival order:
// "start", "data", "stop".
func (p *Peer) GuideEvents() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.guideEvents...)
}

// Touches returns how many touches this peer has sent.
func (p *Peer) Touches() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.touchesSent
}

func New(rw io.ReadWriter, ssl *aassl.Session, logger *log.Logger) *Peer {
	if logger == nil {
		logger = log.Default()
	}
	return &Peer{rw: rw, ssl: ssl, log: logger, sendQ: make(chan peerOut, 64)}
}

func (p *Peer) enqueue(channel, flags uint8, payload []byte) error {
	done := make(chan error, 1)
	p.sendQ <- peerOut{channel: channel, flags: flags, payload: append([]byte{}, payload...), done: done}
	return <-done
}

func (p *Peer) writer() {
	for msg := range p.sendQ {
		var err error
		if msg.flags&frame.FlagEncrypted != 0 {
			err = frame.WriteEncrypted(p.rw, msg.channel, msg.flags, msg.payload, p.ssl.Encrypt)
		} else {
			err = frame.Write(p.rw, frame.Frame{Channel: msg.channel, Flags: msg.flags, Payload: msg.payload})
		}
		if msg.done != nil {
			msg.done <- err
		}
	}
}

// Run performs HU handshake and serves until EOF.
func (p *Peer) Run() error {
	go p.writer()

	// Version request
	vr := frame.PutU16(nil, session.MsgVersionRequest)
	vr = frame.PutU16(vr, 1)
	vr = frame.PutU16(vr, 1)
	if err := p.enqueue(0, frame.FlagBulk, vr); err != nil {
		return err
	}

	sslDone := false
	var pending []byte
	var pendingFlags uint8
	var pendingCh uint8

	for {
		f, err := frame.Read(p.rw)
		if err != nil {
			return err
		}
		payload := f.Payload
		flags := f.Flags

		if flags&frame.FlagEncrypted != 0 {
			payload, err = p.ssl.Decrypt(payload)
			if err != nil {
				return fmt.Errorf("hu decrypt: %w", err)
			}
		}

		ft := flags & frame.FlagBulk
		switch {
		case ft == frame.FlagBulk:
			// complete
		case ft == frame.FlagFirst:
			pending = append([]byte{}, payload...)
			pendingFlags = flags
			pendingCh = f.Channel
			continue
		case ft == 0 && pending != nil:
			pending = append(pending, payload...)
			continue
		case ft == frame.FlagLast && pending != nil:
			payload = append(pending, payload...)
			flags = pendingFlags | frame.FlagLast
			f.Channel = pendingCh
			pending = nil
		}
		if len(payload) < 2 {
			continue
		}
		msgType := binary.BigEndian.Uint16(payload[:2])
		body := payload[2:]

		if f.Channel != 0 {
			if err := p.onChannel(f.Channel, msgType, body, payload); err != nil {
				return err
			}
			continue
		}

		switch msgType {
		case session.MsgVersionResponse:
			p.log.Printf("hu: version ok")
			out, done, err := p.ssl.FeedHandshake(nil)
			if err != nil {
				return err
			}
			if err := p.sendSSL(out); err != nil {
				return err
			}
			sslDone = done

		case session.MsgSslHandshake:
			out, done, err := p.ssl.FeedHandshake(body)
			if err != nil {
				return err
			}
			if err := p.sendSSL(out); err != nil {
				return err
			}
			if done && !sslDone {
				sslDone = true
				p.log.Printf("hu: ssl complete")
				status := int32(0)
				ac := frame.PutU16(nil, session.MsgAuthComplete)
				ac = append(ac, mustProto(&aapb.AuthComplete{Status: &status})...)
				if err := p.enqueue(0, frame.FlagBulk, ac); err != nil {
					return err
				}
			}

		case session.MsgServiceDiscoveryRequest:
			p.log.Printf("hu: SDR request")
			sdr := buildTestSDR()
			msg := frame.PutU16(nil, session.MsgServiceDiscoveryResponse)
			msg = append(msg, sdr...)
			if err := p.enqueue(0, frame.FlagBulk|frame.FlagEncrypted, msg); err != nil {
				return err
			}

		case session.MsgPingResponse:
			// ignore

		case session.MsgAudioFocusRequest:
			p.log.Printf("hu: audio focus request body=%x", body)
			gain := int32(1)
			resp := frame.PutU16(nil, session.MsgAudioFocusResponse)
			resp = append(resp, mustProto(&aapb.AudioFocusNotification{FocusState: &gain})...)
			if err := p.enqueue(0, frame.FlagBulk|frame.FlagEncrypted, resp); err != nil {
				return err
			}

		default:
			p.log.Printf("hu: unhandled ctrl 0x%04x len=%d - fixture ignores", msgType, len(body))
		}
	}
}

func (p *Peer) sendSSL(out []byte) error {
	if len(out) == 0 {
		return nil
	}
	msg := frame.PutU16(nil, session.MsgSslHandshake)
	msg = append(msg, out...)
	return p.enqueue(0, frame.FlagBulk, msg)
}

func (p *Peer) onChannel(ch uint8, msgType uint16, body, full []byte) error {
	switch msgType {
	case session.MsgChannelOpenRequest:
		status := int32(0)
		resp := frame.PutU16(nil, session.MsgChannelOpenResponse)
		resp = append(resp, mustProto(&aapb.ChannelOpenResponse{Status: &status})...)
		return p.enqueue(ch, frame.FlagBulk|frame.FlagEncrypted|frame.FlagSpecific, resp)

	case session.MediaSetupRequest:
		status := int32(0)
		resp := frame.PutU16(nil, session.MediaSetupResponse)
		resp = append(resp, mustProto(&aapb.MediaSetupResponse{Status: &status})...)
		// Media setup/focus/data: no Specific (matches AACS / DHU).
		if err := p.enqueue(ch, frame.FlagBulk|frame.FlagEncrypted, resp); err != nil {
			return err
		}
		if ch == session.ChanVideo {
			projected := int32(1)
			vf := frame.PutU16(nil, session.VideoFocusInd)
			vf = append(vf, mustProto(&aapb.VideoFocusIndication{Mode: &projected})...)
			return p.enqueue(ch, frame.FlagBulk|frame.FlagEncrypted, vf)
		}
		return nil

	case session.MediaIndication, session.MediaWithTimestamp:
		p.mu.Lock()
		if ch == session.ChanVideo {
			p.videoFrames++
		} else if ch == session.ChanAudio {
			p.audioFrames++
		} else if ch == chanGuidance {
			p.guideEvents = append(p.guideEvents, "data")
		}
		p.mu.Unlock()
		if ch == session.ChanVideo && p.SkipVideoAck.Load() {
			return nil
		}
		return p.SendMediaAck(ch)

	case session.InputHandshakeRequest:
		// 0x8002 is channel-specific: input handshake on the touch channel,
		// MEDIA_STOP on a media sink.
		if ch == chanGuidance {
			p.mu.Lock()
			p.guideEvents = append(p.guideEvents, "stop")
			p.mu.Unlock()
			return nil
		}
		resp := frame.PutU16(nil, session.InputHandshakeResponse)
		return p.enqueue(ch, frame.FlagBulk|frame.FlagEncrypted, resp)

	case session.MediaStartInd:
		if ch == chanGuidance {
			p.mu.Lock()
			p.guideEvents = append(p.guideEvents, "start")
			p.mu.Unlock()
		}
		return nil

	}
	return nil
}

// SendMediaAck sends a MediaAck on ch (session=0). Used to release an n-ACK stall.
func (p *Peer) SendMediaAck(ch uint8) error {
	sessionID := int32(0)
	ack := frame.PutU16(nil, session.MediaAck)
	ack = append(ack, mustProto(&aapb.MediaAckNotification{SessionId: &sessionID})...)
	return p.enqueue(ch, frame.FlagBulk|frame.FlagEncrypted, ack)
}

// SendTouch injects a Press touch toward the MD.
func (p *Peer) SendTouch(x, y uint32) error {
	action := int32(0)
	pointer := uint32(0)
	msg := frame.PutU16(nil, session.InputEvent)
	msg = append(msg, mustProto(&aapb.InputReport{
		TouchscreenEvent: &aapb.TouchEvent{
			Pointers: []*aapb.TouchPointer{{X: proto.Uint32(x), Y: proto.Uint32(y), PointerId: &pointer}},
			Action:   &action,
		},
	})...)
	p.mu.Lock()
	p.touchesSent++
	p.mu.Unlock()
	return p.enqueue(session.ChanInput, frame.FlagBulk|frame.FlagEncrypted|frame.FlagSpecific, msg)
}

func encodeKV(field int, val []byte) []byte {
	tag := byte(field<<3 | 2)
	return append([]byte{tag, byte(len(val))}, val...)
}

// buildTestSDR returns a hand-built ServiceDiscoveryResponse protobuf advertising
// sensor(1), video(2), input(3), audio(4).
func buildTestSDR() []byte {
	// We'll build channels as length-delimited field 1 messages.
	var out []byte
	out = append(out, channelMsg(session.ChanSensor, sensorChannel())...)
	out = append(out, channelMsg(session.ChanVideo, videoChannel())...)
	out = append(out, channelMsg(session.ChanInput, inputChannel())...)
	out = append(out, channelMsg(session.ChanAudio, audioChannel())...)
	out = append(out, channelMsg(chanGuidance, guidanceChannel())...)
	return out
}

// guidanceChannel advertises a 48 kHz mono navigation voice sink.
func guidanceChannel() []byte {
	ac := []byte{0x08, 0x80, 0xbb, 0x01, 0x10, 16, 0x18, 1} // 48000, 16bit, mono
	mc := []byte{0x08, 1, 0x10, 1}                          // Audio + Guidance (1)
	mc = append(mc, encodeKV(3, ac)...)
	return encodeKV(3, mc)
}

func channelMsg(id uint8, specific []byte) []byte {
	var body []byte
	body = append(body, 0x08, id) // channel_id varint
	body = append(body, specific...)
	return encodeKV(1, body)
}

func sensorChannel() []byte {
	// sensor_channel field 2: sensors repeated int32 - driving status = 10
	inner := []byte{0x08, 10}
	return encodeKV(2, inner)
}

func videoChannel() []byte {
	// media_channel field 3: media_type=Video(3), video_configs
	vc := []byte{}
	vc = append(vc, 0x08, 1)       // resolution R480p
	vc = append(vc, 0x10, 1)       // fps 30
	vc = append(vc, 0x18, 0)       // margin_width
	vc = append(vc, 0x20, 0)       // margin_height
	vc = append(vc, 0x28, 0x90, 1) // dpi 144
	mc := []byte{0x08, 3}          // media_type Video
	mc = append(mc, encodeKV(4, vc)...)
	return encodeKV(3, mc)
}

func inputChannel() []byte {
	tc := []byte{0x08, 0xa0, 0x06, 0x10, 0xe0, 0x03} // width=800 height=480 varints
	ic := encodeKV(2, tc)                            // screen_config
	return encodeKV(4, ic)
}

func audioChannel() []byte {
	ac := []byte{0x08, 0x80, 0xbb, 0x01, 0x10, 16, 0x18, 2} // 48000, 16bit, stereo approx
	mc := []byte{0x08, 1, 0x10, 3}                          // Audio + Media (3)
	mc = append(mc, encodeKV(3, ac)...)
	return encodeKV(3, mc)
}

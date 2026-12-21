package main

import (
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cargadgetd/cargadgetd/internal/aaextract"
	"github.com/cargadgetd/cargadgetd/internal/cfg"
	"github.com/cargadgetd/cargadgetd/internal/control"
	"github.com/cargadgetd/cargadgetd/internal/ffs"
	"github.com/cargadgetd/cargadgetd/internal/handsfree"
	"github.com/cargadgetd/cargadgetd/internal/livevid"
	"github.com/cargadgetd/cargadgetd/internal/loopback"
	"github.com/cargadgetd/cargadgetd/internal/session"
	"github.com/cargadgetd/cargadgetd/internal/shell"
	aassl "github.com/cargadgetd/cargadgetd/internal/ssl"
	"github.com/cargadgetd/cargadgetd/internal/usbcable"
	"github.com/cargadgetd/cargadgetd/internal/usbgadget"
)

// Set by release builds via -ldflags.
var (
	version = "dev"
	commit  = "unknown"
)

func main() {
	// Before anything spawns a child: keep signals that can land on C threads
	// away from the Go runtime's trampoline (it crashes there, see
	// sigcgo_linux.go).
	quietHostSignals()
	if err := cfg.Load(""); err != nil {
		log.Fatalf("config: %v", err)
	}
	conf0 := cfg.Get()
	listen := effectiveListen(conf0.Daemon.Listen, conf0.Daemon.Transport)
	controlAddr := conf0.Daemon.Control
	certDir := conf0.Daemon.Certs
	log.Printf("cargadgetd %s (%s) config=%s transport=%s listen=%s", version, commit, cfg.LoadedFrom(), conf0.Daemon.Transport, listen)

	mat, err := aaextract.Open(certDir)
	if err != nil {
		log.Fatalf("certs: %v", err)
	}
	log.Printf("using MD certs from %s (%d + %d bytes) expires_in=%ds",
		mat.Path, len(mat.Cert), len(mat.Key), mat.ExpiresIn)

	ctl := control.New()
	var mdMu = struct {
		md *session.MD
	}{}

	ctl.Handle("status", func(req control.Request) control.Response {
		ok := mdMu.md != nil
		b, _ := json.Marshal(map[string]any{
			"session":    ok,
			"certs":      mat.Path,
			"expires_in": mat.ExpiresIn,
		})
		return control.Response{OK: true, Data: b}
	})
	ctl.Handle("open_av", func(req control.Request) control.Response {
		if mdMu.md == nil {
			return control.Response{OK: false, Error: "no session"}
		}
		if err := mdMu.md.OpenVideo(); err != nil {
			return control.Response{OK: false, Error: err.Error()}
		}
		if err := mdMu.md.OpenAudio(); err != nil {
			return control.Response{OK: false, Error: err.Error()}
		}
		if err := mdMu.md.OpenInput(); err != nil {
			return control.Response{OK: false, Error: err.Error()}
		}
		if mdMu.md.SensorCh != 0 {
			if err := mdMu.md.OpenSensor(); err != nil {
				return control.Response{OK: false, Error: err.Error()}
			}
		}
		mdMu.md.OpenSide()
		return control.Response{OK: true}
	})

	cn, ca := parseAddr(controlAddr)
	if err := ctl.Listen(cn, ca); err != nil {
		log.Fatalf("control: %v", err)
	}
	log.Printf("control on %s %s", cn, ca)
	shell.SetCallAudioHandler(session.LiveCallAudio)
	shell.SetCarAudioOK(session.LiveCarAudioOK)

	serve := func(rw io.ReadWriteCloser, peer string) bool {
		defer rw.Close()
		if c, ok := rw.(net.Conn); ok {
			armProjectionTCP(c)
			rw = session.WrapWifi(c)
		}
		log.Printf("HU connected from %s", peer)
		if strings.HasPrefix(listen, "ffs://") {
			on, src, raw := usbcable.Probe()
			log.Printf("handshake: vbus_online=%v src=%s raw=%q", on, src, raw)
		}
		ssl, err := aassl.NewServerPEM(mat.Cert, mat.Key)
		if err != nil {
			log.Printf("ssl: %v", err)
			return false
		}
		defer ssl.Close()
		md := session.NewMD(rw, ssl, log.Default())
		md.SetUSBBulk(strings.HasPrefix(listen, "ffs://"))
		md.UseHandsfree(handsfree.NewBlueZ())
		session.SetLive(md)
		mdMu.md = md
		defer func() {
			session.SetLive(nil)
			if mdMu.md == md {
				mdMu.md = nil
			}
		}()
		markSession(true)
		defer markSession(false)
		runSession(md, strings.HasPrefix(listen, "ffs://"))
		select {
		case <-md.WaitReady():
			return true
		default:
			return false
		}
	}

	if conf0.Daemon.Transport == cfg.TransportWPP {
		runWPP(func(rw io.ReadWriteCloser, peer string) {
			serve(rw, peer)
		})
		return
	}

	if strings.HasPrefix(listen, "ffs://") {
		dir := strings.TrimPrefix(listen, "ffs://")
		if dir == "" {
			dir = "/dev/usb-ffs/aa"
		}
		log.Printf("MD listening on FunctionFS %s (ep1 write / ep2 read)", dir)
		unplug := make(chan struct{})
		go func() {
			usbcable.WaitDisconnect(nil)
			close(unplug)
		}()
		exitUnplug := func() {
			_, src, raw := usbcable.Probe()
			log.Printf("USB cable disconnected - exiting (src=%s raw=%q)", src, raw)
			stopGadgetAgent()
		}
		// Sessions die on bus events (DISABLE/SUSPEND) or HU exit. Reopen the
		// bulk endpoints while VBUS is still present. Cable unplug exits the
		// process so gadgetctl can restore usb-moded for the next prompt.
		for {
			select {
			case <-unplug:
				exitUnplug()
				return
			default:
			}
			eps, err := ffs.OpenAccessory(dir)
			if err != nil {
				log.Printf("ffs open: %v", err)
				select {
				case <-unplug:
					exitUnplug()
					return
				case <-time.After(2 * time.Second):
				}
				continue
			}
			stop := make(chan struct{})
			go func() {
				select {
				case ferr := <-eps.Fatal():
					log.Printf("ffs fatal: %v - closing endpoints", ferr)
					_ = eps.Close()
				case <-unplug:
					_ = eps.Close()
				case <-stop:
				}
			}()
			serve(eps, "usb-ffs:"+dir)
			close(stop)
			wasActive := eps.Active()
			_ = eps.Close()
			on, src, raw := usbcable.Probe()
			log.Printf("session done: hu_bytes=%v vbus_online=%v src=%s raw=%q", wasActive, on, src, raw)
			select {
			case <-unplug:
				exitUnplug()
				return
			default:
			}
			// A single VBUS=0 sample is not unplug - AOA mode-switch and
			// Subaru leaving AA (HU home) both dip online while the cable
			// is still in. Exiting here tore the gadget down so the next
			// Android Auto tap did nothing. WaitDisconnect's 3s debounce
			// is the unplug signal (the <-unplug case above).
			if !on {
				log.Printf("VBUS off after session (hu_bytes=%v) - not unplug yet, reopening (src=%s raw=%q)", wasActive, src, raw)
			}
			// The host does not drop VBUS when Desktop Head Unit exits, so
			// WaitDisconnect never fires and 18d1:2d00 stays enumerated.
			// A session that already spoke to the HU is over: restore the
			// ask gadget and let cargadgetd-aoa wait for the next START.
			// Reopening FunctionFS on the same accessory left DHU pinging
			// a dead TLS session.
			if wasActive {
				log.Printf("session ended after HU traffic - restoring USB gadget (src=%s raw=%q)", src, raw)
				stopGadgetAgent()
				return
			}
			log.Printf("session ended - reopening FunctionFS for next HU connect")
			time.Sleep(time.Second)
		}
	}

	network, addr := parseAddr(listen)
	ln, err := net.Listen(network, addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("MD listening on %s %s", network, addr)

	wireless := conf0.Daemon.Transport == cfg.TransportWireless
	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Printf("accept: %v", err)
			continue
		}
		if !wireless {
			go serve(conn, conn.RemoteAddr().String())
			continue
		}
		discovered := serve(conn, conn.RemoteAddr().String())
		if exitAfterSession(conf0.Daemon.Transport, discovered) {
			log.Printf("wireless session ended - exiting")
			return
		}
		log.Printf("wireless handshake ended before session - waiting")
	}
}

// pluginSearchDirs is where apps are loaded from: the user's own directory
// first, then the system one. A libcargadgetd_app_<id>.so dropped there needs
// no root to install, and shadows a system plugin with the same file name so a
// test build can replace a shipped app.
func pluginSearchDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return []string{shell.PluginDir}
	}
	return []string{
		filepath.Join(home, ".local", "share", "cargadgetd", "plugins"),
		shell.PluginDir,
	}
}

func runSession(md *session.MD, usbPace bool) {
	errCh := make(chan error, 1)
	go func() { errCh <- md.Run() }()

	// Stay on this read until the host speaks or the endpoint errors.
	// Recycling the session on a timer closed ep1 while the FunctionFS
	// read was still blocked, so the version request landed on a dead
	// write ("file already closed") and the head unit never got a UI.
	select {
	case <-md.WaitReady():
		vw, vh := md.VideoSize()
		ox, oy, cw, ch := md.VideoPad()
		inW, inH := md.TouchSize()
		log.Printf("session ready (SDR received) video=%d audio=%d input=%d sensor=%d size=%dx%d ui=%dx%d pad=%d,%d touch=%dx%d",
			md.VideoCh, md.AudioCh, md.InputCh, md.SensorCh, vw, vh, cw, ch, ox, oy, inW, inH)
		if err := md.OpenVideo(); err != nil {
			log.Printf("open video: %v", err)
		}
		if err := md.OpenInput(); err != nil {
			log.Printf("open input: %v", err)
		}
		if md.SensorCh != 0 {
			if err := md.OpenSensor(); err != nil {
				log.Printf("open sensor: %v", err)
			}
		}
		md.OpenSide()
		select {
		case <-md.WaitVideoStarted():
			log.Printf("video started")
		case <-time.After(8 * time.Second):
			log.Printf("video start timeout - allowing video stream without focus")
			md.AllowVideo()
		case err := <-errCh:
			log.Printf("session ended before video start: %v", err)
			return
		}
		conf := cfg.Get()
		wantAudio := conf.Audio.Enabled
		if !wantAudio {
			log.Printf("audio disabled (audio.enabled=false)")
		}

		framePeriod := shell.DefaultFramePeriod
		if ms := conf.Video.FrameMs; ms > 0 {
			if d := time.Duration(ms) * time.Millisecond; d >= shell.MinFramePeriod {
				framePeriod = d
			}
		}
		sampleRate, pcmChannels, audioCfgIdx := md.AudioFormat()
		pcmChunkMs := 40
		if !usbPace {
			pcmChunkMs = int(framePeriod / time.Millisecond)
			if pcmChunkMs < 20 {
				pcmChunkMs = 20
			}
		}
		tickSet := conf.Audio.TickMs > 0
		if tickSet {
			pcmChunkMs = conf.Audio.TickMs
			if pcmChunkMs < 10 {
				pcmChunkMs = 10
			}
		}
		if n := conf.Audio.Channels; n == 1 || n == 2 {
			pcmChannels = n
		}
		// USB: 2048 stereo frames @ 48kHz ≈ 42.67ms (Pixel Bi≈8235) unless audio.tick_ms set.
		chunkSamples := sampleRate * pcmChunkMs / 1000
		audioTick := time.Duration(pcmChunkMs) * time.Millisecond
		if usbPace && !tickSet {
			chunkSamples = 2048
			audioTick = time.Second * time.Duration(chunkSamples) / time.Duration(sampleRate)
			pcmChunkMs = int(audioTick / time.Millisecond)
			if pcmChunkMs < 1 {
				pcmChunkMs = 1
			}
		}

		ui := shell.New(cw, ch, sampleRate, pcmChannels)
		ui.SetFramePeriod(framePeriod)
		ui.SetDropFrames(conf.Shell.DropFrames)
		ui.SetBoot("starting")
		defer ui.Close()
		// Restore Pulse before plugin stop. A fault in a plugin's stop
		// must not leave the phone player on sink.null.
		phone := loopback.Start(ui.Mixer().PlayBlocking)
		defer phone.Stop()
		defer ui.Mixer().Unblock()

		pcm := newPCMOut(md, ui, usbPace, wantAudio, audioTick, pcmChannels, sampleRate, make([]int16, chunkSamples*pcmChannels))
		defer pcm.close()
		pcm.arm()
		if wantAudio {
			urbBytes := chunkSamples * 2 * pcmChannels
			if usbPace {
				log.Printf("audio mix: %s ch=%d %dHz %dch config_index=%d, tick=%v (%d samples, ~%dB PCM/URB); open after first video frame",
					md.AudioKind(), md.AudioCh, sampleRate, pcmChannels, audioCfgIdx, audioTick.Round(time.Microsecond), chunkSamples, urbBytes)
			} else {
				log.Printf("audio mix: %dHz %dch, 1×%dms after each video (~%dB PCM/URB); open after first video frame",
					sampleRate, pcmChannels, pcmChunkMs, urbBytes)
			}
		}
		fps := int(time.Second / framePeriod)
		if fps < 1 {
			fps = 10
		}

		content := image.NewRGBA(image.Rect(0, 0, cw, ch))
		letterbox := color.RGBA{A: 0xff}
		paint := func(dst *image.RGBA, now time.Time) {
			ui.Draw(content, now)
			if ox == 0 && oy == 0 && cw == vw && ch == vh {
				draw.Draw(dst, dst.Bounds(), content, image.Point{}, draw.Src)
				return
			}
			draw.Draw(dst, dst.Bounds(), &image.Uniform{C: letterbox}, image.Point{}, draw.Src)
			draw.Draw(dst, image.Rect(ox, oy, ox+cw, oy+ch), content, image.Point{}, draw.Src)
		}
		// JP2026 Codec2 create segfaults if a plugin dlopen is still in progress.
		// Open the encoder before any shell or app .so, and keep sending the boot
		// line while those libraries load.
		var videoDone chan struct{}
		if !conf.Video.Live {
			log.Printf("live video disabled (video.live=false)")
		} else {
			live, err := livevid.New(livevid.Options{Width: vw, Height: vh, FPS: fps, Bitrate: 400, Paint: paint, Encoder: conf.Video.Encoder, FrameBytes: conf.Video.FrameBytes})
			if err != nil {
				log.Printf("livevid: %v", err)
				return
			}
			defer live.Close()
			log.Printf("live video: %dx%d ui=%dx%d pad=%d,%d @ %dfps encoder=%s cbr=%d (encode every frame)", vw, vh, cw, ch, ox, oy, fps, live.EncoderName(), live.Bitrate())
			videoDone = make(chan struct{})
			go func() {
				defer close(videoDone)
				runVideoLoop(md, live, pcm, usbPace, framePeriod, errCh)
			}()
			defer func() { <-videoDone }()
		}

		if !sessionOver(md) {
			ui.SetBoot("loading shell")
			if err := ui.OpenShell(shell.PluginDir, conf.Shell.ID); err != nil {
				log.Printf("shell: %v", err)
			}
			pluginDirs := pluginSearchDirs()
			if ids := shell.Load(ui, pluginDirs); len(ids) > 0 {
				log.Printf("shell: loading %s", strings.Join(ids, ", "))
			} else {
				log.Printf("shell: no libcargadgetd_app_<id>.so in %v", pluginDirs)
			}
			ui.StartApps()
			ui.StartGPS(conf.GPS.Backend)
			ui.WatchNotifications()
			publishNowPlaying(md, ui)
			go func() {
				var touchN uint64
				for ev := range md.Events {
					if ev.Type == "huinput" {
						name := string(ev.Payload)
						log.Printf("huinput %s pressed=1 cluster", name)
						ui.HuInput(name, 1)
						ui.HuInput(name, 0)
						continue
					}
					if ev.Type != "touch" {
						continue
					}
					if ev.Channel == md.InputCh {
						t, ok := session.ParseTouch(ev.Payload)
						if ok {
							act, ok := shell.MapTouch(t.Action)
							if !ok {
								touchN++
								if touchN <= 8 {
									log.Printf("touch unmapped action=%d xy=%d,%d body=%x", t.Action, t.X, t.Y, ev.Payload)
								}
							} else {
								x, y := session.MapTouch(int(t.X), int(t.Y), ox, oy, cw, ch, vw, vh, inW, inH)
								touchN++
								if touchN <= 8 || touchN%50 == 0 {
									log.Printf("touch #%d aa=%d,%d action=%d → ui=%d,%d act=%d (in=%dx%d codec=%dx%d)",
										touchN, t.X, t.Y, t.Action, x, y, act, inW, inH, vw, vh)
								}
								ui.Touch(uint32(x), uint32(y), act)
							}
						}
					}
					for _, b := range session.ParseButtons(ev.Payload) {
						name, ok := session.HuInputName(b.ScanCode)
						if !ok {
							continue
						}
						pressed := 0
						if b.Pressed {
							pressed = 1
						}
						log.Printf("huinput %s pressed=%d scan=%d", name, pressed, b.ScanCode)
						ui.HuInput(name, pressed)
					}
					for _, k := range session.ParseKnobs(ev.Payload) {
						name, ok := session.KnobEvent(k.Code, k.Delta)
						if !ok {
							continue
						}
						log.Printf("huinput %s pressed=1 scan=%d delta=%d", name, k.Code, k.Delta)
						ui.HuInput(name, 1)
					}
				}
			}()
			waitBoot(ui, md.Done())
		}
		ui.ClearBoot()
		if videoDone == nil {
			log.Printf("session: %v", <-errCh)
		}
	case err := <-errCh:
		log.Printf("session ended early (handshake/SDR): %v", err)
		return
	}
}

// sessionMarker is written while a projection is served. The autostart watcher
// reads it before stopping the daemon: a Bluetooth link that drops mid-session
// must not take a session running over Wi-Fi down with it.
func sessionMarker() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "cargadgetd-session")
}

// markSession writes or removes the marker. Best effort: a missing marker only
// makes the watcher wait for the session to end on its own.
func markSession(on bool) {
	p := sessionMarker()
	if p == "" {
		return
	}
	if !on {
		_ = os.Remove(p)
		return
	}
	_ = os.WriteFile(p, []byte("1\n"), 0o644)
}

func sessionOver(md *session.MD) bool {
	select {
	case <-md.Done():
		return true
	default:
		return false
	}
}

// waitBoot blocks until app dlopen and shell_init have finished, or the session ends.
func waitBoot(ui *shell.Shell, stop <-chan struct{}) {
	loadDone := make(chan struct{})
	go func() {
		if !ui.WaitLoad(2 * time.Minute) {
			log.Printf("shell: plugin load timed out")
		} else if ids := ui.AppIDs(); len(ids) > 0 {
			log.Printf("shell apps ready: %s", strings.Join(ids, ", "))
		}
		close(loadDone)
	}()
	shellDone := make(chan struct{})
	go func() {
		ui.WaitShell(2 * time.Minute)
		close(shellDone)
	}()
	select {
	case <-stop:
		return
	case <-loadDone:
	}
	select {
	case <-stop:
		return
	case <-shellDone:
	}
}

// bounceUDC detaches and reattaches the gadget from the USB controller so
// the host sees a genuine disconnect. Without it the HU never learns the AA
// session died (FunctionFS reopen is invisible on the bus) and keeps pinging
// the dead TLS session while every fresh accept chokes on those pings.
// gadgetctl chowns <gadget>/UDC to us at setup.
func bounceUDC() {
	udcPath := usbgadget.UDCPath(cfg.Get().Gadget.Path)
	cur, err := os.ReadFile(udcPath)
	if err != nil {
		log.Printf("udc bounce skipped: %v", err)
		return
	}
	name := strings.TrimSpace(string(cur))
	if name == "" {
		// Already unbound (e.g. cable pulled) - rebind to the first UDC.
		ents, _ := os.ReadDir("/sys/class/udc")
		if len(ents) == 0 {
			log.Printf("udc bounce skipped: gadget unbound and no UDC present")
			return
		}
		name = ents[0].Name()
	} else {
		if err := os.WriteFile(udcPath, []byte("\n"), 0644); err != nil {
			log.Printf("udc unbind failed: %v", err)
			return
		}
		time.Sleep(500 * time.Millisecond) // let the host register the disconnect
	}
	if err := os.WriteFile(udcPath, []byte(name+"\n"), 0644); err != nil {
		log.Printf("udc rebind failed: %v", err)
		return
	}
	log.Printf("udc bounced (%s) - host will re-enumerate", name)
}

func stopGadgetAgent() {
	bin := cfg.Get().Gadget.Bin
	cmd := exec.Command(bin, "-stop")
	out, err := cmd.CombinedOutput()
	if err != nil {
		log.Printf("gadget -stop: %v (%s)", err, bytesTrim(out))
		return
	}
	if len(out) > 0 {
		log.Printf("gadget -stop: %s", bytesTrim(out))
	}
}

func bytesTrim(b []byte) string {
	return strings.TrimSpace(string(b))
}

// exitAfterSession reports that a wireless projection which reached service
// discovery is finished, so the process should leave the way USB does after
// head-unit traffic. A handshake that never discovered services keeps listening.
func exitAfterSession(transport string, discovered bool) bool {
	return transport == cfg.TransportWireless && discovered
}

// effectiveListen is daemon.listen, with two adjustments. Wireless and wpp
// cannot use FunctionFS, so an ffs:// value becomes the TCP default. USB
// used to be forced onto FunctionFS by a -listen flag while the compiled
// default stayed tcp://127.0.0.1:5277, so that exact value still means
// ffs:///dev/usb-ffs/aa when the transport is usb.
func effectiveListen(configured, transport string) string {
	configured = strings.TrimSpace(configured)
	wireless := transport == cfg.TransportWireless || transport == cfg.TransportWPP
	if wireless {
		if configured == "" || strings.HasPrefix(configured, "ffs://") {
			return "tcp://127.0.0.1:5277"
		}
		return configured
	}
	if configured == "" || configured == "tcp://127.0.0.1:5277" {
		return "ffs:///dev/usb-ffs/aa"
	}
	return configured
}

func parseAddr(s string) (network, addr string) {
	if len(s) > 7 && s[:7] == "unix://" {
		return "unix", s[7:]
	}
	if len(s) > 6 && s[:6] == "tcp://" {
		return "tcp", s[6:]
	}
	if filepath.IsAbs(s) || s[0] == '.' {
		_ = os.Remove(s)
		return "unix", s
	}
	return "tcp", s
}

func pcmLeftHz(pcm []int16, ch, rate int) (hz float64, peak, zc int) {
	if ch < 1 || len(pcm) < ch*2 {
		return 0, 0, 0
	}
	frames := len(pcm) / ch
	prev := pcm[0]
	for i := 0; i < frames; i++ {
		cur := pcm[i*ch]
		a := int(cur)
		if a < 0 {
			a = -a
		}
		if a > peak {
			peak = a
		}
		if (prev < 0 && cur >= 0) || (prev >= 0 && cur < 0) {
			zc++
		}
		prev = cur
	}
	hz = float64(zc) / 2 * float64(rate) / float64(frames)
	return
}

type pcmDumper struct {
	mu      sync.Mutex
	f       *os.File
	left    int
	n       int
	started bool
	tag     string
}

func newPCMDumper(tag string) *pcmDumper {
	p := strings.TrimSpace(cfg.Get().USB.PCMDump)
	if p == "" {
		return nil
	}
	// Debug build only: named after the session start so two sessions do not
	// overwrite each other, and twenty minutes of stereo 48 kHz so one test fits.
	name := p + "-" + tag + "-" + time.Now().Format("20060102-150405") + ".s16le"
	f, err := os.Create(name)
	if err != nil {
		log.Printf("pcm dump %s: %v", tag, err)
		return nil
	}
	log.Printf("pcm dump %s -> %s", tag, f.Name())
	return &pcmDumper{f: f, left: 48000 * 2 * 2 * 1200, tag: tag}
}

func (d *pcmDumper) write(pcm []int16, ch, rate int) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.f == nil {
		return
	}
	hz, peak, zc := pcmLeftHz(pcm, ch, rate)
	d.n++
	if d.n <= 3 || d.n%25 == 0 {
		log.Printf("pcm dump %s n=%d L~%.0fHz zc=%d peak=%d", d.tag, d.n, hz, zc, peak)
	}
	if !d.started {
		if peak < 50 {
			return
		}
		d.started = true
	}
	b := shell.PCM16LE(pcm)
	if len(b) > d.left {
		b = b[:d.left]
	}
	n, _ := d.f.Write(b)
	d.left -= n
	if d.left <= 0 {
		log.Printf("pcm dump %s done", d.tag)
		_ = d.f.Close()
		d.f = nil
	}
}

func (d *pcmDumper) close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.f != nil {
		_ = d.f.Close()
		d.f = nil
	}
}

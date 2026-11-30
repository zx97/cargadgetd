package session_test

import (
	"io"
	"log"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/cargadgetd/cargadgetd/internal/session"
	"github.com/cargadgetd/cargadgetd/internal/session/hupeer"
	aassl "github.com/cargadgetd/cargadgetd/internal/ssl"
	"github.com/cargadgetd/cargadgetd/internal/testpem"
)

// A guidance announcement must take its own focus and give it back, or the head
// unit keeps its volume knob on the navigation stream (measured on a VW MIB3).
func TestGuidanceFocusIsTakenAndReturned(t *testing.T) {
	dir := testpem.Dir(t)
	mdSSL, err := aassl.NewServer(filepath.Join(dir, "android_auto.crt"), filepath.Join(dir, "android_auto.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer mdSSL.Close()
	huSSL, err := aassl.NewClient(filepath.Join(dir, "headunit.crt"), filepath.Join(dir, "headunit.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer huSSL.Close()

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	md := session.NewMD(a, mdSSL, log.New(io.Discard, "", 0))
	hu := hupeer.New(b, huSSL, log.New(io.Discard, "", 0))
	errMD := make(chan error, 1)
	go func() { errMD <- md.Run() }()
	go func() { _ = hu.Run() }()

	select {
	case <-md.WaitReady():
	case err := <-errMD:
		t.Fatalf("handshake: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for SDR")
	}

	if err := md.RequestGuidanceFocus(); err != nil {
		t.Fatalf("guidance focus: %v", err)
	}
	waitFocus(t, hu, session.AudioFocusReqGainTransientGuidance)

	if err := md.RestoreMediaFocus(); err != nil {
		t.Fatalf("media focus: %v", err)
	}
	waitFocus(t, hu, session.AudioFocusReqGainMediaOnly)
}

func waitFocus(t *testing.T, hu *hupeer.Peer, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if typ, _ := hu.FocusRequest(); typ == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	typ, n := hu.FocusRequest()
	t.Fatalf("last focus request type=%d (n=%d), want %d", typ, n, want)
}

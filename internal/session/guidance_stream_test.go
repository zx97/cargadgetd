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

// The guidance stream is opened and driven next to the media sink; it must be
// STARTed before its data, and STOPped when the announcement ends, or the unit
// has no way to know the prompt is over and may keep its own source ducked.
func TestGuidanceStreamStartDataStop(t *testing.T) {
	dir := testpem.Dir(t)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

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

	md := session.NewMD(a, mdSSL, log.New(io.Discard, "", 0))
	hu := hupeer.New(b, huSSL, log.New(io.Discard, "", 0))
	errMD := make(chan error, 1)
	go func() { errMD <- md.Run() }()
	go func() { _ = hu.Run() }()

	select {
	case <-md.WaitReady():
	case err := <-errMD:
		t.Fatalf("md failed before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for SDR")
	}

	if err := md.OpenAudio(); err != nil {
		t.Fatal(err)
	}
	if got := md.GuideChannel(); got != 5 {
		t.Fatalf("guidance channel %d, want 5", got)
	}
	if err := md.OpenGuideAudio(); err != nil {
		t.Fatal(err)
	}
	md.SetGuideAudio(true)

	// Data before START would reach a sink the unit was never told to play.
	if err := md.SendPCM(1, make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	if err := md.StartGuideAudio(); err != nil {
		t.Fatal(err)
	}
	if err := md.StartGuideAudio(); err != nil { // idempotent
		t.Fatal(err)
	}
	if err := md.SendPCM(2, make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	md.StopGuideAudio()

	deadline := time.After(5 * time.Second)
	for {
		ev := hu.GuideEvents()
		if len(ev) >= 3 {
			if ev[0] != "start" || ev[1] != "data" || ev[len(ev)-1] != "stop" {
				t.Fatalf("guidance traffic %v, want start, data, stop", ev)
			}
			return
		}
		select {
		case <-deadline:
			t.Fatalf("guidance traffic %v, want start, data, stop", ev)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

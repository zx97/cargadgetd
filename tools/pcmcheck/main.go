// Command pcmcheck measures the PCM a head unit actually received, which is the
// only honest way to judge "the sound is choppy". It reads an interleaved s16le
// capture (the file carfish-lib's hu_sim.py writes, or usb.pcm_dump) and reports
// what a listener would hear:
//
//   - the audible segments (>10% of the peak envelope, in 10 ms windows),
//   - holes: windows inside a segment with no signal at all,
//   - discontinuities: sample-to-sample steps the waveform cannot produce.
//
// The last one is the decisive number. For a 440 Hz sine at amplitude A the
// largest possible step between neighbouring samples is A*2*pi*440/rate, so any
// step well above that is a splice, a dropped chunk or a silence hole, not audio.
//
//	go run ./tools/pcmcheck -rate 48000 -ch 2 capture.s16le
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
)

const windowMs = 10

func main() {
	path := flag.String("f", "", "s16le capture to read (\"-\" for stdin)")
	rate := flag.Int("rate", 48000, "sample rate")
	ch := flag.Int("ch", 2, "channel count")
	tone := flag.Float64("tone", 440, "expected tone frequency, for the step limit (0 = off)")
	quiet := flag.Float64("quiet", 1e-4, "a window whose peak stays under this is a hole")
	flag.Parse()
	if *path == "" {
		*path = "-"
	}
	var r io.Reader = os.Stdin
	if *path != "-" {
		f, err := os.Open(*path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "pcmcheck: %v\n", err)
			os.Exit(1)
		}
		defer f.Close()
		r = f
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pcmcheck: read: %v\n", err)
		os.Exit(1)
	}
	if len(raw) < 2*(*ch) {
		fmt.Fprintln(os.Stderr, "pcmcheck: empty capture")
		os.Exit(1)
	}
	n := len(raw) / 2
	mono := make([]float64, n/(*ch))
	var peak float64
	for i := 0; i < len(mono); i++ {
		var sum float64
		for c := 0; c < *ch; c++ {
			v := float64(int16(binary.LittleEndian.Uint16(raw[2*(i*(*ch)+c):]))) / 32768
			sum += v
			if a := math.Abs(v); a > peak {
				peak = a
			}
		}
		mono[i] = sum / float64(*ch)
	}
	framesPerWindow := *rate * windowMs / 1000
	windows := len(mono) / framesPerWindow
	env := make([]float64, windows)
	for w := 0; w < windows; w++ {
		var sum float64
		max := 0.0
		for i := 0; i < framesPerWindow; i++ {
			v := mono[w*framesPerWindow+i]
			sum += v * v
			if a := math.Abs(v); a > max {
				max = a
			}
		}
		env[w] = math.Sqrt(sum / float64(framesPerWindow))
		_ = max
	}
	var ref float64
	for _, v := range env {
		if v > ref {
			ref = v
		}
	}
	if ref < 0.01 {
		// Noise floor: a channel that has been open for a while carries tiny
		// non-zero values, and calling that "audible" would report steps in
		// something nobody can hear.
		fmt.Printf("silence: peak envelope %.4f, below 0.01; nothing to judge\n", ref)
		return
	}
	first, last := -1, -1
	for i, v := range env {
		if v > ref*0.10 {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	fmt.Printf("capture  %s: %d frames (%.2f s), peak %.3f, windows %d\n", *path, len(mono), float64(len(mono))/float64(*rate), peak, windows)
	if first < 0 {
		fmt.Println("no audible segment above 10% of the peak envelope")
		return
	}
	fmt.Printf("audible  %.2f s .. %.2f s (%.2f s)\n",
		float64(first*windowMs)/1000, float64(last*windowMs)/1000, float64((last-first+1)*windowMs)/1000)
	holes := 0
	weak := 0
	for i := first; i <= last; i++ {
		var max float64
		for j := 0; j < framesPerWindow; j++ {
			if a := math.Abs(mono[i*framesPerWindow+j]); a > max {
				max = a
			}
		}
		if max < *quiet {
			holes++
			fmt.Printf("  hole   at %.3f s\n", float64(i*windowMs)/1000)
		} else if max < ref*0.10 {
			weak++
		}
	}
	limit := 0.0
	if *tone > 0 {
		limit = peak * 2 * math.Pi * *tone / float64(*rate)
	}
	// Sample steps over the capture. The first and last window of the audible
	// range are skipped: a tone that starts or stops is allowed to step once, and
	// counting that would report a splice on every capture.
	over := 0
	var worst float64
	worstAt := 0
	threshold := limit * 2
	if threshold <= 0 {
		threshold = 0.05
	}
	start := (first + 1) * framesPerWindow
	end := last * framesPerWindow
	for i := start; i+1 < end && i+1 < len(mono); i++ {
		d := math.Abs(mono[i+1] - mono[i])
		if d > worst {
			worst = d
			worstAt = i
		}
		if d > threshold {
			over++
			if over <= 8 {
				fmt.Printf("  step   at %.3f s: %.4f\n", float64(i)/float64(*rate), d)
			}
		}
	}
	fmt.Printf("holes    %d in %.2f s\n", holes, float64((last-first+1)*windowMs)/1000)
	if limit > 0 {
		fmt.Printf("steps    %d above %.4f (2x the %.0f Hz limit at peak %.3f); worst %.4f at %.3f s\n",
			over, threshold, *tone, peak, worst, float64(worstAt)/float64(*rate))
	} else {
		fmt.Printf("steps    %d above %.4f; worst %.4f at %.3f s\n", over, threshold, worst, float64(worstAt)/float64(*rate))
	}
}

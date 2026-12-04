package hupeer

import (
	"embed"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// Captured ServiceDiscoveryResponses, one per head unit we have actually seen.
//
// A hand-built unit (buildTestSDR) is enough to reach a code path. The captured
// bytes are what make a bench answer the way the car in the driveway does: the
// MIB3 advertises thirteen services, leaves the touch size unset and offers
// 1920x1080 with 878x0 margins, and code that assumes a hand-built unit easily
// looks right while the real one behaves differently.
//
//go:embed sdr/*.hex
var sdrFS embed.FS

// Profiles lists the captured units available by name.
func Profiles() []string {
	ents, err := sdrFS.ReadDir("sdr")
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		out = append(out, strings.TrimSuffix(e.Name(), ".hex"))
	}
	sort.Strings(out)
	return out
}

// Profile returns one captured ServiceDiscoveryResponse: the protobuf body only,
// without the message id the frame prepends. The file is hex, whitespace and
// '#' comments ignored.
func Profile(name string) ([]byte, error) {
	raw, err := sdrFS.ReadFile("sdr/" + name + ".hex")
	if err != nil {
		return nil, fmt.Errorf("no captured head unit %q (have: %s)", name, strings.Join(Profiles(), ", "))
	}
	var sb strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		sb.WriteString(strings.TrimSpace(line))
	}
	b, err := hex.DecodeString(sb.String())
	if err != nil {
		return nil, fmt.Errorf("captured head unit %q: %v", name, err)
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("captured head unit %q: empty", name)
	}
	return b, nil
}

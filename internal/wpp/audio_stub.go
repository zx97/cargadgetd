//go:build !linux

package wpp

import "context"

// ConnectAudio is Linux-only (BlueZ over D-Bus). Elsewhere it is a no-op.
func ConnectAudio(ctx context.Context, mac string) error { return nil }

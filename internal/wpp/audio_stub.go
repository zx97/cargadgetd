//go:build !linux

package wpp

import "context"

// ConnectA2DP is Linux-only (BlueZ over D-Bus). Elsewhere it is a no-op.
func ConnectA2DP(ctx context.Context, mac string) error { return nil }

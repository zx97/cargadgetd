//go:build !linux

package wireless

import "fmt"

// KeepDisplayOn is Linux-only: elsewhere there is no mce to ask.
func KeepDisplayOn(logf func(string, ...any)) (func(), error) {
	return func() {}, fmt.Errorf("wireless: display blanking control is only implemented on Linux")
}

//go:build !linux

package plugin

import "syscall"

// resolvePluginIdentity reports that uid separation is unavailable off Linux.
// The hub still runs plugins as separate processes with a scrubbed environment
// and their own data dir, but they share the hub's filesystem permissions.
func resolvePluginIdentity() (*syscall.Credential, string) {
	return nil, "plugin filesystem isolation requires Linux; plugins run with the hub's user permissions on this platform"
}

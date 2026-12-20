//go:build linux

package plugin

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// pluginServiceUser is the dedicated unprivileged account created by the
// container image (and provisioned by the image-builder) for plugin processes.
// Running plugins under a different uid from the hub is what keeps config.yaml
// (holding server.secret and jwt_secret), doimus.db and pairing-pin.txt out of
// reach: they are 0600 and owned by the hub's user.
const pluginServiceUser = "doimus-plugins"

// resolvePluginIdentity returns the credential plugin children should run
// under. It requires the doimus-plugins account and a hub that can switch
// credentials (root, or the hub launched with ambient CAP_SETUID/CAP_SETGID by
// the production entrypoint). When unavailable it returns a user-facing reason
// instead of failing, so the hub still starts.
func resolvePluginIdentity() (*syscall.Credential, string) {
	u, err := user.Lookup(pluginServiceUser)
	if err != nil {
		return nil, fmt.Sprintf(
			"no %q user on this host; plugins run with the hub's user permissions and can read hub files",
			pluginServiceUser)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Sprintf("invalid uid for %q: %v", pluginServiceUser, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Sprintf("invalid gid for %q: %v", pluginServiceUser, err)
	}
	// Keep the hub's primary gid as a supplementary group so plugin processes
	// can use the group-writable, setgid directories the hub prepares for them.
	hubGID := uint32(os.Getgid())
	return &syscall.Credential{
		Uid:    uint32(uid),
		Gid:    uint32(gid),
		Groups: []uint32{hubGID},
	}, ""
}

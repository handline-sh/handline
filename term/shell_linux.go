package term

import (
	"context"
	"os/exec"
	"strings"
)

const defaultShell = "/bin/sh"

// directoryShell is the user's shell as getent has it (passwd, LDAP and
// the rest of NSS), or "".
func directoryShell(ctx context.Context, username string) string {
	out, err := exec.CommandContext(ctx, "getent", "passwd", username).Output()
	if err != nil {
		return ""
	}
	// name:x:uid:gid:gecos:home:shell
	fields := strings.Split(strings.TrimSpace(string(out)), ":")
	if len(fields) < 7 {
		return ""
	}
	return fields[6]
}

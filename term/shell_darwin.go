package term

import (
	"context"
	"os/exec"
	"strings"
)

// defaultShell is the macOS default.
const defaultShell = "/bin/zsh"

// directoryShell is the user's shell as the directory service has it, or "".
func directoryShell(ctx context.Context, username string) string {
	out, err := exec.CommandContext(ctx, "/usr/bin/dscl", ".", "-read", "/Users/"+username, "UserShell").Output()
	if err != nil {
		return ""
	}
	// "UserShell: /bin/zsh"
	if _, v, ok := strings.Cut(strings.TrimSpace(string(out)), ":"); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"
	"golang.org/x/sys/unix"
)

func validSecret(value string) bool {
	return len(value) <= 16384 && utf8.ValidString(value) && strings.TrimSpace(value) != "" && httpguts.ValidHeaderFieldValue(value)
}

// Keep the normal cancellable reader. Restore echo even if the context cancels a pending read.
func (r *runner) askSecret(message string, o Options) (value string, err error) {
	f, ok := r.in.(*os.File)
	if o.NonInteractive || !ok {
		return "", commandError("secret_required", "Supply a secret through the environment or use an interactive terminal", 1)
	}
	fd := int(f.Fd())
	before, e := unix.IoctlGetTermios(fd, terminalGet)
	if e != nil {
		return "", errors.New("Cannot read secret securely from this terminal")
	}
	hidden := *before
	hidden.Lflag &^= unix.ECHO | unix.ECHONL
	if unix.IoctlSetTermios(fd, terminalSet, &hidden) != nil {
		return "", errors.New("Cannot disable terminal echo")
	}
	defer func() {
		if unix.IoctlSetTermios(fd, terminalSet, before) != nil {
			value = ""
			err = errors.New("Cannot restore terminal echo")
		}
		fmt.Fprintln(r.errOut)
	}()
	value, err = r.ask(message, o)
	if err == nil && !validSecret(value) {
		return "", commandError("invalid_secret", "Expected a non-empty API key (at most 16 KiB)", 1)
	}
	return value, err
}

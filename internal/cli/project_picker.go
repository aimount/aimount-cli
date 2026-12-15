package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// A nil Project without an error means the operator selected Create Project.
func (r *runner) pickProject(items []any, canCreate bool, organization string, o Options) (object, error) {
	if o.NonInteractive {
		return nil, commandError("selection_required", "Choose active Project in "+organization, 3)
	}
	if len(items) == 0 {
		if !canCreate {
			return nil, commandError("project_create_required", "No Projects available. Use a token with project_create or run: "+o.suggest("org switch", ""), 1)
		}
		s, err := r.readLine("Create your first Project? [Y/n]", o)
		if err == nil {
			switch strings.ToLower(s) {
			case "", "y", "yes", "1":
				return nil, nil
			}
		}
		return nil, commandError("cancelled", "Selection cancelled", 3)
	}
	labels := make([]string, 0, len(items)+1)
	for _, item := range items {
		labels = append(labels, projectLabel(obj(item), false))
	}
	if canCreate {
		labels = append(labels, "Create Project")
	}
	s, err := r.projectChoice(labels, o)
	if err != nil {
		return nil, err
	}
	if s == "" {
		return nil, commandError("cancelled", "Selection cancelled", 3)
	}
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || n == 0 || n > uint64(len(labels)) {
		return nil, commandError("selection_invalid", "Invalid selection", 1)
	}
	if int(n) > len(items) {
		return nil, nil
	}
	return obj(items[n-1]), nil
}

func (r *runner) projectChoice(labels []string, o Options) (choice string, err error) {
	out := r.errOut
	if colored, ok := out.(colorOutput); ok {
		out = colored.Writer
	}
	in, _ := r.in.(*os.File)
	terminal, _ := out.(*os.File)
	arrows := in != nil && terminal != nil && isTerminal(terminal) && r.env["TERM"] != "dumb"
	if arrows {
		fd := int(in.Fd())
		before, e := unix.IoctlGetTermios(fd, terminalGet)
		if e != nil {
			return "", errors.New("Cannot read terminal settings")
		}
		keys := *before
		keys.Lflag &^= unix.ICANON | unix.ECHO | unix.ECHONL
		keys.Cc[unix.VMIN], keys.Cc[unix.VTIME] = 1, 0
		if unix.IoctlSetTermios(fd, terminalSet, &keys) != nil {
			return "", errors.New("Cannot enable Project selection")
		}
		defer func() {
			if unix.IoctlSetTermios(fd, terminalSet, before) != nil {
				err = errors.New("Cannot restore terminal settings")
			}
			fmt.Fprintln(out)
		}()
		fmt.Fprintln(out, "Choose Project (↑/↓ or number, Enter to select, empty cancels)")
	}
	for i, label := range labels {
		fmt.Fprintf(out, "%d. %s\n", i+1, label)
	}
	if !arrows {
		return r.ask("Choose Project by number (empty cancels):", o)
	}
	fmt.Fprint(out, "> ")
	// Keep ISIG for Ctrl+C and bound the wait for context cancellation.
	poll := []unix.PollFd{{Fd: int32(in.Fd()), Events: unix.POLLIN}}
	var key [1]byte
	var escape string
	for r.ctx.Err() == nil {
		n, e := unix.Poll(poll, 100)
		if e == unix.EINTR || e == nil && n == 0 {
			continue
		}
		if e != nil || poll[0].Revents&unix.POLLIN == 0 {
			return "", nil
		}
		if _, e := io.ReadFull(in, key[:]); e != nil || r.ctx.Err() != nil {
			return "", nil
		}
		k := key[0]
		switch {
		case k == '\x03' || k == '\x04':
			return "", nil
		case escape == "" && k == '\x1b', escape == "\x1b" && (k == '[' || k == 'O'):
			escape += string(k)
			continue
		case len(escape) == 2 && (k == 'A' || k == 'B'):
			i, _ := strconv.Atoi(choice)
			if k == 'A' {
				i--
				if i < 1 {
					i = len(labels)
				}
			} else {
				i = i%len(labels) + 1
			}
			choice, escape = strconv.Itoa(i), ""
		case escape != "":
			return "", nil
		case k == '\r' || k == '\n':
			return choice, nil
		case k == '\x7f' || k == '\b':
			if choice != "" {
				choice = choice[:len(choice)-1]
			}
		case k >= '0' && k <= '9' && len(choice) < 10:
			choice += string(k)
		default:
			return "", commandError("selection_invalid", "Invalid selection", 1)
		}
		fmt.Fprint(out, "\r\x1b[2K> ", choice)
		if i, _ := strconv.Atoi(choice); i > 0 && i <= len(labels) {
			fmt.Fprint(out, ". ", labels[i-1])
		}
	}
	return "", nil
}

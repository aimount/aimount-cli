package cli

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// pageText receives the same escaped, redacted text as direct terminal output.
func pageText(ctx context.Context, in io.Reader, out io.Writer, env map[string]string, o Options, text string, review bool) (bool, error) {
	if ctx.Err() != nil {
		return false, commandError("cancelled", "Cancelled", 3)
	}
	input, _ := in.(*os.File)
	output, _ := out.(*os.File)
	colored, color := out.(colorOutput)
	if color {
		output, _ = colored.Writer.(*os.File)
		if o.NoColor || env["NO_COLOR"] != "" || env["TERM"] == "dumb" {
			out, color = colored.Writer, false
		}
	}
	direct := func() (bool, error) {
		_, err := io.WriteString(out, text)
		return false, err
	}
	if o.NoPager || o.NonInteractive || o.Output == "json" || env["CI"] != "" || env["AIMOUNT_PAGER"] == "cat" || env["TERM"] == "dumb" {
		return direct()
	}
	if input == nil || output == nil || !isTerminal(input) || !isTerminal(output) || review && !isTerminal(os.Stdout) || !needsPager(output, text) {
		return direct()
	}

	cmd := lessCommand(ctx, env["TERM"], review)
	if color {
		var b strings.Builder
		colorOutput{&b}.Write([]byte(text))
		cmd.Stdin = strings.NewReader(b.String())
	} else {
		cmd.Stdin = strings.NewReader(text)
	}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return false, commandError("cancelled", "Cancelled", 3)
		}
		return direct()
	}
	if err := cmd.Wait(); err != nil || ctx.Err() != nil {
		return true, commandError("cancelled", "Cancelled", 3)
	}
	return true, nil
}

func lessCommand(ctx context.Context, term string, review bool) *exec.Cmd {
	args := []string{"-FRX", "-K", "-d"}
	if review {
		args = append(args, "-Psq closes preview without approving changes")
	}
	cmd := exec.CommandContext(ctx, "less", args...)
	cmd.Env = []string{"TERM=" + term, "LESSSECURE=1", "LESSCHARSET=utf-8", "LESSHISTFILE=-"}
	// Let less restore terminal settings on cancellation before forcing exit.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = time.Second
	return cmd
}

func needsPager(output *os.File, text string) bool {
	rows, cols := 24, 80
	if size, err := unix.IoctlGetWinsize(int(output.Fd()), unix.TIOCGWINSZ); err == nil && size.Row > 0 && size.Col > 0 {
		rows, cols = int(size.Row), int(size.Col)
	}
	// Use a conservative wrap estimate; less -F exits if the text still fits.
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		rows -= max(1, (len(line)+cols-1)/cols)
		if rows <= 0 {
			return true
		}
	}
	return false
}

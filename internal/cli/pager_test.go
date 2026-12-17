package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPagerEnvironment(t *testing.T) {
	t.Setenv("AIMOUNT_ACCESS_TOKEN", "synthetic-token")
	t.Setenv("LESSOPEN", "synthetic-preprocessor")
	t.Setenv("LESSSECURE_ALLOW", "shell")
	t.Setenv("PAGER", "synthetic-pager")
	cmd := lessCommand(t.Context(), "xterm", false)
	if !slices.Equal(cmd.Args, []string{"less", "-FRX", "-K", "-d"}) || !slices.Equal(cmd.Environ(), []string{"TERM=xterm", "LESSSECURE=1", "LESSCHARSET=utf-8", "LESSHISTFILE=-"}) {
		t.Fatal("unexpected pager arguments or environment")
	}
}

func TestPagerTerminal(t *testing.T) {
	if os.Getenv("PAGER_TEST_CHILD") != "" {
		testTerminalReview(t)
		return
	}
	if _, err := exec.LookPath("less"); err != nil {
		t.Skip("requires less")
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	args := []string{"-q", "-F", "/dev/null", bin, "-test.run=^TestPagerTerminal$"}
	if runtime.GOOS == "linux" {
		args = []string{"-qefc", `exec "$PAGER_TEST_CHILD" -test.run=^TestPagerTerminal$`, "/dev/null"}
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/script", args...)
	cmd.Env = []string{"TERM=xterm", "PAGER_TEST_CHILD=" + bin, "PATH=" + os.Getenv("PATH")}
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(output)
	var transcript strings.Builder
	const prompt = "q closes preview without approving changes"
	for _, key := range []string{"q", "\x03"} {
		for !strings.HasSuffix(transcript.String(), prompt) {
			b, err := r.ReadByte()
			if err != nil {
				break
			}
			transcript.WriteByte(b)
		}
		if !strings.HasSuffix(transcript.String(), prompt) {
			t.Errorf("missing review prompt: %.500s", transcript.String())
			break
		}
		if strings.Contains(transcript.String(), "\x1b[32m+ synthetic") != (key == "q") {
			t.Errorf("unexpected color in review: %.500s", transcript.String())
		}
		transcript.Reset()
		if _, err := io.WriteString(input, key); err != nil {
			t.Error(err)
			break
		}
	}
	rest, readErr := io.ReadAll(r)
	if err := cmd.Wait(); err != nil || readErr != nil || !strings.Contains(string(rest), "review cancelled") {
		t.Fatalf("pager terminal: %v %v %.500s", err, readErr, rest)
	}
}

func testTerminalReview(t *testing.T) {
	deadline, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, stop := signal.NotifyContext(deadline, os.Interrupt)
	defer stop()
	if err := unix.IoctlSetWinsize(int(os.Stdout.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 8, Col: 80}); err != nil {
		t.Fatal(err)
	}
	const line = "+ synthetic\n"
	long := strings.Repeat(line, 10)
	for _, tc := range []struct {
		o    Options
		env  map[string]string
		text string
	}{
		{Options{}, nil, line},
		{Options{NoPager: true}, nil, long},
		{Options{NonInteractive: true}, nil, long},
		{Options{Output: "json"}, nil, long},
		{Options{}, map[string]string{"AIMOUNT_PAGER": "cat"}, long},
		{Options{}, map[string]string{"CI": "1"}, long},
	} {
		if paged, err := pageText(ctx, os.Stdin, os.Stdout, tc.env, tc.o, tc.text, false); err != nil || paged {
			t.Fatal("expected direct output", err)
		}
	}
	env := map[string]string{"TERM": "xterm", "AIMOUNT_PAGER": "untrusted; exit 1"}
	var redirected strings.Builder
	if paged, err := pageText(ctx, os.Stdin, &redirected, env, Options{}, long, false); err != nil || paged || redirected.String() != long {
		t.Fatal("redirected output must be written unchanged", err)
	}
	if paged, err := pageText(ctx, strings.NewReader(""), os.Stdout, env, Options{}, long, false); err != nil || paged {
		t.Fatal("redirected input should disable the pager", err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", "")
	if paged, err := pageText(ctx, os.Stdin, os.Stdout, env, Options{}, long, false); err != nil || paged {
		t.Fatal("missing less should fall back to direct output", err)
	}
	t.Setenv("PATH", path)
	if paged, err := pageText(ctx, os.Stdin, terminalOutput(os.Stderr), env, Options{}, strings.Repeat(line, 10000), true); err != nil || !paged {
		t.Fatal("q should end the preview", err)
	}
	_, err := pageText(ctx, os.Stdin, terminalOutput(os.Stderr), env, Options{NoColor: true}, long, true)
	var ce *CommandError
	if deadline.Err() != nil || !errors.As(err, &ce) || ce.Code != "cancelled" || ce.Exit != 3 {
		t.Fatal("interrupt should cancel review", err)
	}
	fmt.Println("review cancelled")
}

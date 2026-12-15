package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Only use a local desktop helper. Never read or probe the clipboard with a write.
func clipboard(env map[string]string) []string {
	var argv []string
	switch {
	case env["SSH_CONNECTION"] != "" || env["SSH_TTY"] != "":
		return nil
	case runtime.GOOS == "darwin":
		argv = []string{"/usr/bin/pbcopy"}
	case env["WAYLAND_DISPLAY"] != "" && env["XDG_RUNTIME_DIR"] != "":
		socket := filepath.Join(env["XDG_RUNTIME_DIR"], env["WAYLAND_DISPLAY"])
		if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
			argv = []string{"/usr/bin/wl-copy"}
		}
	case strings.HasPrefix(env["DISPLAY"], ":"):
		display, _, _ := strings.Cut(env["DISPLAY"][1:], ".")
		if info, err := os.Stat("/tmp/.X11-unix/X" + display); err == nil && info.Mode()&os.ModeSocket != 0 {
			argv = []string{"/usr/bin/xclip", "-selection", "clipboard", "-in"}
		}
	}
	if len(argv) == 0 {
		return nil
	}
	if _, err := exec.LookPath(argv[0]); err != nil {
		return nil
	}
	return argv
}

type destination struct {
	copyCommand                  []string
	root                         *os.Root
	dir, final, stage            string
	dirInfo, stageInfo, original os.FileInfo
	staged, lock                 *os.File
	before                       string
}

func (r *runner) destination(o Options, dotenv bool) (*destination, error) {
	if o.SecretFile == "" {
		if o.NonInteractive {
			return nil, commandError("command_invalid", "Provide --out when running without prompts", 1)
		}
		if argv := clipboard(r.env); argv != nil {
			choice, err := r.ask("Copy the one-time value to the clipboard (visible to clipboard managers)? [y/N; Enter for file]", o)
			if err != nil {
				return nil, err
			}
			if strings.EqualFold(choice, "y") {
				return &destination{copyCommand: argv}, nil
			}
		} else {
			fmt.Fprintln(r.errOut, "Clipboard unavailable. Choose a file instead.")
		}
		prompt := "New file path (empty cancels):"
		if dotenv {
			prompt = "Dotenv file path (empty cancels):"
		}
		path, err := r.ask(prompt, o)
		if err != nil {
			return nil, err
		}
		if path == "" {
			return nil, commandError("cancelled", "Cancelled", 3)
		}
		o.SecretFile = path
	}
	d := &destination{}
	if err := d.prepare(o.SecretFile, dotenv); err != nil {
		d.close()
		return nil, err
	}
	return d, nil
}

func credentialDirectorySafe(info os.FileInfo) bool {
	sys, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.IsDir() && info.Mode().Perm()&0022 == 0 && int(sys.Uid) == os.Geteuid()
}

func (d *destination) prepare(path string, dotenv bool) error {
	unavailable := commandError("credential_file_unavailable", "Choose a writable, user-owned destination without symlinks or concurrent writers", 1)
	absolute, err := filepath.Abs(path)
	if err != nil || path == "" || strings.HasSuffix(path, "/") || filepath.Base(path) == "." || filepath.Base(path) == ".." {
		return unavailable
	}
	d.dir, d.final = filepath.Dir(absolute), filepath.Base(absolute)
	d.dirInfo, err = os.Lstat(d.dir)
	if err != nil || !credentialDirectorySafe(d.dirInfo) {
		return unavailable
	}
	d.root, err = os.OpenRoot(d.dir)
	if err != nil {
		return unavailable
	}
	pinned, err := d.root.Stat(".")
	if err != nil || !os.SameFile(d.dirInfo, pinned) || !credentialDirectorySafe(pinned) {
		return unavailable
	}
	// Lock before checking even a missing file: issuance cannot be undone.
	d.lock, err = d.root.Open(".")
	if err != nil || unix.Flock(int(d.lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return unavailable
	}
	d.original, err = d.root.Lstat(d.final)
	if err == nil {
		if !dotenv {
			return commandError("credential_file_exists", "Choose a new --out file; the destination already exists", 1)
		}
		d.before, err = d.snapshot()
		if err != nil {
			return unavailable
		}
	} else if !os.IsNotExist(err) {
		return unavailable
	}
	d.stage = ".aimount-credential-" + rand.Text()
	d.staged, err = d.root.OpenFile(d.stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return unavailable
	}
	d.stageInfo, err = d.staged.Stat()
	if err != nil || d.staged.Chmod(0600) != nil {
		return unavailable
	}
	if d.original == nil {
		probe := d.stage + ".probe"
		if d.root.Link(d.stage, probe) != nil || d.root.Remove(probe) != nil {
			return unavailable
		}
	}
	if syncPullDir(d.root, ".") != nil {
		return unavailable
	}
	return nil
}

func privateRegular(info os.FileInfo) bool {
	sys, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && int(sys.Uid) == os.Geteuid() && sys.Nlink == 1 && info.Mode().Perm()&0022 == 0
}

func (d *destination) snapshot() (string, error) {
	unsafe := errors.New("unsafe or changed dotenv file")
	const limit = 1 << 20
	if !privateRegular(d.original) || d.original.Size() > limit || d.original.Mode().Perm()&0200 == 0 || d.original.Mode().Perm()&0111 != 0 {
		return "", unsafe
	}
	f, err := d.root.OpenFile(d.final, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", unsafe
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(st, d.original) || !privateRegular(st) || st.Mode() != d.original.Mode() || !st.ModTime().Equal(d.original.ModTime()) {
		return "", unsafe
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) > limit {
		return "", unsafe
	}
	return string(b), nil
}

func (d *destination) sameStage(name string) bool {
	info, err := d.root.Lstat(name)
	return err == nil && os.SameFile(info, d.stageInfo) && info.Mode() == 0600 && privateRegular(info)
}

func (d *destination) close() {
	if d.staged != nil {
		d.staged.Close()
	}
	if d.stageInfo != nil && d.sameStage(d.stage) {
		_ = d.root.Remove(d.stage)
	}
	if d.lock != nil {
		d.lock.Close()
	}
	if d.root != nil {
		d.root.Close()
	}
}

func (d *destination) publish(ctx context.Context, data string) bool {
	if d.copyCommand != nil {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, d.copyCommand[0], d.copyCommand[1:]...)
		cmd.Stdin = strings.NewReader(data)
		cmd.WaitDelay = time.Second
		cmd.Env = []string{"LANG=en_US.UTF-8"}
		for _, key := range []string{"HOME", "DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR", "WAYLAND_DISPLAY"} {
			if v, ok := os.LookupEnv(key); ok {
				cmd.Env = append(cmd.Env, key+"="+v)
			}
		}
		return cmd.Run() == nil
	}
	if !d.sameStage(d.stage) {
		return false
	}
	if n, err := d.staged.WriteString(data); err != nil || n != len(data) || d.staged.Sync() != nil || d.staged.Close() != nil {
		return false
	}
	dir, err := os.Lstat(d.dir)
	if err != nil || !credentialDirectorySafe(dir) || !os.SameFile(dir, d.dirInfo) || !d.sameStage(d.stage) {
		return false
	}
	if d.original == nil {
		if d.root.Link(d.stage, d.final) != nil || d.root.Remove(d.stage) != nil {
			return false
		}
	} else {
		// Non-CLI editors don't join our lock. Recheck identity, mode and bytes before atomic rename.
		current, err := d.snapshot()
		if err != nil || current != d.before || d.root.Rename(d.stage, d.final) != nil {
			return false
		}
	}
	return d.sameStage(d.final) && syncPullDir(d.root, ".") == nil
}

// A fallback receives just the newly issued data, never unrelated dotenv contents.
func (r *runner) deliver(o Options, d *destination, data, fallback string) string {
	if d.publish(r.ctx, data) {
		if d.copyCommand != nil {
			return "clipboard"
		}
		return "file"
	}
	// The fallback may be a different file in the same directory.
	if d.lock != nil {
		d.lock.Close()
		d.lock = nil
	}
	if !o.NonInteractive && r.confirm("Delivery unconfirmed. Send the same value to another destination now?", o, false) == nil {
		o.SecretFile = ""
		if other, err := r.destination(o, false); err == nil {
			defer other.close()
			if other.publish(r.ctx, fallback) {
				if other.copyCommand != nil {
					return "clipboard"
				}
				return "new file"
			}
		}
	}
	return ""
}

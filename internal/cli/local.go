package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func globalDirectory() (string, error) {
	home, e := os.UserHomeDir()
	if e != nil {
		return "", errors.New("HOME unavailable")
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library/Application Support/aimount"), nil
	}
	if runtime.GOOS != "linux" {
		return "", errors.New("local state requires Linux/macOS")
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "aimount"), nil
}
func readState(path, kind string) (object, error) {
	bad := func() (object, error) { return nil, errors.New(path + ": invalid or unreadable " + kind + " file") }
	st, e := os.Lstat(path)
	if os.IsNotExist(e) {
		if kind == "auth" {
			return object{"tokens": object{}}, nil
		}
		return object{}, nil
	}
	if e != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 || (kind == "auth" && st.Mode().Perm()&0077 != 0) {
		return bad()
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return bad()
	}
	return decodeState(b, path, kind)
}
func decodeState(b []byte, path, kind string) (object, error) {
	bad := func() (object, error) { return nil, errors.New(path + ": invalid or unreadable " + kind + " file") }
	v, e := decodeJSON(b, true)
	m := obj(v)
	if e != nil || m == nil {
		return bad()
	}
	switch kind {
	case "auth":
		if len(m) != 1 || obj(m["tokens"]) == nil {
			return bad()
		}
		for _, v := range obj(m["tokens"]) {
			s, ok := v.(string)
			if !ok || s == "" {
				return bad()
			}
		}
	case "app":
		api, err := normalizeAPI(str(m["api_url"]))
		if len(m) != 2 || err != nil || !idValid(str(m["app_id"]), "app") {
			return bad()
		}
		m["api_url"] = api
	case "binding":
		if !idValid(str(m["project_id"]), "prj") {
			return bad()
		}
		// A beta.7 ID-only binding can be explicitly replaced or unlinked, never used for routing.
		if len(m) == 1 {
			return m, nil
		}
		api, err := normalizeAPI(str(m["api_url"]))
		if len(m) != 2 || err != nil {
			return bad()
		}
		m["api_url"] = api
	default:
		return bad()
	}
	return m, nil
}
func uuid() string {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic("operating system randomness unavailable")
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
func atomicJSON(path string, data any) error {
	return atomicJSONContext(context.Background(), path, data)
}
func atomicJSONContext(ctx context.Context, path string, data any) error {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return errors.New("cannot create local state directory")
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return errors.New("cannot open local state directory")
	}
	defer dir.Close()
	return atomicJSONAt(ctx, dir, filepath.Base(path), data)
}

func atomicJSONAt(ctx context.Context, dir *os.File, name string, data any) error {
	return atomicTextAt(ctx, dir, name, wire(data)+"\n")
}

func atomicTextAt(ctx context.Context, dir *os.File, name, data string) error {
	tmp := "." + name + "." + uuid()
	fd := int(dir.Fd())
	raw, err := unix.Openat(fd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return errors.New("cannot create local state file")
	}
	defer unix.Unlinkat(fd, tmp, 0)
	f := os.NewFile(uintptr(raw), tmp)
	_, err = f.WriteString(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errors.New("cannot write local state file")
	}
	if ctx.Err() != nil {
		return commandError("cancelled", "Cancelled; no local changes saved", 3)
	}
	if unix.Renameat(fd, tmp, fd, name) != nil {
		return errors.New("cannot publish local state file")
	}
	return nil
}

// Pin each component separately: os.Root alone follows symlinks within the tree.
func bindingDir(root *os.File, create bool) (*os.File, error) {
	fd := int(root.Fd())
	if create {
		if err := unix.Mkdirat(fd, ".aimount", 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, errors.New("cannot create .aimount directory")
		}
	}
	raw, err := unix.Openat(fd, ".aimount", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if !create && errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("invalid .aimount directory; use a real directory, not a symlink")
	}
	return os.NewFile(uintptr(raw), ".aimount"), nil
}

func readBinding(dir *os.File, root string) (object, error) {
	return readBindingFile(dir, root, "project.json", "binding")
}
func readBindingFile(dir *os.File, root, name, kind string) (object, error) {
	if dir == nil {
		return object{}, nil
	}
	raw, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return object{}, nil
	}
	invalid := errors.New(".aimount/" + name + ": invalid or unreadable binding file. Check permissions and symlinks. If damaged, move the file aside and run " + Options{ExplicitDir: root}.relinkHint())
	if err != nil {
		return nil, invalid
	}
	f := os.NewFile(uintptr(raw), name)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return nil, invalid
	}
	binding, err := decodeState(data, ".aimount/"+name, kind)
	if err != nil {
		return nil, invalid
	}
	return binding, nil
}

func openStackDirectory(path string) (*os.File, error) {
	root, err := os.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY, 0)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("cannot open Stack directory")
	}
	return root, nil
}

func currentBinding(root *os.File) (object, error) {
	if root == nil {
		return object{}, nil
	}
	dir, err := bindingDir(root, false)
	if err != nil {
		return nil, err
	}
	if dir != nil {
		defer dir.Close()
	}
	return directoryBinding(dir, root.Name())
}

func directoryBinding(dir *os.File, root string) (object, error) {
	app, err := readBindingFile(dir, root, "app.json", "app")
	if err != nil {
		return nil, err
	}
	project, err := readBinding(dir, root)
	if err != nil {
		return nil, err
	}
	if len(app) == 0 {
		return project, nil
	}
	if len(project) != 0 {
		return nil, commandError("binding_conflict", "Directory contains conflicting App and Project bindings", 1)
	}
	return app, nil
}

// Re-read under a short lock after target selection and approval, never during a prompt.
func updateBinding(ctx context.Context, root *os.File, expected, next object) (bool, error) {
	if ctx.Err() != nil {
		return false, commandError("cancelled", "Cancelled; binding unchanged", 3)
	}
	changed := commandError("binding_changed", "Project binding changed; check the selected directory's binding before linking again", 2)
	dir, err := bindingDir(root, next != nil && len(expected) == 0)
	if err == nil && dir == nil && len(expected) != 0 {
		return false, changed
	}
	if err != nil || dir == nil {
		return false, err
	}
	defer dir.Close()
	if unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return false, commandError("binding_locked", "Another command is updating the Project binding; retry explicitly", 2)
	}
	binding, err := directoryBinding(dir, root.Name())
	if err != nil {
		return false, err
	}
	name := "project.json"
	if binding["app_id"] != nil || next["app_id"] != nil {
		name = "app.json"
	}
	if next == nil {
		if len(binding) == 0 {
			return false, nil
		}
		if unix.Unlinkat(int(dir.Fd()), name, 0) != nil {
			return false, errors.New("cannot remove directory binding")
		}
		return true, nil
	}
	if expected["project_id"] != binding["project_id"] || expected["api_url"] != binding["api_url"] || expected["app_id"] != binding["app_id"] || len(binding) > 0 && (binding["app_id"] != nil) != (next["app_id"] != nil) {
		return false, changed
	}
	if next["project_id"] == binding["project_id"] && next["api_url"] == binding["api_url"] && next["app_id"] == binding["app_id"] {
		return false, nil
	}
	if err := atomicJSONAt(ctx, dir, name, next); err != nil {
		return false, err
	}
	return true, nil
}

func ignoreBinding(root *os.File) (err error) {
	const flags = unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	raw, err := unix.Openat(int(root.Fd()), ".gitignore", unix.O_RDWR|unix.O_APPEND|unix.O_CREAT|flags, 0644)
	// A read-only file may already contain the rule. Never create it on fallback.
	writeErr := err
	if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EROFS) || errors.Is(err, unix.EPERM) {
		raw, err = unix.Openat(int(root.Fd()), ".gitignore", unix.O_RDONLY|flags, 0)
	}
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(raw), ".gitignore")
	defer func() { err = errors.Join(err, f.Close()) }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("unsafe .gitignore")
	}
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return errors.New("unreadable .gitignore")
	}
	contents := string(data)
	if slices.Contains(strings.Split(strings.ReplaceAll(contents, "\r\n", "\n"), "\n"), ".aimount/") {
		return nil
	}
	if writeErr != nil {
		return writeErr
	}
	line := ".aimount/\n"
	if contents != "" && !strings.HasSuffix(contents, "\n") {
		line = "\n" + line
	}
	_, err = f.WriteString(line)
	return err
}

func updateAuth(path, api, token string, remove bool) error {
	return updateAuthContext(context.Background(), path, api, token, remove, nil)
}
func updateAuthContext(ctx context.Context, path, api, token string, remove bool, expected *string) error {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return errors.New("cannot create auth directory")
	}
	lock, e := authLock(path + ".lock")
	if e != nil {
		return e
	}
	defer lock.Close()
	auth, e := readState(path, "auth")
	if e != nil {
		return e
	}
	tokens := obj(auth["tokens"])
	if expected != nil && str(tokens[api]) != *expected {
		if remove {
			return commandError("auth_changed", "Saved authorization changed during logout; the new session was preserved", 2)
		}
		return commandError("auth_changed", "Saved authorization changed during Device login; the new PAT was not saved", 2)
	}
	if remove {
		delete(tokens, api)
	} else {
		tokens[api] = token
	}
	return atomicJSONContext(ctx, path, auth)
}
func managedPath(root, relative string) error {
	if filepath.IsAbs(relative) || strings.Contains(relative, "\\") {
		return errors.New("invalid managed path")
	}
	for _, p := range strings.Split(relative, "/") {
		if p == "" || p == "." || p == ".." {
			return errors.New("invalid managed path")
		}
		root = filepath.Join(root, p)
		st, e := os.Lstat(root)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return errors.New("unreadable managed path")
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return errors.New("managed symlink paths cannot be replaced")
		}
	}
	return nil
}
func openResourceRoot(root string) (string, *os.File, error) {
	root, e := filepath.EvalSymlinks(root)
	if e != nil {
		return "", nil, errors.New("unreadable root")
	}
	root, e = filepath.Abs(root)
	if e != nil {
		return "", nil, errors.New("invalid root")
	}
	st, e := os.Stat(root)
	if e != nil || !st.IsDir() || root == filepath.Dir(root) || (runtime.GOOS != "darwin" && runtime.GOOS != "linux") {
		return "", nil, errors.New("resource commands require a Linux/macOS root directory")
	}
	lock, e := publicationLock(root)
	return root, lock, e
}

func replaceRoot(ctx context.Context, root string, prepare func(pullSnapshot) (map[string]string, error), validate func(string) error) (map[string]string, error) {
	before, e := readPullSnapshot(ctx, root, true)
	if e != nil {
		return nil, e
	}
	files, e := prepare(before)
	if e != nil {
		return nil, e
	}
	journal, e := preparePull(ctx, root, files, before.files, validate)
	if e != nil {
		return nil, e
	}
	if e = publishPull(ctx, root, journal); e != nil {
		return nil, e
	}
	return files, nil
}

func checkLockIdentity(f *os.File, path string) error {
	st, e := f.Stat()
	if e != nil {
		return errors.New("invalid auth lock")
	}
	named, e := os.Lstat(path)
	if e != nil {
		return errors.New("invalid auth lock")
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || int(sys.Uid) != os.Getuid() || sys.Nlink != 1 || named.Mode()&os.ModeSymlink != 0 || !os.SameFile(st, named) {
		return errors.New("invalid or non-owner-only auth lock")
	}
	return nil
}

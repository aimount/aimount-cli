package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// Keep first-seen owner order and API order within each owner, even across pages.
func groupedProjects(items []any) []object {
	var owners []string
	groups := make(map[string][]object)
	for _, item := range items {
		p := obj(item)
		id := str(p["organization_id"])
		if _, ok := groups[id]; !ok {
			owners = append(owners, id)
		}
		groups[id] = append(groups[id], p)
	}
	projects := make([]object, 0, len(items))
	for _, id := range owners {
		projects = append(projects, groups[id]...)
	}
	return projects
}

func filterProjects(projects []object, query string) []object {
	if query == "" {
		return projects
	}
	query = strings.ToLower(query)
	matches := func(item object) bool {
		return strings.Contains(strings.ToLower(str(item["name"])), query) || strings.Contains(str(item["slug"]), query)
	}
	var visible []object
	for _, p := range projects {
		if matches(p) || matches(obj(p["organization"])) {
			visible = append(visible, p)
		}
	}
	return visible
}

func writeProjects(out *strings.Builder, projects []object, saved string, verbose bool, cursor int) int {
	width := 0
	for _, p := range projects {
		width = max(width, len(str(p["slug"])))
	}
	owners := 0
	for i, p := range projects {
		if i == 0 || p["organization_id"] != projects[i-1]["organization_id"] {
			if i != 0 {
				out.WriteByte('\n')
			}
			fmt.Fprintln(out, "  "+projectLabel(obj(p["organization"]), verbose))
			owners++
		}
		out.WriteString("  ")
		if cursor == i {
			out.WriteString("❯ ")
		} else if cursor >= 0 {
			out.WriteString("  ")
		}
		if saved != "" && p["id"] == saved {
			out.WriteString("● ")
		} else {
			out.WriteString("  ")
		}
		slug, name := str(p["slug"]), str(p["name"])
		out.WriteString(textValue(slug))
		if name != "" && name != slug {
			out.WriteString(strings.Repeat(" ", width-len(slug)+2) + textValue(name))
		}
		if verbose {
			fmt.Fprintf(out, " [%s]", textValue(str(p["id"])))
		}
		out.WriteByte('\n')
	}
	return owners
}

func projectListText(items []any, saved string, verbose bool) string {
	var out strings.Builder
	owners := writeProjects(&out, groupedProjects(items), saved, verbose, -1)
	if owners == 0 {
		out.WriteString("  No active Projects found. Ask an organization owner for access.\n")
	}
	out.WriteByte('\n')
	fmt.Fprintf(&out, "  %d project", len(items))
	if len(items) != 1 {
		out.WriteByte('s')
	}
	if owners > 1 {
		fmt.Fprintf(&out, " · %d organizations", owners)
	}
	out.WriteByte('\n')
	return out.String()
}

// A nil Project without an error means the operator selected Create project.
func (r *runner) pickProject(items []any, canCreate bool, saved string, o Options) (object, error) {
	label, article := "project", "a"
	if o.AppPicker {
		label, article = "App", "an"
	}
	if o.NonInteractive {
		return nil, commandError("selection_required", "Specify org/project or id:prj_…", 3)
	}
	switch len(items) {
	case 0:
		if o.AppPicker {
			if !canCreate {
				return nil, commandError("app_not_found", "No accessible Apps. Check your Organization access.", 1)
			}
			return nil, r.confirm("Create your first App?", o, false)
		}
		if !canCreate {
			return nil, commandError("project_create_required", "No projects available. Ask an organization owner for access or check your roles with: "+o.suggest("org list", ""), 1)
		}
		s, err := r.readLine("Create your first Project? [Y/n]", o)
		if err == nil && (s == "" || strings.EqualFold(s, "y") || strings.EqualFold(s, "yes")) {
			return nil, nil
		}
		return nil, commandError("cancelled", "Selection cancelled", 3)
	case 1:
		var out strings.Builder
		writeProjects(&out, objects(items), saved, o.Verbose, -1)
		fmt.Fprint(r.errOut, out.String())
		if err := r.confirm("Link this "+label+"?", o, false); err != nil {
			return nil, err
		}
		return obj(items[0]), nil
	}

	projects := groupedProjects(items)
	visible := projects
	query, cursor := "", 0
	var selected object
	err := r.projectPrompt(func(limit int, _ bool) string {
		var out strings.Builder
		fmt.Fprintf(&out, "  Choose %s %s\n  Search: %s\n\n", article, label, textValue(query))
		if len(visible) == 0 {
			out.WriteString("  No matches. Change your search.\n")
		} else {
			start := min(max(0, cursor-limit/2), max(0, len(visible)-limit))
			end := min(start+limit, len(visible))
			writeProjects(&out, visible[start:end], saved, o.Verbose, cursor-start)
			if end-start < len(visible) {
				fmt.Fprintf(&out, "  %d–%d of %d %ss\n", start+1, end, len(visible), label)
			}
			if canCreate && query == "" {
				if cursor == len(visible) {
					out.WriteString("\n  ❯ + Create " + label + "\n")
				} else {
					out.WriteString("\n    + Create " + label + "\n")
				}
			}
		}
		out.WriteString("\n  ↑↓ Navigate · Enter Select · Esc Cancel")
		return out.String()
	}, func(key string) bool {
		count := len(visible)
		if canCreate && query == "" {
			count++
		}
		switch key {
		case "\r", "\n":
			if count == 0 {
				return false
			}
			if cursor < len(visible) {
				selected = visible[cursor]
			}
			return true
		case "\x1b[A", "\x1b[B":
			if count > 0 {
				step := 1
				if key == "\x1b[A" {
					step = -1
				}
				cursor = (cursor + count + step) % count
			}
			return false
		case "\x7f", "\b":
			_, n := utf8.DecodeLastRuneInString(query)
			query = query[:len(query)-n]
		case "\x15":
			query = ""
		default:
			if ch, _ := utf8.DecodeRuneInString(key); !unicode.IsPrint(ch) {
				return false
			}
			query += key
		}
		visible, cursor = filterProjects(projects, query), 0
		return false
	})
	return selected, err
}

func (r *runner) askProjectSlug(name string, o Options) (string, error) {
	slug := strings.Join(strings.FieldsFunc(strings.ToLower(name), func(ch rune) bool {
		return !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9')
	}), "_")
	// Skip known reserved Project routes in suggestions; the API decides on submission.
	if !nameRE.MatchString(slug) || slices.Contains([]string{"members", "invitations", "settings", "trash", "projects", "new", "billing"}, slug) || o.NonInteractive {
		return r.ask("Project slug:", o)
	}
	// The first keystroke replaces the suggestion; arrows or Backspace edit it.
	value := []rune(slug)
	pos, initial := len(value), true
	err := r.projectPrompt(func(_ int, redraw bool) string {
		line := "Project slug: " + string(value)
		if redraw && pos < len(value) {
			line += fmt.Sprintf("\x1b[%dD", len(value)-pos)
		}
		return line
	}, func(key string) bool {
		switch key {
		case "\r", "\n":
			return true
		case "\x1b[D":
			pos = max(0, pos-1)
		case "\x1b[C":
			pos = min(len(value), pos+1)
		case "\x7f", "\b":
			if pos > 0 {
				value, pos = slices.Delete(value, pos-1, pos), pos-1
			}
		case "\x15":
			value, pos = nil, 0
		default:
			if ch, _ := utf8.DecodeRuneInString(key); unicode.IsPrint(ch) {
				if initial {
					value, pos = nil, 0
				}
				value, pos = slices.Insert(value, pos, ch), pos+1
			}
		}
		initial = false
		return false
	})
	return string(value), err
}

func (r *runner) projectPrompt(render func(int, bool) string, accept func(string) bool) (err error) {
	out := r.errOut
	if colored, ok := out.(colorOutput); ok {
		out = colored.Writer
	}
	if r.input == nil {
		r.input = bufio.NewReader(r.in)
	}
	in, _ := r.in.(*os.File)
	terminal, _ := out.(*os.File)
	redraw := terminal != nil && isTerminal(terminal) && r.env["TERM"] != "dumb"
	limit := 6
	var poll []unix.PollFd
	if in != nil && isTerminal(in) {
		fd := int(in.Fd())
		before, e := unix.IoctlGetTermios(fd, terminalGet)
		if e != nil {
			return errors.New("Cannot read terminal settings")
		}
		keys := *before
		keys.Lflag &^= unix.ICANON | unix.ECHO | unix.ECHONL
		keys.Cc[unix.VMIN], keys.Cc[unix.VTIME] = 1, 0
		if unix.IoctlSetTermios(fd, terminalSet, &keys) != nil {
			return errors.New("Cannot enable Project selection")
		}
		defer func() {
			if unix.IoctlSetTermios(fd, terminalSet, before) != nil {
				err = errors.New("Cannot restore terminal settings")
			}
		}()
		if size, e := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ); e == nil && size.Row > 0 {
			limit = max(1, (int(size.Row)-8)/3)
		}
		poll = []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	}
	defer fmt.Fprintln(out)
	prefix, key := "", ""
	for r.ctx.Err() == nil {
		if key == "" {
			frame := render(limit, redraw)
			if _, err := fmt.Fprint(out, prefix, frame); err != nil {
				return err
			}
			prefix = "\n"
			if redraw {
				prefix = "\r\x1b[J"
				if n := strings.Count(frame, "\n"); n > 0 {
					prefix = fmt.Sprintf("\r\x1b[%dA\x1b[J", n)
				}
			}
		}
		// Keep ISIG for Ctrl+C; a lone Esc must cancel without waiting for another key.
		for poll != nil && r.input.Buffered() == 0 {
			n, e := unix.Poll(poll, 100)
			if r.ctx.Err() != nil {
				return commandError("cancelled", "Selection cancelled", 3)
			}
			if e == unix.EINTR || e == nil && n == 0 && key == "" {
				continue
			}
			if e != nil || n == 0 || poll[0].Revents&unix.POLLIN == 0 {
				return commandError("cancelled", "Selection cancelled", 3)
			}
			break
		}
		b, e := r.input.ReadByte()
		if e != nil || r.ctx.Err() != nil || b == 3 || b == 4 {
			break
		}
		key += string([]byte{b})
		if key == "\x1b" || key == "\x1b[" || key == "\x1bO" || !utf8.FullRuneInString(key) {
			continue
		}
		if key[0] == '\x1b' {
			if len(key) != 3 || b < 'A' || b > 'D' {
				break
			}
			key = "\x1b[" + string(b)
		}
		if accept(key) {
			return nil
		}
		key = ""
	}
	return commandError("cancelled", "Selection cancelled", 3)
}

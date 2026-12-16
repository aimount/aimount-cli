package cli

import (
	"strings"
	"testing"
)

func pickerItems() []any {
	acme := object{"id": "org_a", "name": "Acme Inc", "slug": "acme"}
	studio := object{"id": "org_b", "name": "Студия", "slug": "studio"}
	return []any{
		object{"id": "prj_a", "name": "Store", "slug": "store", "organization_id": "org_a", "organization": acme},
		object{"id": "prj_b", "name": "Online Store", "slug": "store", "organization_id": "org_b", "organization": studio},
		object{"id": "prj_c", "name": "Help\nDesk\x1b", "slug": "support", "organization_id": "org_a", "organization": acme},
	}
}

func TestGroupedProjectList(t *testing.T) {
	items := pickerItems()
	got := projectListText(items, "prj_b", false)
	want := `  Acme Inc (acme)
    store    Store
    support  Help\u000aDesk\u001b

  Студия (studio)
  ● store    Online Store

  3 projects · 2 organizations
`
	if got != want {
		t.Fatalf("list = %q, want %q", got, want)
	}
	one := projectListText(items[:1], "prj_b", true)
	if !strings.Contains(one, "[org_a]") || !strings.Contains(one, "[prj_a]") || strings.Contains(one, "●") || !strings.HasSuffix(one, "  1 project\n") {
		t.Fatalf("filtered list = %q", one)
	}
	if empty := projectListText(nil, "prj_a", false); !strings.HasSuffix(empty, "  0 projects\n") || strings.Contains(empty, "●") {
		t.Fatalf("empty list = %q", empty)
	}
}

func TestProjectPickerSearch(t *testing.T) {
	for _, tc := range []struct {
		name, keys, id string
		create         bool
	}{
		{"organization name includes all projects", "INC\x1b[B\n", "prj_c", false},
		{"organization slug", "studio\n", "prj_b", true},
		{"organization unicode backspace", "СТЮ\x7fУ\n", "prj_b", false},
		{"project name", "online\n", "prj_b", true},
		{"project slug", "supp\n", "prj_c", false},
		{"no match cannot create", "zz\n\x15supp\n", "prj_c", true},
		{"up without creation", "\x1b[A\n", "prj_b", false},
		{"explicit creation", "\x1b[A\n", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prompt strings.Builder
			r := runner{ctx: t.Context(), in: strings.NewReader(tc.keys), errOut: &prompt}
			chosen, err := r.pickProject(pickerItems(), tc.create, "prj_a", Options{})
			if err != nil || str(chosen["id"]) != tc.id {
				t.Fatalf("choice = %v, err = %v", chosen, err)
			}
			text := prompt.String()
			if !strings.Contains(text, "❯ ● store") || strings.Contains(text, "+ Create project") != tc.create || strings.Contains(text, "\x1b") {
				t.Fatalf("unexpected prompt: %q", text)
			}
			if tc.keys == "studio\n" {
				_, filtered, _ := strings.Cut(text, "Search: studio")
				if !strings.Contains(filtered, "Студия (studio)") || strings.Contains(filtered, "Acme") || strings.Contains(filtered, "●") {
					t.Fatalf("unexpected filtered list: %q", filtered)
				}
			}
		})
	}
}

func TestEditableProjectSlug(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"My Store", "\n", "my_store"},
		{"My Store", "custom\n", "custom"},
		{"My Store", "\x1b[D\x1b[Cs\n", "my_stores"},
		{"My Stores", "\x7f\n", "my_store"},
		{"Магазин", "shop\n", "shop"},
		{"Billing", "shop\n", "shop"},
	} {
		var prompt strings.Builder
		r := runner{ctx: t.Context(), in: strings.NewReader(tc.input), errOut: &prompt}
		slug, err := r.askProjectSlug(tc.name, Options{})
		if err != nil || slug != tc.want || strings.Contains(prompt.String(), "billing") || strings.Contains(prompt.String(), "my_store") != strings.HasPrefix(tc.name, "My Store") {
			t.Fatalf("%q + %q: slug = %q, err = %v, prompt = %q", tc.name, tc.input, slug, err, &prompt)
		}
	}
	var prompt strings.Builder
	r := runner{ctx: t.Context(), in: strings.NewReader(""), errOut: &prompt}
	if _, err := r.askProjectSlug("My Store", Options{}); err == nil {
		t.Fatal("EOF accepted suggested slug")
	}
}

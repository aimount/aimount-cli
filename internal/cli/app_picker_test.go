package cli

import (
	"strings"
	"testing"
)

func pickerItems() []any {
	acme := object{"id": "org_a", "name": "Acme Inc", "slug": "acme"}
	studio := object{"id": "org_b", "name": "Студия", "slug": "studio"}
	return []any{
		object{"id": "app_a", "name": "Store", "slug": "store", "organization_id": "org_a", "organization": acme},
		object{"id": "app_b", "name": "Online Store", "slug": "store", "organization_id": "org_b", "organization": studio},
		object{"id": "app_c", "name": "Help\nDesk\x1b", "slug": "support", "organization_id": "org_a", "organization": acme},
	}
}

func TestAppPickerSearch(t *testing.T) {
	for _, tc := range []struct {
		name, keys, id string
		create         bool
	}{
		{"organization name includes all apps", "INC\x1b[B\n", "app_c", false},
		{"organization slug", "studio\n", "app_b", true},
		{"organization unicode backspace", "СТЮ\x7fУ\n", "app_b", false},
		{"app name", "online\n", "app_b", true},
		{"app slug", "supp\n", "app_c", false},
		{"no match cannot create", "zz\n\x15supp\n", "app_c", true},
		{"up without creation", "\x1b[A\n", "app_b", false},
		{"explicit creation", "\x1b[A\n", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prompt strings.Builder
			r := runner{ctx: t.Context(), in: strings.NewReader(tc.keys), errOut: &prompt}
			chosen, err := r.pickApp(pickerItems(), tc.create, "app_a", Options{})
			if err != nil || str(chosen["id"]) != tc.id {
				t.Fatalf("choice = %v, err = %v", chosen, err)
			}
			text := prompt.String()
			if !strings.Contains(text, "❯ ● store") || strings.Contains(text, "+ Create App") != tc.create || strings.Contains(text, "\x1b") {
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

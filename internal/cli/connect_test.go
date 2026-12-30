package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const testAppID = "app_0123456789ABCDEF"

func TestDotenvMerge(t *testing.T) {
	input := "# comment\r\nexport OTHER='a # b'\r\nAIMOUNT_API_KEY = \"\" # private\r\nAIMOUNT_APP_ID='" + testAppID + "'"
	d, err := parseDotenv(input, testAppID)
	if err != nil {
		t.Fatal(err)
	}
	got := d.merge(map[string]string{apiKeyVar: "key", appIDVar: "other", webhookVar: "hook"})
	if got != strings.Replace(input, `""`, "key", 1)+"\r\nAIMOUNT_WEBHOOK_SECRET=hook\r\n" {
		t.Fatal("lost formatting or replaced a value")
	}
	for _, bad := range []string{"AIMOUNT_APP_ID=other", "AIMOUNT_API_KEY=secret", "AIMOUNT_WEBHOOK_SECRET=secret", "export AIMOUNT_APP_ID=\nAIMOUNT_APP_ID=", "OTHER=a\nOTHER=b", "OTHER=\"unfinished", "AIMOUNT_WEBHOOK_SECRET=$SOME_SECRET", "NOT AN ASSIGNMENT", "AIMOUNT_API_KEY=\x00", "AIMOUNT_API_KEY=' '", "OTHER=one\rAIMOUNT_API_KEY=", "AIMOUNT_APP_ID=\nOTHER=`cmd`"} {
		if _, err := parseDotenv(bad, testAppID); err == nil {
			t.Error("ambiguous dotenv accepted")
		}
	}
}

func TestDotenvRejectsConcurrentEditAndUnsafeTarget(t *testing.T) {
	for _, tc := range []string{"changed", "replaced", "symlink", "hardlink", "read-only", "locked", "missing"} {
		t.Run(tc, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), ".env.local")
			write := func(value string) {
				if err := os.WriteFile(file, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc != "missing" {
				write("OTHER=first\n")
			}
			switch tc {
			case "symlink":
				if err := os.Symlink(file, file+".link"); err != nil {
					t.Fatal(err)
				}
				file += ".link"
			case "hardlink":
				if err := os.Link(file, file+".link"); err != nil {
					t.Fatal(err)
				}
			case "read-only":
				if err := os.Chmod(file, 0400); err != nil {
					t.Fatal(err)
				}
			}
			r := runner{ctx: t.Context()}
			o := Options{SecretFile: file}
			d, err := r.destination(o, true)
			if tc == "symlink" || tc == "hardlink" || tc == "read-only" {
				if err == nil {
					d.close()
					t.Fatal("unsafe target accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer d.close()
			if tc == "locked" {
				if other, err := r.destination(o, true); err == nil {
					other.close()
					t.Fatal("concurrent writer accepted")
				}
				return
			}
			if tc == "replaced" {
				if err := os.Rename(file, file+".old"); err != nil {
					t.Fatal(err)
				}
			}
			write("OTHER=final\n")
			if d.publish(r.ctx, "secret") {
				t.Fatal("overwrote a concurrent edit")
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != "OTHER=final\n" {
				t.Fatal("lost concurrent edit")
			}
		})
	}
}

func TestStandaloneCredentialLocksBeforeIssuing(t *testing.T) {
	var posts atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusConflict)
	}))
	defer s.Close()
	r := runner{ctx: t.Context(), errOut: io.Discard}
	o := Options{Command: apiKeys, Args: []string{"create"}, NonInteractive: true, CredentialName: "second", SecretFile: filepath.Join(t.TempDir(), "key")}
	first, err := r.destination(o, false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.close()
	if _, err := r.manageAppCredentials(newClient(s.URL, "fake"), o, "prj", testAppID); err == nil || posts.Load() != 0 {
		t.Fatal("competing create reached issuance")
	}
}

func TestInteractiveCredentialConflictAndRevoke(t *testing.T) {
	const id = "0000000000000001"
	const meta = `{"id":"` + id + `","name":"Second name","created_at":"2026-11-02T00:00:00Z"}`
	value := "whsec_" + strings.Repeat("B", 42) + "A"
	var posts, deletes atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case "POST":
			if posts.Add(1) == 1 {
				w.WriteHeader(409)
				io.WriteString(w, `{"error":{"code":"credential_name_conflict","details":{"credential_id":"`+id+`"}}}`)
				return
			}
			if b, _ := io.ReadAll(req.Body); string(b) != `{"name":"Second name"}` {
				t.Error("wrong replacement name")
			}
			w.WriteHeader(201)
			io.WriteString(w, strings.TrimSuffix(meta, "}")+`,"secret":"`+value+`"}`)
		case "GET":
			io.WriteString(w, `{"items":[`+meta+`]}`)
		case "DELETE":
			if !strings.HasSuffix(req.URL.Path, "/"+id) {
				t.Error("wrong ID")
			}
			deletes.Add(1)
			w.WriteHeader(204)
		}
	}))
	defer s.Close()
	var prompts bytes.Buffer
	r := runner{ctx: t.Context(), in: strings.NewReader("First name\nSecond name\n1\nn\n1\ny\n"), errOut: &prompts}
	client := newClient(s.URL, "fake")
	o := Options{Command: webhookSecrets, Args: []string{"create"}, SecretFile: filepath.Join(t.TempDir(), "secret")}
	if _, err := r.manageAppCredentials(client, o, "prj", testAppID); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(o.SecretFile); err != nil || string(b) != value || posts.Load() != 2 {
		t.Fatal("conflict did not offer manual replacement")
	}
	o.Args = []string{"revoke"}
	prompts.Reset()
	if _, err := r.manageAppCredentials(client, o, "prj", testAppID); err == nil || deletes.Load() != 0 {
		t.Fatal("decline mutated")
	}
	if !strings.Contains(prompts.String(), "for App "+testAppID+"?") {
		t.Fatal("missing revoke target")
	}
	if _, err := r.manageAppCredentials(client, o, "prj", testAppID); err != nil || deletes.Load() != 1 {
		t.Fatal("confirmed selection not revoked")
	}
	if strings.Contains(prompts.String(), value) || !strings.Contains(prompts.String(), testAppID) || !strings.Contains(prompts.String(), "Second name") || !strings.Contains(prompts.String(), id) {
		t.Fatal("unsafe or ambiguous prompts")
	}
}

func TestDeliveryFallbackOnlySendsNewSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recovered")
	input := "y\n"
	if clipboard(nil) != nil {
		input += "n\n"
	}
	var prompts bytes.Buffer
	r := runner{ctx: t.Context(), in: strings.NewReader(input + path + "\n"), errOut: &prompts}
	d := &destination{copyCommand: []string{"/usr/bin/false"}}
	if r.deliver(Options{}, d, "UNRELATED=private\nNEW=value", "NEW=value") == "" {
		t.Fatal("fallback failed")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "NEW=value" || strings.Contains(prompts.String(), "NEW=") {
		t.Fatal("fallback exposed unrelated data")
	}
}

func TestDeliveryFallbackInSameDirectory(t *testing.T) {
	dir := t.TempDir()
	first, next := filepath.Join(dir, "first"), filepath.Join(dir, "next")
	r := runner{ctx: t.Context(), in: strings.NewReader("y\n" + next + "\n"), env: map[string]string{"SSH_TTY": "test"}, errOut: io.Discard}
	o := Options{SecretFile: first}
	d, err := r.destination(o, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if err := os.WriteFile(first, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if r.deliver(o, d, "synthetic", "synthetic") != "new file" {
		t.Fatal("fallback blocked by original directory lock")
	}
	for file, want := range map[string]string{first: "other", next: "synthetic"} {
		if data, err := os.ReadFile(file); err != nil || string(data) != want {
			t.Fatal("incorrect fallback delivery", err)
		}
	}
}

func TestClipboardRequiresFreshConsentEvenWithYes(t *testing.T) {
	const id = "0000000000000001"
	const name = "Existing backend"
	const base = "/v1/management/apps/" + testAppID + "/environments/env_0000000000000001"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "GET" || req.URL.Path != base+"/keys" {
			t.Error("issued before explicit clipboard approval")
			w.WriteHeader(400)
			return
		}
		io.WriteString(w, `{"environment_id":"env_0000000000000001","items":[{"id":"`+id+`","name":"`+name+`","app_id":"`+testAppID+`","created_at":"2026-11-02T00:00:00Z"}],"next_cursor":null}`)
	}))
	defer s.Close()
	var prompts bytes.Buffer
	r := runner{ctx: t.Context(), in: strings.NewReader("\n"), errOut: &prompts}
	err := r.confirmClipboardKey(newClient(s.URL, "fake"), Options{Yes: true}, "env_0000000000000001", testAppID)
	if err == nil || !strings.Contains(prompts.String(), name) || !strings.Contains(prompts.String(), id) || !strings.Contains(prompts.String(), "[y/N]") {
		t.Fatal("clipboard did not require explicit consent")
	}
}

func TestClipboardHelperReceivesOnlyStdin(t *testing.T) {
	t.Setenv("AIMOUNT_ACCESS_TOKEN", "private")
	d := &destination{copyCommand: []string{"/bin/sh", "-c", `test -z "$AIMOUNT_ACCESS_TOKEN" && test "$#" -eq 0 && read -r line && test "$line" = 'synthetic'`}}
	if !d.publish(t.Context(), "synthetic\n") {
		t.Fatal("clipboard helper did not receive data safely")
	}
}

func TestConnectReportsPartialRefusalAndBothDeliveryFailures(t *testing.T) {
	for _, delivery := range []string{"file", ""} {
		result := object{"app_id": testAppID, "api_key_id": "0000000000000001", "delivery": delivery}
		err := connectionFailure(result, &APIError{Status: 409, Code: "credential_name_conflict", CredentialID: "0000000000000002"}).(*CommandError)
		if result["credential_id"] != "0000000000000002" || result["webhook_error"] != "credential_name_conflict" || !strings.Contains(err.Message, "0000000000000001") || !strings.Contains(err.Message, "0000000000000002") {
			t.Fatal("partial failure lost credential IDs")
		}
		if delivery == "" && err.Code != "credential_file_unconfirmed" || delivery != "" && (err.Code != "credential_name_conflict" || err.Exit != 2) {
			t.Fatal("wrong primary outcome")
		}
	}
}

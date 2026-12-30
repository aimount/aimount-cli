package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOperationObservation(t *testing.T) {
	const id = "mop_0123456789ABCDEF"
	var reads atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Idempotency-Key") != "" {
			t.Error("observer attempted mutation")
		}
		switch r.URL.RequestURI() {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v1/management/operations/" + id:
			state := "awaiting_approval"
			switch reads.Add(1) {
			case 3:
				state = "succeeded"
			case 4:
				cancel()
			}
			fmt.Fprintf(w, `{"id":"%s","action":"create_invitation","organization_id":"org_0123456789ABCDEF","status":"%s","approval_url":"https://console.example.test/operations/%s","expires_at":"2031-02-01T10:00:00Z","invitation_url":"private-marker"}`, id, state, id)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	for i, action := range []string{"status", "wait", "wait", "wait"} {
		var out bytes.Buffer
		c := t.Context()
		if i == 2 {
			c = ctx
		}
		args := []string{"operation", action, id, "--json"}
		if i == 3 {
			args[2] = "../approve"
		}
		code := Main(c, args, map[string]string{"AIMOUNT_API_URL": server.URL, "AIMOUNT_ACCESS_TOKEN": "synthetic", "HOME": t.TempDir()}, os.Stdin, &out, &out)
		if (code == 0) != (i < 2) || strings.Contains(out.String(), "private-marker") || i == 0 && (!strings.Contains(out.String(), "awaiting_approval") || reads.Load() != 1) || i == 1 && !strings.Contains(out.String(), "succeeded") {
			t.Fatal("wrong operation observation", i, code, reads.Load())
		}
	}
	if reads.Load() != 4 {
		t.Fatal("unexpected number of reads", reads.Load())
	}
}

func TestAutomationDelivery(t *testing.T) {
	const id = "aut_0123456789ABCDEF"
	const env = "env_0123456789ABCDEF"
	const app = "app_0123456789ABCDEF"
	const org = "org_0123456789ABCDEF"
	const base = "/v1/management/apps/" + app + "/environments/" + env + "/automation-tokens"
	secret := "aim_" + id + "_" + strings.Repeat("a", 43)
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat","management":{"resources":{"automation_tokens":true}}}}`)
		case "GET /v1/management/apps/" + app:
			io.WriteString(w, `{"id":"`+app+`","name":"Shop","slug":"shop","type":"assistant","organization_id":"`+org+`","status":"active"}`)
		case "GET /v1/management/organizations/" + org:
			io.WriteString(w, `{"id":"`+org+`","name":"Acme","slug":"acme"}`)
		case "GET /v1/management/apps/" + app + "/environments/resolve?slug=stage":
			io.WriteString(w, `{"id":"`+env+`","app_id":"`+app+`","slug":"stage","type":"development"}`)
		case "POST " + base:
			data, _ := io.ReadAll(r.Body)
			if r.Header.Get("Idempotency-Key") == "" || !bytes.Contains(data, []byte(`"storages":"write"`)) || bytes.Contains(data, []byte("provider_credentials")) {
				t.Error("wrong deployment grants")
			}
			if writes.Add(1) > 1 {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(201)
			io.WriteString(w, `{"token":{"id":"`+id+`","environment_id":"`+env+`","version":1,"display_name":"CI","status":"active","resources":{},"future":"private-marker"},"access_token":"`+secret+`"}`)
		default:
			t.Error(r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	root := t.TempDir()
	for i, name := range []string{"token", "token", "lost"} {
		var out bytes.Buffer
		dst := filepath.Join(root, name)
		code := Main(t.Context(), []string{"automation-token", "create", "--dir", root, "--name", "CI", "--app", "id:" + app, "--env", "stage", "--out", dst, "--yes", "--json"}, map[string]string{"AIMOUNT_API_URL": server.URL, "AIMOUNT_ACCESS_TOKEN": "synthetic", "HOME": root}, os.Stdin, &out, &out)
		if (code == 0) != (i == 0) || strings.Contains(out.String(), secret) || strings.Contains(out.String(), "private-marker") {
			t.Fatal("wrong delivery or unsafe response", i, code)
		}
		if i == 0 {
			data, err := os.ReadFile(dst)
			st, _ := os.Stat(dst)
			if err != nil || strings.TrimSpace(string(data)) != secret || st.Mode().Perm() != 0600 {
				t.Fatal("missing private file", err)
			}
		}
		if i == 2 {
			if _, err := os.Stat(dst); !os.IsNotExist(err) || !strings.Contains(out.String(), "automation_outcome_unknown") {
				t.Fatal("lost issuance", err)
			}
		}
	}
	if writes.Load() != 2 {
		t.Fatal("repeated issuance or overwritten file")
	}
}

package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestStorageSlugCheckDoesNotChangeDocumentCreation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"document_id":"doc_0123456789ABCDEF"}`)
	}))
	defer srv.Close()
	path := managementBase + "apps/app_0123456789ABCDEF/environments/env_0123456789ABCDEF/storages/check/documents"
	v, err := newClient(srv.URL, "fixture").request(t.Context(), "POST", path, `{}`, "reviewed")
	if err != nil || v["document_id"] != "doc_0123456789ABCDEF" {
		t.Fatal("created document reported as uncertain", err)
	}
}

func TestCheckStopEmptyAccepted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Idempotency-Recovery-Only") != "true" || !strings.HasSuffix(r.URL.Path, "/check/sessions/ses_0123456789ABCDEF/stop") {
			t.Error("unexpected stop")
		}
		w.WriteHeader(202)
	}))
	defer srv.Close()
	o, err := parseOptions([]string{"agent", "stop", "ses_0123456789ABCDEF", "--recover-key", "r1.1789214400000.550e8400-e29b-41d4-a716-446655440000"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	r := runner{ctx: t.Context(), errOut: io.Discard}
	v, err := r.agentCheck(newClient(srv.URL, "fixture"), o, object{"app": object{"id": "app_0123456789ABCDEF"}, "environment": object{"id": "env_0123456789ABCDEF"}})
	if err != nil || v["status"] != "stop_accepted" {
		t.Fatal(v, err)
	}
}

func TestCheckRecoveryCannotStartWork(t *testing.T) {
	var starts, sends, reads, lookups atomic.Int32
	var original atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/check/start"):
			starts.Add(1)
			io.WriteString(w, `{"id":"aimount:operator:usr_0123456789ABCDEF"}`)
			return
		case strings.HasSuffix(r.URL.Path, "/check/requests"):
			var body object
			if json.NewDecoder(r.Body).Decode(&body) != nil || obj(body["input"])["text"] != "test" {
				t.Error("unexpected Input")
			}
			if r.Header.Get("Idempotency-Recovery-Only") == "" {
				sends.Add(1)
				original.Store(r.Header.Get("Idempotency-Key"))
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close()
				return
			}
			if r.Header.Get("Idempotency-Recovery-Only") != "true" || original.Load() != r.Header.Get("Idempotency-Key") {
				t.Error("incorrect recovery")
			}
			if lookups.Add(1) == 1 {
				w.WriteHeader(409)
				io.WriteString(w, `{"error":{"code":"check_receipt_unavailable","message":"Conflict"}}`)
				return
			}
			w.WriteHeader(202)
			io.WriteString(w, `{"id":"req_0123456789ABCDEF","session_id":"ses_0123456789ABCDEF","agent":"main","mode":"quick","status":"running"}`)
			return
		case strings.HasSuffix(r.URL.Path, "/check/requests/req_0123456789ABCDEF") && r.Method == "GET":
			reads.Add(1)
		default:
			t.Error("unexpected operation")
			w.WriteHeader(400)
			return
		}
		io.WriteString(w, `{"id":"req_0123456789ABCDEF","session_id":"ses_0123456789ABCDEF","agent":"main","mode":"quick","status":"completed","response":{"text":"answer"},"secret":"ignored"}`)
	}))
	defer srv.Close()
	r := runner{ctx: t.Context(), errOut: io.Discard}
	client := newClient(srv.URL, "fixture")
	args := []string{"agent", "test", "main", "--text", "test", "--mode", "quick"}
	target := object{"app": object{"id": "app_0123456789ABCDEF"}, "environment": object{"id": "env_0123456789ABCDEF"}}
	run := func(extra ...string) (object, error) {
		o, err := parseOptions(append(args, extra...), nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return r.agentCheck(client, o, target)
	}
	if _, err := run(); err == nil || starts.Load() != 0 {
		t.Fatal("started before consent")
	}
	_, err := run("--yes")
	var problem *CommandError
	if !errors.As(err, &problem) || problem.Code != "check_unconfirmed" || sends.Load() != 1 || problem.Details["key"] != original.Load() {
		t.Fatal("missing recovery key", err)
	}
	_, err = run("--recover-key", str(problem.Details["key"]))
	if !errors.As(err, &problem) || problem.Code != "check_unconfirmed" || problem.Details["key"] != original.Load() {
		t.Fatal("missing receipt must preserve the recovery key", err)
	}
	v, err := run("--recover-key", str(problem.Details["key"]))
	if err != nil || v["text"] != "answer" || v["secret"] != nil || starts.Load() != 1 || sends.Load() != 1 || reads.Load() != 1 {
		t.Fatal("recovery dispatched or repeated", v, err)
	}
}

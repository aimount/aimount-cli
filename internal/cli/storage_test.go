package cli

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const storageID = "sto_0123456789ABCDEF"
const storageEnv = "env_0123456789ABCDEF"
const storageApp = "app_0123456789ABCDEF"
const storageRoot = managementBase + "apps/" + storageApp + "/environments/" + storageEnv + "/storages"

func storageCLI(t *testing.T, handle http.HandlerFunc) func(bool, ...string) string {
	t.Helper()
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("wrong authorization")
		}
		switch r.URL.Path {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat","management":{"resources":{"documents":"full","storages":"full"}}}}`)
		case managementBase + "organizations/org_0123456789ABCDEF":
			io.WriteString(w, `{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"}`)
		case managementBase + "apps/" + storageApp:
			io.WriteString(w, `{"id":"app_0123456789ABCDEF","name":"Shop","slug":"shop","type":"assistant","organization_id":"org_0123456789ABCDEF","status":"active"}`)
		case managementBase + "apps/" + storageApp + "/environments/resolve":
			if r.URL.Query().Get("slug") != "qa" {
				t.Error("missing explicit Environment")
			}
			io.WriteString(w, `{"app_id":"app_0123456789ABCDEF","id":"env_0123456789ABCDEF","slug":"qa","type":"development"}`)
		default:
			handle(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return func(ok bool, args ...string) string {
		t.Helper()
		var out, diag strings.Builder
		code := Main(t.Context(), append([]string{"storage", "--app", "id:" + storageApp, "--env", "qa", "--json", "--dir", dir}, args...), map[string]string{"AIMOUNT_API_URL": srv.URL, "AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &diag)
		if (code == 0) != ok || strings.Contains(out.String()+diag.String(), "hidden-extra") || strings.Count(out.String(), "\n") != 1 {
			t.Fatal(args, code, out.String(), diag.String())
		}
		return out.String()
	}
}

func storageDoc(n int, path, body string) object {
	return object{"storage_id": storageID, "id": fmt.Sprintf("doc_%016d", n), "etag": fmt.Sprintf(`"v%d"`, n), "path": path, "published": object{"status": "ready", "id": fmt.Sprintf("kvr_%016d", n), "filename": "file.md", "media_type": "text/markdown", "byte_size": len(body), "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(body))), "future": "hidden-extra"}}
}

func storagePage(w http.ResponseWriter, level string, cursor any, items ...object) {
	if items == nil {
		items = []object{}
	}
	io.WriteString(w, wire(object{"items": items, "next_cursor": cursor, "document_level": level, "storage_id": storageID, "storage_etag": `"reviewed"`, "future": "hidden-extra"}))
}

func TestStorageSync(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.md": "same", "api/b.txt": "new", "c.txt": "changed"})
	var writes []string
	level := "full"
	broken, timeout := false, false
	run := storageCLI(t, func(w http.ResponseWriter, r *http.Request) {
		const base = storageRoot + "/docs/documents"
		if r.Method == "GET" {
			if r.URL.Path != base || r.URL.Query().Get("prefix") != "faq/" {
				t.Error(r.URL)
				w.WriteHeader(404)
				return
			}
			if r.URL.Query().Get("cursor") == "" {
				storagePage(w, level, "p2", storageDoc(1, "faq/a.md", "same"), storageDoc(2, "faq/c.txt", "old"))
				return
			}
			if broken {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":{"code":"unavailable"}}`)
				return
			}
			storagePage(w, level, nil, storageDoc(3, "faq/manual.txt", "manual"))
			return
		}
		body, _ := io.ReadAll(r.Body)
		writes = append(writes, r.Method+" "+r.URL.Path)
		if r.Method != "PUT" && !strings.HasPrefix(r.Header.Get("Idempotency-Key"), "a2.") {
			t.Error("operation key")
		}
		switch r.Method {
		case "POST":
			n, tag, p := 4, `"reviewed"`, "faq/api/b.txt"
			if r.URL.Path == base+"/doc_0000000000000002/versions" {
				n, tag, p = 2, `"v2"`, "faq/c.txt"
			}
			if r.Header.Get("If-Match") != tag || !strings.Contains(string(body), p) {
				t.Error("wrong allocation", r.URL, string(body))
			}
			w.WriteHeader(201)
			io.WriteString(w, wire(object{"storage_id": storageID, "document_id": fmt.Sprintf("doc_%016d", n), "version_id": fmt.Sprintf("kvr_%016d", n+10), "etag": `"ack"`}))
		case "PUT":
			if r.Header.Get("Content-Type") != "application/octet-stream" || r.Header.Get("If-Match") != "" || r.Header.Get("Idempotency-Key") != "" {
				t.Error("transfer headers")
			}
			if string(body) == "changed" && timeout {
				w.WriteHeader(504)
				return
			}
			w.WriteHeader(202)
		case "DELETE":
			if r.URL.Query().Get("path") != "faq/manual.txt" || r.Header.Get("If-Match") != `"v3"` {
				t.Error("wrong prune")
			}
			w.WriteHeader(204)
		default:
			t.Error(r.Method)
		}
	})
	args := []string{"sync", "docs", dir, "--prefix", "faq/", "--prune", "--yes"}
	if got := run(true, append(args, "--dry-run")...); !strings.Contains(got, "faq/manual.txt") || !strings.Contains(got, "faq/api/b.txt") || !strings.Contains(got, "unchanged") {
		t.Fatal(got)
	}
	broken = true
	run(false, args...)
	broken = false
	level = "write"
	run(false, args...)
	level = "full"
	if len(writes) != 0 {
		t.Fatal("unsafe partial plan", writes)
	}
	timeout = true
	if got := run(false, args...); len(writes) != 4 || !strings.Contains(got, "uncertain") || !strings.Contains(got, "remaining") || !strings.Contains(got, "transferred") {
		t.Fatal(writes, got)
	}
	timeout = false
	writes = nil
	if got := run(true, args...); len(writes) != 5 || !strings.HasPrefix(writes[4], "DELETE ") || !strings.Contains(got, "transferred") {
		t.Fatal(writes, got)
	}
	writes = nil
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	run(false, args...)
	if len(writes) != 0 {
		t.Fatal("followed symlink or pruned", writes)
	}
}

func TestStorageMutationsRequireReview(t *testing.T) {
	var deletes int
	blocked := true
	run := storageCLI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + storageRoot + "/docs/impact":
			w.Header().Set("ETag", `"reviewed"`)
			io.WriteString(w, wire(object{"environment_id": storageEnv, "id": storageID, "blocked": blocked, "document_count": 4, "agents": []string{"sales"}, "hidden": false, "plans": []string{}, "quotas": []string{}}))
		case "DELETE " + storageRoot + "/docs":
			if r.Header.Get("If-Match") != `"reviewed"` || r.Header.Get("Idempotency-Key") == "" {
				t.Error("missing precondition")
			}
			deletes++
			w.WriteHeader(204)
		case "GET " + storageRoot + "/docs/documents":
			storagePage(w, "full", nil, storageDoc(1, r.URL.Query().Get("path"), "same"))
		default:
			t.Error(r.URL)
			w.WriteHeader(404)
		}
	})
	if got := run(false, "delete", "docs", "--yes"); !strings.Contains(got, "sales") || !strings.Contains(got, `"document_count":4`) {
		t.Fatal(got)
	}
	blocked = false
	if got := run(false, "delete", "docs"); !strings.Contains(got, `"document_count":4`) {
		t.Fatal("no review in noninteractive mode", got)
	}
	run(false, "mv", "docs", "a.md", "b.md", "--yes")
	run(false, "mv", "docs", "a.md", "b.md", "--yes", "--overwrite")
	run(false, "rm", "docs", "../a.md", "--yes")
	run(true, "delete", "docs", "--yes")
	if deletes != 1 {
		t.Fatal(deletes)
	}
}

func TestStorageRead(t *testing.T) {
	const path = "faq/One + %2F.md"
	run := storageCLI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case storageRoot, storageRoot + "/docs":
			v := object{"id": storageID, "environment_id": storageEnv, "slug": "docs", "configuration": object{"name": "Guide", "enabled": true, "future": "hidden-extra"}, "revision": 2}
			if r.URL.Path == storageRoot {
				v = object{"items": []object{v}, "next_cursor": nil}
			}
			io.WriteString(w, wire(v))
		case storageRoot + "/docs/documents":
			q := r.URL.Query()
			switch {
			case q.Get("path") == path:
				storagePage(w, "read", nil, storageDoc(1, path, "exact"))
			case q.Get("prefix") != "faq/":
				t.Error("lost folder", q)
			case q.Get("cursor") == "":
				storagePage(w, "read", "next+", storageDoc(1, path, "exact"))
			case q.Get("cursor") == "next+":
				storagePage(w, "read", nil, storageDoc(2, "faq/api/internal.md", "other"))
			default:
				t.Error(q)
			}
		case storageRoot + "/docs/documents/doc_0000000000000001/versions/kvr_0000000000000001/content":
			io.WriteString(w, "exact")
		case storageRoot + "/docs/search":
			if r.Method != "POST" || r.Header.Get("Idempotency-Key") != "" {
				t.Error("search must be read-only")
			}
			io.WriteString(w, `{"items":[{"storage_id":"sto_0123456789ABCDEF","document_id":"doc_0000000000000001","version_id":"kvr_0000000000000001","chunk_id":"kch_0000000000000001","text":"found","path":"faq/start.md","future":"hidden-extra"}]}`)
		default:
			t.Error(r.URL)
			w.WriteHeader(404)
		}
	})
	for _, args := range [][]string{{"list"}, {"info", "docs"}, {"info", "docs", path}, {"search", "docs", "where?"}} {
		if !strings.Contains(run(true, args...), storageID) {
			t.Fatal(args)
		}
	}
	if got := run(true, "ls", "docs", "faq"); !strings.Contains(got, "faq/api/") || !strings.Contains(got, path) || strings.Contains(got, "internal.md") {
		t.Fatal(got)
	}
	out := filepath.Join(t.TempDir(), "target")
	if got := run(true, "download", "docs", path, "--out", out); strings.Contains(got, "exact") {
		t.Fatal("binary in envelope")
	}
	if raw, err := os.ReadFile(out); err != nil || string(raw) != "exact" {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	run(false, "download", "docs", path, "--out", out, "--yes")
	if raw, err := os.ReadFile(out); err != nil || string(raw) != "keep" {
		t.Fatal("overwrote local file")
	}
}

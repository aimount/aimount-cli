package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const documentLimit = 20 << 20

var documentDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validDocumentPath(p string) bool {
	return p != "." && len(p) <= 2048 && fs.ValidPath(p) && !strings.ContainsAny(p, "\x00\\") && !(len(p) > 1 && p[1] == ':' && (p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z'))
}

type documentListing struct {
	storage, tag, level string
	items               []object
}

func readDocument(v object, storage string) object {
	if v["storage_id"] != storage || !idValid(str(v["id"]), "doc") || !validDocumentPath(str(v["path"])) || !strongETag.MatchString(str(v["etag"])) {
		return nil
	}
	doc := fields(v, "id", "storage_id", "path", "etag")
	for _, k := range []string{"candidate", "published"} {
		if v[k] == nil {
			continue
		}
		x := obj(v[k])
		hash := str(x["sha256"])
		if _, ok := exactInt(x["byte_size"], documentLimit, 1); !ok || !idValid(str(x["id"]), "kvr") || str(x["status"]) == "" || x["sha256"] != nil && !documentDigest.MatchString(hash) || k == "published" && hash == "" {
			return nil
		}
		doc[k] = fields(x, "id", "status", "filename", "media_type", "byte_size", "sha256", "error_code", "retry_allowed", "retry_until", "ku", "required_capacity", "warnings", "created_at")
	}
	if rejected := obj(v["rejected"]); rejected != nil {
		doc["rejected"] = fields(rejected, "error_code", "ku", "required_capacity")
	}
	return doc
}

// Every page must describe the same Storage, selection and authority. Treat an
// incomplete listing as a failed read, never as an empty sync destination.
func (c *Client) documents(ctx context.Context, base, prefix, exact string) (documentListing, error) {
	var result documentListing
	invalid := &APIError{Status: 200, Code: "invalid_response"}
	q := url.Values{"limit": {"100"}}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if exact != "" {
		q.Set("path", exact)
	}
	seen := map[string]bool{}
	last := ""
	for {
		page, err := c.request(ctx, "GET", base+"/documents?"+q.Encode(), "", "")
		if err != nil {
			return documentListing{}, err
		}
		id, tag, level := str(page["storage_id"]), str(page["storage_etag"]), str(page["document_level"])
		items, ok := page["items"].([]any)
		cursor, valid := pageCursor(page)
		if !ok || len(items) > 100 || !valid || !idValid(id, "sto") || !strongETag.MatchString(tag) || !slices.Contains([]string{"read", "write", "full"}, level) || exact != "" && (len(items) > 1 || cursor != "") || cursor != "" && (len(items) == 0 || seen[cursor] || len(cursor) > 4096) {
			return documentListing{}, invalid
		}
		if result.storage != "" && (result.storage != id || result.tag != tag || result.level != level) {
			return documentListing{}, commandError("listing_changed", "Storage or access changed during listing; review again", 2)
		}
		result.storage, result.tag, result.level = id, tag, level
		for _, item := range items {
			doc := readDocument(obj(item), id)
			p := str(doc["path"])
			if doc == nil || p <= last || !strings.HasPrefix(p, prefix) || exact != "" && p != exact || seen[str(doc["id"])] || len(result.items) >= 100000 {
				return documentListing{}, invalid
			}
			seen[str(doc["id"])] = true
			last = p
			result.items = append(result.items, doc)
		}
		if cursor == "" {
			return result, nil
		}
		seen[cursor] = true
		q.Set("cursor", cursor)
	}
}

func storageConfig(m object, env string) object {
	cfg := obj(m["configuration"])
	_, enabled := cfg["enabled"].(bool)
	if _, ok := exactInt(m["revision"], math.MaxInt64, 1); !ok || !enabled || m["environment_id"] != env || !idValid(str(m["id"]), "sto") || !nameRE.MatchString(str(m["slug"])) || str(cfg["name"]) == "" {
		return nil
	}
	v := fields(m, "id", "slug", "environment_id", "revision", "created_at", "updated_at")
	v["configuration"] = fields(cfg, "name", "description", "enabled")
	return v
}

func (r *runner) storage(c *Client, o Options, target object) (object, error) {
	app, env := str(obj(target["app"])["id"]), str(obj(target["environment"])["id"])
	base := managementBase + "apps/" + app + "/environments/" + env + "/storages"
	result := object{"app_id": app, "environment_id": env}
	invalid := &APIError{Status: 200, Code: "invalid_response"}
	action := o.Args[0]
	if action == "list" {
		items, err := c.pages(r.ctx, base)
		if err != nil {
			return nil, err
		}
		for i, item := range items {
			items[i] = storageConfig(obj(item), env)
			if obj(items[i]) == nil {
				return nil, invalid
			}
		}
		result["items"] = items
		return result, nil
	}
	slug := o.Args[1]
	base += "/" + slug
	result["slug"] = slug
	switch action {
	case "sync", "upload", "mv", "rm", "delete":
		return r.writeStorage(c, o, base, target, result)
	}
	if action == "info" && len(o.Args) == 2 {
		m, err := c.request(r.ctx, "GET", base, "", "")
		if err != nil {
			return nil, err
		}
		cfg := storageConfig(m, env)
		if cfg == nil || cfg["slug"] != slug {
			return nil, invalid
		}
		result["storage"] = cfg
		return result, nil
	}
	if action == "search" {
		text := o.Args[2]
		if strings.TrimSpace(text) == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > 1024 {
			return nil, commandError("command_invalid", "Provide a search query of up to 1024 characters", 1)
		}
		m, err := c.request(r.ctx, "POST", base+"/search", wire(object{"query": text}), "")
		if err != nil {
			return nil, err
		}
		items, ok := m["items"].([]any)
		if !ok || len(items) > 20 {
			return nil, invalid
		}
		for i, item := range items {
			v := obj(item)
			if !idValid(str(v["storage_id"]), "sto") || !idValid(str(v["document_id"]), "doc") || !idValid(str(v["version_id"]), "kvr") || !idValid(str(v["chunk_id"]), "kch") || i > 0 && result["storage_id"] != v["storage_id"] || !validDocumentPath(str(v["path"])) {
				return nil, invalid
			}
			result["storage_id"] = v["storage_id"]
			items[i] = fields(v, "storage_id", "document_id", "version_id", "chunk_id", "path", "filename", "text", "location", "has_image")
		}
		result["items"] = items
		return result, nil
	}
	var prefix, exact string
	if len(o.Args) > 2 {
		if action == "ls" {
			prefix = strings.TrimSuffix(o.Args[2], "/") + "/"
		} else {
			exact = o.Args[2]
		}
		if !validDocumentPath(exact) && prefix == "" || prefix != "" && !validDocumentPath(strings.TrimSuffix(prefix, "/")) {
			return nil, commandError("invalid_path", "Use a relative Document path without dot, parent or empty segments", 1)
		}
	}
	page, err := c.documents(r.ctx, base, prefix, exact)
	if err != nil {
		return nil, err
	}
	result["storage_id"] = page.storage
	if action == "ls" {
		items := []any{}
		lastFolder := ""
		for _, doc := range page.items {
			name, _, folder := strings.Cut(strings.TrimPrefix(str(doc["path"]), prefix), "/")
			if !folder {
				items = append(items, doc)
			} else if name != lastFolder {
				items = append(items, object{"path": prefix + name + "/", "type": "folder"})
				lastFolder = name
			}
		}
		result["items"], result["prefix"] = items, prefix
		return result, nil
	}
	if len(page.items) == 0 {
		return nil, commandError("not_found", "Document not found at this path", 1)
	}
	doc := page.items[0]
	result["document"] = doc
	if action == "download" {
		out := o.DownloadTo
		if out == "" {
			out = path.Base(exact)
		}
		version := obj(doc["candidate"])
		if str(version["sha256"]) == "" {
			version = obj(doc["published"])
		}
		if version == nil {
			return nil, commandError("not_transferred", "No verified original is available", 1)
		}
		if err := c.downloadDocument(r.ctx, base+"/documents/"+str(doc["id"]), version, out); err != nil {
			return nil, err
		}
		result["file"], result["version_id"] = out, version["id"]
	}
	return result, nil
}

func (c *Client) downloadDocument(ctx context.Context, base string, v object, out string) error {
	var file destination
	defer file.close()
	if err := file.prepare(out, false); err != nil {
		return commandError("file_unavailable", "Choose a new --out file in a writable, user-owned directory", 1)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", c.API+base+"/versions/"+str(v["id"])+"/content", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	res, err := c.http.Do(req)
	if err != nil {
		return &APIError{Code: "transport_unavailable"}
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return &APIError{Status: res.StatusCode, Code: "download_failed"}
	}
	size, _ := exactInt(v["byte_size"], documentLimit, 1)
	data, err := io.ReadAll(io.LimitReader(res.Body, size+1))
	if err != nil || int64(len(data)) != size || fmt.Sprintf("%x", sha256.Sum256(data)) != v["sha256"] {
		return commandError("content_mismatch", "Download did not match the reviewed version", 1)
	}
	if !file.publish(ctx, string(data)) {
		return commandError("file_unavailable", "Could not save the verified original", 1)
	}
	return nil
}

func printStorage(out io.Writer, v object) {
	if actions, ok := v["actions"].([]object); ok {
		fmt.Fprintf(out, "Storage: %s  Folder: /%s\n", textValue(str(v["slug"])), textValue(str(v["prefix"])))
		for _, item := range actions {
			fmt.Fprintf(out, "%s  %s  %s", item["action"], textValue(str(item["path"])), item["status"])
			if dst := str(item["destination"]); dst != "" {
				fmt.Fprintf(out, " → %s", textValue(dst))
			}
			if x := obj(item["candidate"]); x != nil && item["status"] == "unchanged" {
				fmt.Fprintf(out, "  candidate: %s %s", textValue(str(x["status"])), textValue(str(x["error_code"])))
			}
			fmt.Fprintln(out)
		}
	}
	if n, ok := v["document_count"]; ok {
		fmt.Fprintf(out, "Storage: %s  Documents: %v  References: %s\n", textValue(str(v["slug"])), n, textValue(wire(v["references"])))
		if v["deleted"] == true {
			fmt.Fprintln(out, "Storage deleted.")
		}
	}
	printItem := func(item object) {
		if cfg := obj(item["configuration"]); cfg != nil {
			fmt.Fprintf(out, "%s  %s  enabled=%v\n", textValue(str(item["slug"])), textValue(str(cfg["name"])), cfg["enabled"])
			return
		}
		fmt.Fprint(out, textValue(str(item["path"])))
		for _, key := range []string{"published", "candidate", "rejected"} {
			if x := obj(item[key]); x != nil {
				fmt.Fprintf(out, "  %s: %s %s %s", key, textValue(str(x["id"])), textValue(str(x["status"])), textValue(str(x["error_code"])))
			}
		}
		if text := str(item["text"]); text != "" {
			fmt.Fprint(out, "  ", textValue(text))
		}
		fmt.Fprintln(out)
	}
	for _, key := range []string{"storage", "document"} {
		if item := obj(v[key]); item != nil {
			printItem(item)
		}
	}
	for _, item := range objects(v["items"]) {
		printItem(item)
	}
	if file := str(v["file"]); file != "" {
		fmt.Fprintln(out, "Saved", textValue(file))
	}
}

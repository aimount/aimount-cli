package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type documentFile struct {
	name, digest, media string
	size                int
}

func inspectDocument(root *os.Root, name string) (documentFile, []byte, error) {
	failure := commandError("file_unavailable", "Expected a readable regular file of 1 byte to 20 MiB: "+textValue(name), 1)
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > documentLimit {
		return documentFile{}, nil, failure
	}
	f, err := root.Open(name)
	if err != nil {
		return documentFile{}, nil, failure
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return documentFile{}, nil, failure
	}
	data, err := io.ReadAll(io.LimitReader(f, documentLimit+1))
	if err != nil || int64(len(data)) != info.Size() {
		return documentFile{}, nil, failure
	}
	media := map[string]string{".md": "text/markdown", ".markdown": "text/markdown", ".txt": "text/plain", ".pdf": "application/pdf", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document", ".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"}[strings.ToLower(filepath.Ext(name))]
	if media == "" || len(filepath.Base(name)) > 255 || strings.ContainsAny(name, "\r\n") {
		return documentFile{}, nil, commandError("unsupported_file", "Unsupported Document filename or format: "+textValue(name), 1)
	}
	return documentFile{name: name, digest: fmt.Sprintf("%x", sha256.Sum256(data)), media: media, size: len(data)}, data, nil
}

func localDocuments(ctx context.Context, root *os.Root, prefix string) (map[string]documentFile, error) {
	files := map[string]documentFile{}
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || entry.Type()&os.ModeSymlink != 0 {
			return commandError("unsafe_tree", "Cannot read directory or follow links: "+textValue(name), 1)
		}
		if entry.IsDir() {
			return nil
		}
		p := prefix + name
		if !validDocumentPath(p) || len(files) >= 100000 {
			return commandError("invalid_path", "Invalid or oversized Document tree", 1)
		}
		v, _, err := inspectDocument(root, name)
		if err != nil {
			return err
		}
		files[p] = v
		return nil
	})
	return files, err
}

func (r *runner) writeStorage(c *Client, o Options, base string, target, result object) (object, error) {
	action := o.Args[0]
	if action == "delete" {
		return r.deleteStorage(c, o, base, target, result)
	}
	var root *os.Root
	var prefix, exact string
	var err error
	files := map[string]documentFile{}
	badPath := commandError("invalid_path", "Expected a relative Document path without dot, parent or empty segments", 1)
	switch action {
	case "sync", "upload":
		dir := o.Args[2]
		if action == "upload" {
			dir = filepath.Dir(dir)
		}
		if info, e := os.Lstat(dir); e != nil || !info.IsDir() {
			return nil, commandError("unsafe_tree", "Expected a readable directory, not a link", 1)
		}
		root, err = os.OpenRoot(dir)
		if err != nil {
			return nil, commandError("file_unavailable", "Cannot open source directory", 1)
		}
		defer root.Close()
		if action == "sync" {
			if o.Folder != "" {
				p := strings.TrimSuffix(o.Folder, "/")
				if !validDocumentPath(p) {
					return nil, badPath
				}
				prefix = p + "/"
			}
			files, err = localDocuments(r.ctx, root, prefix)
			if err != nil {
				return nil, err
			}
		} else {
			name := filepath.Base(o.Args[2])
			exact = o.DocumentPath
			if exact == "" {
				exact = name
			}
			if !validDocumentPath(exact) {
				return nil, badPath
			}
			v, _, err := inspectDocument(root, name)
			if err != nil {
				return nil, err
			}
			files[exact] = v
		}
	case "mv", "rm":
		exact = o.Args[2]
		if !validDocumentPath(exact) || action == "mv" && (!validDocumentPath(o.Args[3]) || o.Args[3] == exact) {
			return nil, badPath
		}
	}
	page, err := c.documents(r.ctx, base, prefix, exact)
	if err != nil {
		return nil, err
	}
	result["storage_id"], result["prefix"], result["dry_run"] = page.storage, prefix, o.DryRun
	if action == "upload" && len(page.items) > 0 && !o.Overwrite {
		return nil, commandError("path_occupied", "Document exists; review it and use --overwrite to replace it", 2)
	}
	if (action == "rm" || action == "mv") && len(page.items) == 0 {
		return nil, commandError("not_found", "Document not found at this path", 1)
	}
	if action == "mv" {
		dest, err := c.documents(r.ctx, base, "", o.Args[3])
		if err != nil {
			return nil, err
		}
		if dest.storage != page.storage || len(dest.items) > 0 {
			return nil, commandError("path_occupied", "Destination occupied or Storage changed", 2)
		}
	}
	remote := map[string]object{}
	paths := map[string]bool{}
	for p := range files {
		paths[p] = true
	}
	for _, d := range page.items {
		p := str(d["path"])
		remote[p] = d
		paths[p] = true
	}
	var changes, removals []object
	plan := []object{}
	for _, p := range slices.Sorted(maps.Keys(paths)) {
		d := remote[p]
		file, local := files[p]
		item := object{"path": p, "status": "remaining"}
		if d != nil {
			item["document_id"] = d["id"]
			for _, key := range []string{"candidate", "published", "rejected"} {
				if d[key] != nil {
					item[key] = d[key]
				}
			}
		}
		switch {
		case action == "mv":
			item["action"], item["destination"] = "move", o.Args[3]
		case action == "rm" || !local && o.Prune:
			item["action"] = "delete"
		case !local:
			item["action"], item["status"] = "retain", "retained"
		case d == nil:
			item["action"] = "create"
		default:
			version := obj(d["candidate"])
			if str(version["sha256"]) == "" {
				version = obj(d["published"])
			}
			if version["sha256"] == file.digest {
				item["action"], item["status"] = "skip", "unchanged"
			} else {
				item["action"] = "replace"
			}
		}
		plan = append(plan, item)
		if item["action"] == "delete" {
			removals = append(removals, item)
		} else if item["status"] == "remaining" {
			changes = append(changes, item)
		}
	}
	result["actions"] = plan
	if o.DryRun || len(changes)+len(removals) == 0 {
		return result, nil
	}
	if page.level == "read" || (o.Prune || len(removals) > 0) && page.level != "full" {
		return nil, &CommandError{Code: "permission_denied", Message: "Document writes require write access; removal and prune require full access", Exit: 1, Details: result}
	}
	if err := r.confirmStorage(o, target, result, "Apply these Document changes?"); err != nil {
		return nil, err
	}
	checkTree := func() error {
		if action != "sync" {
			return nil
		}
		now, err := localDocuments(r.ctx, root, prefix)
		if err != nil {
			return err
		}
		if !maps.Equal(files, now) {
			return commandError("source_changed", "Local files changed after review", 2)
		}
		return nil
	}
	if err := checkTree(); err != nil {
		return nil, err
	}
	for _, batch := range [][]object{changes, removals} {
		if len(batch) == 0 {
			continue
		}
		if batch[0]["action"] == "delete" && len(changes) > 0 {
			if err := checkTree(); err != nil {
				return nil, &CommandError{Code: "source_changed", Message: "Local tree changed; prune stopped", Exit: 2, Details: result}
			}
		}
		for _, item := range batch {
			p := str(item["path"])
			if err := c.applyDocument(r.ctx, root, base, page, remote[p], files[p], item); err != nil {
				item["status"] = "failed"
				code, exit := "document_failed", 1
				var api *APIError
				if errors.As(err, &api) {
					code = api.Code
					if api.Unknown {
						item["status"] = "uncertain"
					} else if api.Status == 409 || api.Status == 412 {
						exit = 2
					}
				}
				if o.Output != "json" {
					printStorage(r.errOut, result)
				}
				return nil, &CommandError{Code: code, Exit: exit, Message: "Stopped at " + textValue(p) + ": " + err.Error() + ". Inspect remote state before resuming.", Details: result}
			}
		}
	}
	return result, nil
}

func (c *Client) applyDocument(ctx context.Context, root *os.Root, base string, page documentListing, doc object, file documentFile, item object) error {
	ms, err := c.serverTime()
	if err != nil {
		return err
	}
	key := fmt.Sprintf("a2.%d.%s", ms, uuid())
	path := str(item["path"])
	collection := base + "/documents"
	endpoint, tag := collection, page.tag
	if doc != nil {
		endpoint += "/" + str(doc["id"])
		tag = str(doc["etag"])
	}
	if item["action"] == "delete" {
		_, err := c.requestWithTag(ctx, "DELETE", endpoint+"?path="+url.QueryEscape(path), "", key, tag)
		if err == nil {
			item["status"] = "deleted"
		}
		return err
	}
	body := object{"path": path}
	var data []byte
	if item["action"] == "move" {
		endpoint += "/move"
		body["destination"] = item["destination"]
	} else {
		var current documentFile
		current, data, err = inspectDocument(root, file.name)
		if err != nil || current != file {
			return commandError("source_changed", "Local file changed", 2)
		}
		if doc != nil {
			endpoint += "/versions"
		}
		body["filename"], body["media_type"], body["byte_size"], body["sha256"] = filepath.Base(file.name), file.media, file.size, file.digest
	}
	ack, err := c.requestWithTag(ctx, "POST", endpoint, wire(body), key, tag)
	if err != nil {
		return err
	}
	id, version := str(ack["document_id"]), str(ack["version_id"])
	invalid := &APIError{Code: "invalid_response", Unknown: true}
	if ack["storage_id"] != page.storage || !idValid(id, "doc") || doc != nil && id != doc["id"] || !strongETag.MatchString(str(ack["etag"])) {
		return invalid
	}
	if item["action"] == "move" {
		item["status"] = "moved"
		return nil
	}
	if !idValid(version, "kvr") {
		return invalid
	}
	item["document_id"], item["version_id"] = id, version
	if ack["unchanged"] == true {
		if doc == nil {
			return invalid
		}
		item["status"] = "unchanged"
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, "PUT", c.API+collection+"/"+id+"/versions/"+version+"/content", bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := c.http.Do(req)
	if err != nil {
		return &APIError{Code: "transfer_failed", Unknown: true}
	}
	defer res.Body.Close()
	if res.StatusCode != 202 {
		return &APIError{Code: "transfer_failed", Status: res.StatusCode, Unknown: res.StatusCode >= 500 || res.StatusCode == 408 || res.StatusCode < 300}
	}
	item["status"] = "transferred"
	return nil
}

func (r *runner) deleteStorage(c *Client, o Options, base string, target, result object) (object, error) {
	impact, err := c.request(r.ctx, "GET", base+"/impact", "", "")
	if err != nil {
		return nil, err
	}
	count, ok := exactInt(impact["document_count"], 1<<53-1, 0)
	blocked, known := impact["blocked"].(bool)
	if _, present := impact["document_count"]; !present {
		return nil, commandError("permission_denied", "Storage deletion requires full Storage access", 1)
	}
	if !ok || !known || impact["environment_id"] != result["environment_id"] || !idValid(str(impact["id"]), "sto") {
		return nil, &APIError{Status: 200, Code: "invalid_response"}
	}
	result["storage_id"], result["document_count"], result["references"] = impact["id"], count, fields(impact, "agents", "plans", "quotas", "hidden")
	if blocked {
		if o.Output != "json" {
			printStorage(r.errOut, result)
		}
		return nil, &CommandError{Code: "storage_in_use", Exit: 2, Message: "Remove Storage references before deletion", Details: result}
	}
	if err := r.confirmStorage(o, target, result, "Permanently delete this Storage and all its Documents?"); err != nil {
		return nil, err
	}
	if _, err = c.requestWithTag(r.ctx, "DELETE", base, "", uuid(), str(impact["etag"])); err != nil {
		return nil, err
	}
	result["deleted"] = true
	return result, nil
}

func (r *runner) confirmStorage(o Options, target, result object, prompt string) error {
	if o.Output != "json" {
		writeEnvironmentTarget(r.errOut, target, o.Verbose)
		printStorage(r.errOut, result)
	}
	err := r.confirm(prompt, o, o.Yes)
	var refusal *CommandError
	if errors.As(err, &refusal) {
		refusal.Details = result
	}
	return err
}

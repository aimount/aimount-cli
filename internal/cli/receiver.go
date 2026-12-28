package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

func (r *runner) receive(c *Client, o Options, app, env, user string, events []any) error {
	path := managementBase + "apps/" + app + "/environments/" + env + "/receiver/"
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	proof := base64.RawURLEncoding.EncodeToString(random[:])
	clear(random[:])
	start := object{"tools": o.ForwardTo != "", "events": o.EventsTo != "", "proof": proof}
	if o.EventsTo != "" && len(events) > 0 {
		start["event_types"] = events
	}
	invalid := commandError("invalid_response", "Invalid Personal receiver response", 1)
	valid := func(m object) bool {
		return m["app_id"] == app && m["environment_id"] == env && m["operator_id"] == user && idValid(str(m["id"]), "rcv")
	}
	request := func(action string, body object) (object, error) {
		return c.request(r.ctx, "POST", path+action, wire(body), "")
	}
	status, err := request("start", start)
	if err != nil {
		return err
	}
	if valid(status) && status["state"] == "occupied" {
		if err := r.confirm("Replace active Personal receiver "+str(status["id"])+" for "+env+"?", o, false); err != nil {
			return err
		}
		start["replace"] = status["id"]
		status, err = request("start", start)
		if err != nil {
			return err
		}
	}
	if !valid(status) || status["tools"] != start["tools"] || status["events"] != start["events"] || status["state"] != "ready" && status["state"] != "pending" {
		return invalid
	}
	id := str(status["id"])
	auth := object{"id": id, "proof": proof}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), 3*time.Second)
		defer cancel()
		_, _ = c.request(ctx, "POST", path+"close", wire(auth), "")
	}()
	if status["state"] == "pending" {
		if o.NonInteractive {
			return commandError("personal_consent_required", "Run aimount dev interactively to approve Personal delivery", 3)
		}
		u, e := url.Parse(str(status["verification_url"]))
		if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RequestURI() != "/device" || u.Fragment != "receiver/"+app+"/"+env+"/"+id || strings.Contains(u.String(), "\\") {
			return invalid
		}
		fmt.Fprintln(r.errOut, "Connection ID:", id)
		fmt.Fprintln(r.errOut, "Approve delivery to your Personal for up to eight hours:", textValue(u.String()))
	}
	until := time.Now().Add(10 * time.Minute)
	for {
		status, err = request("connect", auth)
		if err != nil {
			return err
		}
		if !valid(status) || status["id"] != id || status["tools"] != start["tools"] || status["events"] != start["events"] {
			return invalid
		}
		if status["state"] == "active" {
			break
		}
		if status["state"] != "pending" || time.Now().After(until) {
			return invalid
		}
		if err := waitContext(r.ctx, 2*time.Second); err != nil {
			return err
		}
	}
	fmt.Fprintln(r.errOut, "Connected to Personal", env, "as", id)
	local := forwardingClient()
	defer local.CloseIdleConnections()
	var pending sync.WaitGroup
	defer pending.Wait()
	slots := make(chan struct{}, 8)
	seen := map[string]time.Time{}
	last := time.Now()
	for r.ctx.Err() == nil {
		action := "poll"
		if len(slots) == cap(slots) {
			action = "connect"
		}
		msg, err := request(action, auth)
		if err != nil {
			if api, ok := err.(*APIError); ok && (api.Status == 0 || api.Status >= 500) && time.Since(last) < time.Minute {
				if waitContext(r.ctx, time.Second) == nil {
					continue
				}
			}
			if r.ctx.Err() != nil {
				break
			}
			return err
		}
		last = time.Now()
		if action == "connect" && (!valid(msg) || msg["id"] != id || msg["state"] != "active") {
			return invalid
		}
		if action == "connect" || len(msg) == 0 {
			if waitContext(r.ctx, 750*time.Millisecond) != nil {
				break
			}
			continue
		}
		receiver := map[string]string{"tools": o.ForwardTo, "events": o.EventsTo}[str(msg["channel"])]
		deadline, e := time.Parse(time.RFC3339Nano, str(msg["deadline"]))
		body, decodeErr := base64.StdEncoding.Strict().DecodeString(str(msg["body"]))
		sig, ticket := str(msg["signature"]), str(msg["ticket"])
		if !localReceiver(receiver) || e != nil || decodeErr != nil || len(body) == 0 || len(ticket) != 36 || !strings.HasPrefix(sig, "t=") || strings.ContainsAny(sig, "\r\n") || len(sig) > 4096 {
			return invalid
		}
		for k, until := range seen {
			if !until.After(last) {
				delete(seen, k)
			}
		}
		if _, duplicate := seen[ticket]; duplicate || !deadline.After(last) {
			continue
		}
		seen[ticket] = deadline
		finish := *c
		slots <- struct{}{}
		// Keep the process proof and PAT on the Cloud side. The local handler
		// sees only the original signed bytes, once, within the grant deadline.
		pending.Go(func() {
			defer func() { <-slots }()
			status, output := forwardDelivery(r.ctx, local, receiver, deadline, sig, body, msg["channel"] == "tools")
			response := object{"id": id, "proof": proof, "ticket": ticket, "status": status, "body": base64.StdEncoding.EncodeToString(output)}
			ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
			defer cancel()
			_, _ = finish.request(ctx, "POST", path+"finish", wire(response), "")
		})
	}
	return nil
}

func forwardDelivery(ctx context.Context, local *http.Client, receiver string, deadline time.Time, sig string, body []byte, tool bool) (int, []byte) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", receiver, bytes.NewReader(body))
	if err != nil {
		return 0, nil
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Aimount-Signature", sig)
	res, err := local.Do(req)
	if err != nil {
		return 0, nil
	}
	defer res.Body.Close()
	if !tool || res.StatusCode < 200 || res.StatusCode >= 300 {
		return res.StatusCode, nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(data) > 65536 {
		return 0, nil
	}
	return res.StatusCode, data
}

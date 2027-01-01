package cli

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

var checkKey = regexp.MustCompile(`^r1\.[1-9][0-9]{0,15}\.[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func (r *runner) agentCheck(c *Client, o Options, target object) (object, error) {
	action, selector := o.Args[0], o.Args[1]
	app, env := str(obj(target["app"])["id"]), str(obj(target["environment"])["id"])
	base := managementBase + "apps/" + app + "/environments/" + env + "/check"
	out := object{"app_id": app, "environment_id": env}
	invalid := &APIError{Status: 200, Code: "invalid_response"}
	id, session := selector, o.CheckSession
	var result object
	if action != "status" {
		key := o.RecoverKey
		if key != "" && !checkKey.MatchString(key) {
			return nil, commandError("invalid_recovery_key", "Use the original check key", 1)
		}
		if key == "" {
			fmt.Fprintf(r.errOut, "%s · %s / %s · %s\n", textValue(c.API), app, env, selector)
			if action == "test" {
				if err := r.confirm("This may incur charges and trigger real Tools and webhooks, including an order. Use isolated test endpoints for safety. Send?", o, o.Yes); err != nil {
					return nil, err
				}
				user, err := c.request(r.ctx, "POST", base+"/start", "", "")
				if err != nil {
					return nil, err
				}
				actor, ok := strings.CutPrefix(str(user["id"]), "aimount:operator:")
				if !ok || !idValid(actor, "usr") {
					return nil, invalid
				}
			} else if err := r.confirm("Stop this Session's current work?", o, o.Yes); err != nil {
				return nil, err
			}
			stamp, err := c.serverTime()
			if err != nil {
				return nil, err
			}
			key = fmt.Sprintf("r1.%d.%s", stamp, uuid())
		}
		out["key"] = key
		path, body := base+"/requests", ""
		if action == "stop" {
			path = base + "/sessions/" + selector + "/stop"
			session = selector
		} else {
			input := object{"agent": selector, "text": o.CheckText}
			if o.CheckMode != "" {
				input["mode"] = o.CheckMode
			}
			body = wire(object{"input": input})
			if session != "" {
				path = base + "/sessions/" + session + "/requests"
			}
		}
		unknown := &CommandError{Code: "check_unconfirmed", Message: "Check unconfirmed. Recover with the original arguments and --recover-key " + key, Details: out, Exit: 1}
		var err error
		result, err = c.send(r.ctx, "POST", path, body, key, "", o.RecoverKey != "")
		if err != nil {
			if a, ok := err.(*APIError); ok && a.Status >= 400 && a.Status < 500 && a.Status != 408 && a.Code != "invalid_response" {
				if o.RecoverKey != "" && (a.Code == "check_receipt_unavailable" || a.Code == "stop_receipt_unavailable") {
					return nil, unknown
				}
				return nil, err
			}
			return nil, unknown
		}
		if action == "stop" {
			out["session_id"], out["status"] = session, "stop_accepted"
			return out, nil
		}
		id = str(result["id"])
		if !idValid(id, "req") || !idValid(str(result["session_id"]), "ses") || session != "" && session != result["session_id"] || result["agent"] != selector || o.CheckMode != "" && result["mode"] != o.CheckMode {
			return nil, unknown
		}
		session = str(result["session_id"])
		fmt.Fprintln(r.errOut, "Request:", id, "Session:", session)
	}
	for {
		if result == nil {
			v, err := c.request(r.ctx, "GET", base+"/requests/"+id, "", "")
			if err != nil {
				if action == "status" {
					return nil, err
				}
				out["id"], out["session_id"] = id, session
				return nil, &CommandError{Code: "check_observation_failed", Message: "Check accepted. Resume with agent status " + id, Details: out, Exit: 1}
			}
			result = v
		}
		if result["id"] != id || !idValid(str(result["session_id"]), "ses") || session != "" && session != result["session_id"] || !nameRE.MatchString(str(result["agent"])) || !nameRE.MatchString(str(result["mode"])) {
			return nil, invalid
		}
		for k, v := range fields(result, "id", "session_id", "agent", "mode", "status") {
			out[k] = v
		}
		if idValid(str(result["connection_id"]), "nod") && nameRE.MatchString(str(result["model"])) {
			out["connection_id"], out["model"] = result["connection_id"], result["model"]
			if usage := obj(result["usage"]); usage != nil {
				out["usage"] = fields(usage, "steps", "input_tokens", "output_tokens", "total_tokens", "cost", "price")
			}
		}
		switch result["status"] {
		case "pending", "running":
			if action == "status" {
				return out, nil
			}
			if err := waitContext(r.ctx, time.Second); err != nil {
				return nil, &CommandError{Code: "cancelled", Message: "Observation stopped. Resume with agent status " + id, Exit: 3, Details: out}
			}
			result = nil
		case "completed":
			text, ok := obj(result["response"])["text"].(string)
			if !ok {
				return nil, invalid
			}
			out["text"] = text
			return out, nil
		case "failed", "cancelled":
			if code := str(obj(result["error"])["code"]); nameRE.MatchString(code) {
				out["reason"] = code
			}
			return out, nil
		default:
			return nil, invalid
		}
	}
}

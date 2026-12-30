package cli

import (
	"context"
	"net/url"
	"strings"
	"time"
)

func (c *Client) observeOperation(ctx context.Context, id string, wait bool) (object, error) {
	for {
		v, err := c.request(ctx, "GET", managementBase+"operations/"+id, "", "")
		if err != nil {
			return nil, err
		}
		invalid := &APIError{Status: 200, Code: "invalid_response"}
		link, err := url.Parse(str(v["approval_url"]))
		if err != nil || link.Scheme != "https" || link.Hostname() == "" || link.User != nil || link.Path != "/operations/"+id || link.RawPath != "" || link.RawQuery != "" || link.ForceQuery || link.Fragment != "" || strings.Contains(link.Host, "\\") || v["id"] != id || !idValid(str(v["organization_id"]), "org") {
			return nil, invalid
		}
		if _, err := time.Parse(time.RFC3339, str(v["expires_at"])); err != nil {
			return nil, invalid
		}
		switch v["status"] {
		case "awaiting_approval", "executing":
			if wait {
				if err := waitContext(ctx, time.Second); err != nil {
					return nil, err
				}
				continue
			}
		case "succeeded", "declined", "expired", "invalidated", "failed", "uncertain":
		default:
			return nil, invalid
		}
		out := fields(v, "id", "organization_id", "status", "expires_at", "approval_url")
		if result := str(v["result_id"]); result != "" {
			if !idValid(result, "bop") && !idValid(result, "inv") && !idValid(result, "app") && !idValid(result, "org") && !idValid(result, "usr") {
				return nil, invalid
			}
			out["result_id"] = result
		}
		return out, nil
	}
}

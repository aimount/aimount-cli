package cli

import (
	"fmt"
	"io"
	"net/url"
	"strings"
)

func catalogKey(item object) string {
	return str(item["provider"]) + "/" + str(item["api"]) + "/" + str(item["model"])
}

// Recommendations are responses. Project the editable fields before treating
// them as authored Stack values, including inside the rate tiers.
func catalogItem(raw object) object {
	v := fields(raw, "provider", "model", "api", "base_url", "name", "slug", "matched", "limitations", "reviewed", "sources")
	v["limits"] = fields(obj(raw["limits"]), "context_window_tokens", "max_input_tokens", "max_output_tokens", "default_output_tokens")
	v["capabilities"] = fields(obj(raw["capabilities"]), modalityFields...)
	if e := obj(raw["effort"]); e != nil {
		v["effort"] = fields(e, "allowed", "default")
	}
	if cost := obj(raw["cost"]); cost != nil {
		keys := strings.Fields(languageRateFields)
		card := fields(cost, keys...)
		if tiers, ok := cost["tiers"]; ok {
			rows := []any{}
			for _, tier := range objects(tiers) {
				rows = append(rows, fields(tier, append(keys, "above_input_tokens")...))
			}
			card["tiers"] = rows
		}
		v["cost"] = card
	}
	return v
}

func (r *runner) modelCatalog(c *Client, o Options, target, team object) (object, error) {
	env := obj(target["environment"])
	path := managementBase + "apps/" + str(obj(target["app"])["id"]) + "/environments/" + str(env["id"]) + "/model-catalog"
	if o.CatalogMatch != "" {
		path += "?model=" + url.QueryEscape(o.CatalogMatch)
	}
	res, err := c.request(r.ctx, "GET", path, "", "")
	if err != nil {
		return nil, err
	}
	bad := &APIError{Status: 200, Code: "invalid_response"}
	if list(res["items"]) == nil {
		return nil, bad
	}
	items := []any{}
	var selected object
	for _, raw := range objects(res["items"]) {
		item := catalogItem(raw)
		if !nameRE.MatchString(str(item["provider"])) || !nameRE.MatchString(str(item["api"])) || str(item["model"]) == "" || !nameRE.MatchString(str(item["slug"])) {
			return nil, bad
		}
		if o.Args[0] == "sample" && catalogKey(item) == o.Args[1] {
			if selected != nil {
				return nil, bad
			}
			selected = item
		}
		items = append(items, item)
	}
	if o.Args[0] == "catalog" {
		return object{"items": items}, nil
	}
	if selected == nil {
		return nil, commandError("route_not_found", "Choose a published provider/api/model from model catalog", 1)
	}
	slug := str(selected["slug"])
	spec := object{"type": "language", "enabled": true}
	if o.CustomModel != "" {
		graph, err := r.targetGraph(o, team, str(env["slug"]))
		if err != nil {
			return nil, err
		}
		slug = o.CustomModel
		spec = obj(obj(graph["models"])[slug])
		connections := objects(spec["connections"])
		if spec["type"] != "language" || len(connections) == 0 || connections[0]["provider"] != "custom" {
			return nil, commandError("custom_required", "Choose a local language Model with a Custom first Connection", 1)
		}
		if o.SampleRates {
			if selected["cost"] == nil {
				return nil, commandError("cost_unavailable", "No USD cost is available; enter the gateway rates manually", 1)
			}
			fmt.Fprintf(r.errOut, "USD cost from %s; actual gateway rates may differ.\n", textValue(o.Args[1]))
			spec["cost"] = selected["cost"]
		} else {
			fmt.Fprintf(r.errOut, "Suggested slug: %s. Verify gateway capabilities before applying.\n", selected["slug"])
		}
	} else {
		n := fields(selected, "provider", "api", "model", "base_url")
		if n["provider"] == "openai" {
			if n["api"] != "responses" || n["base_url"] != "https://api.openai.com/v1" {
				return nil, bad
			}
			delete(n, "api")
			delete(n, "base_url")
		}
		n["slug"], n["name"] = "primary", "Primary"
		n["credentials"] = object{"api_key": object{"var": pullLocator(nil)("model", slug, "primary", "key")}}
		spec["connections"] = []any{n}
		if selected["cost"] != nil {
			spec["cost"] = selected["cost"]
		} else {
			fmt.Fprintln(r.errOut, "USD cost unavailable; enter rates manually.")
		}
		fmt.Fprintln(r.errOut, "Destination:", connectionDestination(selected))
	}
	if !o.SampleRates {
		delete(spec, "effort")
		for k, v := range fields(selected, "name", "limits", "capabilities", "effort") {
			spec[k] = v
		}
	}
	var inputs []stackInput
	if err := caught(func() { display(spec, "name", "sample"); stackModel(spec, "sample", &inputs) }); err != nil {
		return nil, err
	}
	return obj(environmentDocuments(object{"models": object{slug: spec}})["models/"+slug+".yaml"]), nil
}

func printCatalog(out io.Writer, v object) {
	if len(list(v["items"])) == 0 {
		fmt.Fprintln(out, "No published routes. Configure a Custom Connection manually.")
		return
	}
	for _, item := range objects(v["items"]) {
		label := textValue(catalogKey(item))
		if item["matched"] == true {
			label += " (match)"
		}
		fmt.Fprintln(out, label, textValue(str(item["base_url"])))
		fmt.Fprintln(out, " ", wire(fields(item, "name", "slug", "limits", "capabilities", "effort", "limitations")))
		if item["cost"] == nil {
			fmt.Fprintln(out, "  USD cost unavailable")
		} else {
			fmt.Fprintln(out, "  USD per million tokens:", wire(item["cost"]))
		}
	}
}

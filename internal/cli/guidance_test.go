package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestAccountLinkHintPinsDefaultAPI(t *testing.T) {
	binding := object{"api_url": "https://staging.example.test", "app_id": "app_0000000000000001"}
	o, err := parseOptions([]string{"app", "create", "--org", "acme", "--name", "Store", "--slug", "store"}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	api, err := o.targetAPI(binding, nil)
	if err != nil || api != defaultAPI {
		t.Fatal(api, err)
	}
	var out bytes.Buffer
	printText(&out, Result{Command: "app create", API: api, Value: object{"api": api, "app": object{"slug": "store", "name": "Store"}, "organization": object{"slug": "acme", "name": "Acme"}}}, o)
	if !strings.Contains(out.String(), "Next: aimount link acme/store --api-url '"+api+"'") {
		t.Fatal("link would inherit staging", &out)
	}
}

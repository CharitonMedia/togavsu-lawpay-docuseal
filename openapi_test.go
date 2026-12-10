package lawpaydocuseal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// apiRoute finds a registered JSON route, like "GET /api/requests/{id}", in the module's code.
var apiRoute = regexp.MustCompile(`"(GET|POST|PUT|PATCH|DELETE) (/api/[^"\s]*)"`)

// registeredAPIRoutes reads every /api/ route the module registers, from its Go files.
func registeredAPIRoutes(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range apiRoute.FindAllStringSubmatch(string(b), -1) {
			routes[m[1]+" "+m[2]] = true
		}
	}
	if len(routes) == 0 {
		t.Fatal("no /api/ routes found")
	}
	return routes
}

// Every /api/ route the module registers is in the served openapi.json, every operation
// there is a registered route, and each has a unique operationId and a summary. Agents
// reach the module only through what openapi.json lists.
func TestOpenAPICoversEveryAPIRoute(t *testing.T) {
	var doc struct {
		Servers []struct {
			URL string `json:"url"`
		} `json:"servers"`
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(OpenAPI(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Servers) != 1 || doc.Servers[0].URL != "/m/"+ID {
		t.Fatalf("servers: %+v", doc.Servers)
	}
	listed := map[string]bool{}
	ids := map[string]string{}
	for path, ops := range doc.Paths {
		for method, raw := range ops {
			switch method {
			case "get", "post", "put", "patch", "delete":
			default:
				continue
			}
			route := strings.ToUpper(method) + " " + path
			listed[route] = true
			var op struct {
				OperationID string `json:"operationId"`
				Summary     string `json:"summary"`
			}
			if err := json.Unmarshal(raw, &op); err != nil {
				t.Fatalf("%s: %v", route, err)
			}
			if op.OperationID == "" || strings.TrimSpace(op.Summary) == "" {
				t.Errorf("%s: operationId %q, summary %q", route, op.OperationID, op.Summary)
			}
			if other, dup := ids[op.OperationID]; dup {
				t.Errorf("operationId %s is on %s and %s", op.OperationID, other, route)
			}
			ids[op.OperationID] = route
		}
	}
	for route := range registeredAPIRoutes(t) {
		if route == "GET /api/openapi.json" {
			continue
		}
		if !listed[route] {
			t.Errorf("%s is registered but missing from web/openapi.json", route)
		}
	}
	registered := registeredAPIRoutes(t)
	for route := range listed {
		if !registered[route] {
			t.Errorf("%s is in web/openapi.json but no handler is registered", route)
		}
	}
}

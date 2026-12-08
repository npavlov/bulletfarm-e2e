// Package contracts checks what the published HTTP contracts document. It only
// reads files, so it runs with the unit tests; `make api-lint` checks that the
// documents are valid OpenAPI.
package contracts

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// node walks a decoded document and fails the test if a step is missing.
func node(t *testing.T, doc map[string]any, path ...string) map[string]any {
	t.Helper()
	for i, p := range path {
		next, ok := doc[p].(map[string]any)
		if !ok {
			t.Fatalf("contract has no %s", strings.Join(path[:i+1], " > "))
		}
		doc = next
	}
	return doc
}

func TestExpensesContractDocumentsClaimSummary(t *testing.T) {
	raw, err := os.ReadFile("../../contracts/http/expenses.openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}

	op := node(t, doc, "paths", "/v1/claims/summary", "get")
	// The document's bearer security applies unless an operation overrides it.
	if override, ok := op["security"]; ok {
		t.Errorf("operation overrides the bearer security: %v", override)
	}
	for _, status := range []string{"401", "403"} {
		if ref := node(t, op, "responses", status)["$ref"]; ref != "#/components/responses/Problem" {
			t.Errorf("%s response = %v, want the Problem response", status, ref)
		}
	}

	schema := node(t, op, "responses", "200", "content", "application/json", "schema")
	if ref, ok := schema["$ref"].(string); ok {
		schema = node(t, doc, strings.Split(strings.TrimPrefix(ref, "#/"), "/")...)
	}
	if schema["type"] != "object" {
		t.Errorf("schema type = %v, want object", schema["type"])
	}

	want := []string{"approved", "pending", "rejected", "total"}
	var required []string
	list, _ := schema["required"].([]any)
	for _, v := range list {
		s, _ := v.(string)
		required = append(required, s)
	}
	slices.Sort(required)
	if !slices.Equal(required, want) {
		t.Errorf("required = %v, want %v", required, want)
	}

	properties := node(t, schema, "properties")
	if got := slices.Sorted(maps.Keys(properties)); !slices.Equal(got, want) {
		t.Errorf("properties = %v, want %v", got, want)
	}
	for _, key := range want {
		if typ := node(t, properties, key)["type"]; typ != "integer" {
			t.Errorf("%s type = %v, want integer", key, typ)
		}
	}
}

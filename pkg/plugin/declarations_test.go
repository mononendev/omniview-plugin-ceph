package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"testing"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	"github.com/omniviewdev/plugin-sdk/pkg/ident"
	"github.com/omniviewdev/plugin-sdk/pkg/link"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
)

// The declarations are held to the rules the SDK holds an author to: a catalog that a host would drop in part, or an
// action whose schema it would refuse, fails here and not in a window.
func TestDeclarationsMeetTheAuthoringRules(t *testing.T) {
	h := newHarness(t)
	p := h.provider
	p.fsids["x"] = testFSID
	catalog, err := p.catalog(context.Background(), resource.CatalogRequest{Route: resource.AccessRoute{Connection: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := resource.ValidateAuthoredCatalog(catalog); err != nil {
		t.Fatal(err)
	}
	if err := sdkaction.ValidateAuthoredCatalog(p.connectionActions().Actions); err != nil {
		t.Fatal(err)
	}
	for _, d := range p.connectionActions().Actions {
		if d.Effect != sdkaction.EffectRead || d.OutputSchema == nil || d.Scope != sdkaction.ScopeConnection {
			t.Errorf("action %s is a read with an output schema: %+v", d.ID, d)
		}
	}
	// An agent finds an action as the tool <plugin>_<action>, and a host offers no tool whose id breaks the rule.
	for _, d := range append(p.connectionActions().Actions, p.pluginActions().Actions...) {
		if d.Presentation != nil && d.Presentation.Agent != nil && *d.Presentation.Agent && !ident.ValidToolID(providerID+"_"+d.ID) {
			t.Errorf("the tool of action %s is not a valid tool id (%s)", d.ID, ident.ToolIDPattern)
		}
	}
	// Every key field and relationship names something the SDK knows and a body that the kind builds.
	declared := link.Declarations{Owner: providerID, Types: map[string][]link.KeyField{}}
	for _, ty := range catalog.Types {
		declared.Types[ty.Type] = ty.Keys
	}
	if err := link.Validate(declared); err != nil {
		t.Fatal(err)
	}
	for _, k := range kinds {
		rels, err := p.GetRelationships(context.Background(), resource.AccessRoute{}, k.typ)
		if err != nil {
			t.Fatal(err)
		}
		for _, rel := range rels {
			if target, ok := kindByType(rel.TargetType); !ok || target.typ == "" {
				t.Errorf("%s relates to %s, which is not a type", k.typ, rel.TargetType)
			}
		}
	}
}

// A body is what its schema says: no member the schema does not know, none required that is absent, and no null.
func TestBodiesFollowTheirSchemas(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "lab")
	s, _ := h.sessionOf(t, "lab")
	snap, _ := s.current()
	for _, k := range kinds {
		document, ok := schemaDocument(k.typ)
		if !ok {
			t.Fatalf("no schema for %s", k.typ)
		}
		var schema map[string]any
		if err := json.Unmarshal(document, &schema); err != nil {
			t.Fatal(err)
		}
		if k.own != "" {
			continue // served from the store of the explorer: TestStorageBodiesFollowTheirSchemas
		}
		entries, err := k.build(snap)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			var body any
			if err := json.Unmarshal(e.Raw, &body); err != nil {
				t.Fatal(err)
			}
			if problem := conforms(schema, body, k.typ+"("+e.ID+")"); problem != "" {
				t.Errorf("%s", problem)
				break
			}
		}
	}
}

// conforms checks the subset of JSON Schema that schemaOf writes, and returns what it finds wrong.
func conforms(schema map[string]any, value any, path string) string {
	want, _ := schema["type"].(string)
	switch want {
	case "object":
		object, ok := value.(map[string]any)
		if !ok {
			return fmt.Sprintf("%s is %T, not an object", path, value)
		}
		properties, _ := schema["properties"].(map[string]any)
		additional, _ := schema["additionalProperties"].(map[string]any)
		for key, v := range object {
			sub, known := properties[key].(map[string]any)
			if !known {
				if additional == nil {
					return fmt.Sprintf("%s.%s is not in the schema", path, key)
				}
				sub = additional
			}
			if problem := conforms(sub, v, path+"."+key); problem != "" {
				return problem
			}
		}
		required, _ := schema["required"].([]any)
		for _, r := range required {
			if _, present := object[r.(string)]; !present {
				return fmt.Sprintf("%s lacks the required %s", path, r)
			}
		}
	case "array":
		list, ok := value.([]any)
		if !ok {
			return fmt.Sprintf("%s is %T, not an array", path, value)
		}
		items, _ := schema["items"].(map[string]any)
		for i, v := range list {
			if problem := conforms(items, v, fmt.Sprintf("%s[%d]", path, i)); problem != "" {
				return problem
			}
		}
	case "string":
		if _, ok := value.(string); !ok {
			return fmt.Sprintf("%s is %T, not a string", path, value)
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Sprintf("%s is %T, not a boolean", path, value)
		}
	case "integer":
		n, ok := value.(float64)
		if !ok || n != math.Trunc(n) {
			return fmt.Sprintf("%s is %v, not an integer", path, value)
		}
		if minimum, has := schema["minimum"].(float64); has && n < minimum {
			return fmt.Sprintf("%s is below its minimum", path)
		}
	case "number":
		if _, ok := value.(float64); !ok {
			return fmt.Sprintf("%s is %T, not a number", path, value)
		}
	}
	return ""
}

func TestMetricIDsAreUniqueForEachType(t *testing.T) {
	for typ, defs := range metricsByType {
		seen := map[string]bool{}
		for _, m := range defs {
			if seen[m.id] {
				t.Errorf("%s repeats the metric %s", typ, m.id)
			}
			seen[m.id] = true
		}
	}
}

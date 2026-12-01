package tools

// The model-facing schemas of every tool, generated from the frozen references by
// testdata/gen-schemas.mjs (TestSchemasMatchTheReferences regenerates and
// compares them when Node, the dsh install and node_modules are present).

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/renjiegod/godbot/internal/llm"
)

//go:generate sh -c "node testdata/gen-schemas.mjs \"$DSH_PACKAGES\" ../.. > schemas.json.tmp && mv schemas.json.tmp schemas.json"

//go:embed schemas.json
var schemasJSON []byte

// Schema is one tool's name, description and parameter schema, as a model
// request carries them.
type Schema struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	// Package is the dsh package that registers a built-in; Module the
	// team-runtime module that adds a team tool.
	Package string `json:"package,omitempty"`
	Module  string `json:"module,omitempty"`
}

// LLM is the schema as the model gateway sends it.
func (s Schema) LLM() llm.ToolSchema {
	return llm.ToolSchema{Name: s.Name, Description: s.Description, Parameters: s.Parameters}
}

// Schemas is the generated catalog.
type Schemas struct {
	Source struct {
		Dsh string `json:"dsh"`
	} `json:"source"`
	// Dsh are dsh's built-in tools, in the order the dsh-base composition
	// registers them.
	Dsh []Schema `json:"dsh"`
	// Team are the tools every Bot gets (rt.teamTools).
	Team []Schema `json:"team"`
	// Browser are the Bot browser's tools in the web profile.
	Browser []Schema `json:"browser"`
	// LocalAgent are the tools only a Bot on a local agent CLI gets.
	LocalAgent []Schema `json:"localAgent"`
	// MCPResources join when a connector server offers resources.
	MCPResources []Schema `json:"mcpResources"`
}

var (
	schemasOnce sync.Once
	schemas     *Schemas
	byName      map[string]Schema
)

// Catalog returns the generated catalog.
func Catalog() *Schemas {
	schemasOnce.Do(func() {
		var s Schemas
		if err := json.Unmarshal(schemasJSON, &s); err != nil {
			panic(fmt.Sprintf("tools: schemas.json: %s", err))
		}
		schemas = &s
		byName = map[string]Schema{}
		for _, group := range [][]Schema{s.Dsh, s.Team, s.Browser, s.LocalAgent, s.MCPResources} {
			for _, schema := range group {
				if _, dup := byName[schema.Name]; dup {
					panic("tools: schemas.json names " + schema.Name + " twice")
				}
				byName[schema.Name] = schema
			}
		}
	})
	return schemas
}

// SchemaOf returns a tool's schema by name.
func SchemaOf(name string) (Schema, bool) {
	Catalog()
	s, ok := byName[name]
	return s, ok
}

func mustSchema(name string) Schema {
	s, ok := SchemaOf(name)
	if !ok {
		panic("tools: no schema for " + name)
	}
	return s
}

func names(group []Schema) []string {
	out := make([]string, len(group))
	for i, s := range group {
		out[i] = s.Name
	}
	return out
}

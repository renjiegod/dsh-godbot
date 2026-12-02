//go:build ignore

// Report the Go dispatch surface named in the frozen team-channel contract.
// Run explicitly with go run ./scripts/go-rewrite/report-team-dispatch.go.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

const frozenContract = "42ddc4dff898678576805d4103763abc6c756544"

type endpoint struct {
	Name     string   `json:"name"`
	Callers  []string `json:"callers"`
	ReadOnly bool     `json:"readOnly"`
}

type reference struct {
	Endpoints []endpoint `json:"endpoints"`
}

type counts struct {
	Frozen     int `json:"frozen"`
	Registered int `json:"registered"`
	Missing    int `json:"missing"`
}

type row struct {
	Endpoint   string   `json:"endpoint"`
	ReadOnly   bool     `json:"readOnly"`
	Android    bool     `json:"android"`
	DeclaredAt []string `json:"declaredAt"`
}

func main() {
	source := flag.String("source", "HEAD", "Go source revision to inventory")
	contract := flag.String("contract", frozenContract, "revision of the frozen team-channel JSON manifest")
	requireDispatch := flag.Bool("require-registered", false, "exit 1 if any frozen name lacks an explicit dispatch entry")
	flag.Parse()
	goRevision := gitRevision(*source)
	contractRevision := gitRevision(*contract)
	var manifest reference
	if err := json.Unmarshal(git("show", contractRevision+":contracts/team-channel.json"), &manifest); err != nil {
		log.Fatal(err)
	}
	dispatch := make(map[string][]string)
	for _, sourcePath := range []string{"internal/team/service.go", "internal/host/endpoints.go"} {
		collectDispatch(sourcePath, git("show", goRevision+":"+sourcePath), dispatch)
	}
	audit := struct {
		Source   string `json:"sourceRevision"`
		Contract string `json:"contractRevision"`
		Scope    string `json:"scope"`
		All      counts `json:"endpoints"`
		Android  counts `json:"android"`
		Rows     []row  `json:"rows"`
	}{
		Source: goRevision, Contract: contractRevision,
		Scope: "Explicit Go dispatch only. Caller authorization, payload, handler readiness and SSE behavior require runtime evidence.",
	}
	slices.SortFunc(manifest.Endpoints, func(a, b endpoint) int { return strings.Compare(a.Name, b.Name) })
	for _, ep := range manifest.Endpoints {
		locations := dispatch[ep.Name]
		entry := row{Endpoint: ep.Name, ReadOnly: ep.ReadOnly,
			Android:    slices.Contains(ep.Callers, "app") || slices.Contains(ep.Callers, "app-shared"),
			DeclaredAt: append([]string{}, locations...)}
		audit.Rows = append(audit.Rows, entry)
		audit.All.observe(len(locations) > 0)
		if entry.Android {
			audit.Android.observe(len(locations) > 0)
		}
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(audit); err != nil {
		log.Fatal(err)
	}
	if *requireDispatch && audit.All.Missing != 0 {
		os.Exit(1)
	}
}

func (c *counts) observe(registered bool) {
	c.Frozen++
	if registered {
		c.Registered++
	} else {
		c.Missing++
	}
}

func git(args ...string) []byte {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			log.Fatalf("git %q: %s", args, exit.Stderr)
		}
		log.Fatal(err)
	}
	return out
}

func gitRevision(revision string) string {
	return strings.TrimSpace(string(git("rev-parse", "--verify", "--end-of-options", revision+"^{commit}")))
}

func collectDispatch(path string, data []byte, table map[string][]string) {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, path, data, 0)
	if err != nil {
		log.Fatal(err)
	}
	add := func(expr ast.Expr) {
		value, ok := expr.(*ast.BasicLit)
		if !ok || value.Kind != token.STRING {
			return
		}
		name, err := strconv.Unquote(value.Value)
		if err != nil {
			log.Fatal(err)
		}
		loc := fmt.Sprintf("%s:%d", path, files.Position(value.Pos()).Line)
		if !slices.Contains(table[name], loc) {
			table[name] = append(table[name], loc)
		}
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		name := fn.Name.Name
		if name != "Call" && name != "endpoint" && name != "Write" {
			continue
		}
		for _, stmt := range fn.Body.List {
			switch stmt := stmt.(type) {
			case *ast.SwitchStmt:
				if !dispatchName(stmt.Tag, name == "Call") {
					continue
				}
				for _, clause := range stmt.Body.List {
					for _, candidate := range clause.(*ast.CaseClause).List {
						add(candidate)
					}
				}
			case *ast.IfStmt:
				if name == "Write" {
					collectGuard(stmt.Cond, add)
				}
			}
		}
	}
}

func dispatchName(expr ast.Expr, requestField bool) bool {
	if requestField {
		selector, ok := expr.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "Endpoint" {
			return false
		}
		request, ok := selector.X.(*ast.Ident)
		return ok && request.Name == "request"
	}
	field, ok := expr.(*ast.Ident)
	return ok && field.Name == "endpoint"
}

// The update routes intercept explicit endpoint equality tests before the Write
// switch. Conditions combining an endpoint with caller permissions are not
// dispatch declarations (only pure equality tests and their union qualify).
func collectGuard(expr ast.Expr, add func(ast.Expr)) {
	cmp, ok := expr.(*ast.BinaryExpr)
	if !ok {
		return
	}
	switch cmp.Op {
	case token.LOR:
		collectGuard(cmp.X, add)
		collectGuard(cmp.Y, add)
	case token.EQL:
		if dispatchName(cmp.X, false) {
			add(cmp.Y)
		} else if dispatchName(cmp.Y, false) {
			add(cmp.X)
		}
	}
}

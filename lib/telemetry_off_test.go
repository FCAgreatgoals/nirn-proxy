package lib

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// Turned off, the telemetry mode is code nothing calls: no other file of the
// package names anything it declares, and main only does under one condition,
// tested once when it starts.
func TestTelemetryOffIsDeadCode(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	set := token.NewFileSet()
	parsed := map[string]*ast.File{}
	declared := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(set, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(name, "telemetry") {
			parsed[name] = f
			continue
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					declared[d.Name.Name] = true
				}
				if d.Recv == nil && d.Name.Name == "init" {
					t.Errorf("%s runs with the package", set.Position(d.Pos()))
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						declared[s.Name.Name] = true
					case *ast.ValueSpec:
						if d.Tok == token.VAR {
							t.Errorf("%s is set with the package", set.Position(s.Pos()))
						}
						for _, n := range s.Names {
							declared[n.Name] = true
						}
					}
				}
			}
		}
	}
	if !declared["NewTelemetry"] || len(parsed) < 10 {
		t.Fatalf("%d names, %d files: not looking at the right place", len(declared), len(parsed))
	}
	for _, f := range parsed {
		for _, ident := range f.Unresolved {
			if declared[ident.Name] {
				t.Errorf("%s uses %s, of the telemetry mode", set.Position(ident.Pos()), ident.Name)
			}
		}
	}

	main, err := parser.ParseFile(set, "../main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	conditions := 0
	ast.Inspect(main, func(n ast.Node) bool {
		if branch, ok := n.(*ast.IfStmt); ok {
			if cond, ok := branch.Cond.(*ast.Ident); ok && cond.Name == "telemetry" {
				conditions++
				return false
			}
		}
		if s, ok := n.(*ast.SelectorExpr); ok {
			if pkg, ok := s.X.(*ast.Ident); ok && pkg.Name == "lib" && declared[s.Sel.Name] {
				t.Errorf("%s: lib.%s outside of the condition", set.Position(s.Pos()), s.Sel.Name)
			}
		}
		return true
	})
	if conditions != 1 {
		t.Errorf("%d conditions, want 1", conditions)
	}
}

// Nor does it leave a metric among the proxy's own.
func TestTelemetryOffHasNoMetric(t *testing.T) {
	hotProxy(t)(hotRequests[0])
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if strings.Contains(f.GetName(), "telemetry") {
			t.Errorf("%s is registered", f.GetName())
		}
	}
}

// What a request costs the proxy in allocations, the test's own included, to
// notice what would add to every request. A tenth is left for the Go version.
func TestHotPathAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates too")
	}
	most := map[string]float64{"message": 125, "channel": 138, "ban": 119, "callback": 113}
	send := hotProxy(t)
	for _, r := range hotRequests {
		send(r)
		if got := testing.AllocsPerRun(500, func() { send(r) }); got > most[r.name] {
			t.Errorf("%s: %v allocations, want %v at most", r.name, got, most[r.name])
		}
	}
}

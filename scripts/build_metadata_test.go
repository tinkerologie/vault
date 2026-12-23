package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// Go's linker ignores -X for a variable that does not exist, so a build that
// sets one never fails: the value is just missing from the binary (#985).
// Every build must set the same variables, and main.go must declare each one.
// They belong in main.go because the Dockerfile compiles that file alone.
func TestBuildMetadataVariablesExist(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "cmd", "vault", "main.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			value := spec.(*ast.ValueSpec)
			for i, name := range value.Names {
				// -X only sets a string variable with a constant initializer.
				if i < len(value.Values) {
					if lit, ok := value.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						declared = append(declared, name.Name)
					}
				}
			}
		}
	}

	flag := regexp.MustCompile(`-X main\.(\w+)=`)
	for _, build := range []string{"Makefile", "Dockerfile", ".github/workflows/ci.yml", "ansible/roles/build/tasks/main.yml"} {
		var set []string
		for _, m := range flag.FindAllStringSubmatch(readRepoFile(t, build), -1) {
			set = append(set, m[1])
			if !slices.Contains(declared, m[1]) {
				t.Errorf("%s sets main.%s, but cmd/vault/main.go declares only %v", build, m[1], declared)
			}
		}
		for _, want := range []string{"version", "commit", "buildDate"} {
			if !slices.Contains(set, want) {
				t.Errorf("%s does not set main.%s", build, want)
			}
		}
	}
}

package deststore_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// mayOpenStorage are the files outside internal/storage that may build a storage
// adapter without deststore.Open, and why.
var mayOpenStorage = map[string]string{
	"internal/deststore/deststore.go": "it is the check",
	"internal/recovery/session.go":    "vault recover has no Destination record; it asks destsupport itself",
}

const storagePackage = "github.com/tinkerologie/vault/internal/storage"

// adapterConstructor matches NewAdapter, NewAdapterWithOptions and the
// constructors of the single providers, such as NewLocalAdapter.
var adapterConstructor = regexp.MustCompile(`^New\w*Adapter(WithOptions)?$`)

// TestEveryStorageOpeningIsChecked finds production code that opens storage
// without saying what for. Such code would also run for a Destination type that
// does not support it, and could delete the wrong files there. Use
// deststore.Open with the matching destsupport.Action instead.
func TestEveryStorageOpeningIsChecked(t *testing.T) {
	root := filepath.Join("..", "..")
	found := map[string]bool{}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if rel == "internal/storage" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, pos := range storageOpenings(file) {
				found[rel] = true
				if mayOpenStorage[rel] == "" {
					t.Errorf("%s:%d opens storage directly; use deststore.Open", rel, fset.Position(pos).Line)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for file := range mayOpenStorage {
		if !found[file] {
			t.Errorf("%s no longer opens storage; remove it from mayOpenStorage", file)
		}
	}
}

// storageOpenings returns where file names an adapter constructor, also when it
// only stores the function in a variable or imports the package by another name.
func storageOpenings(file *ast.File) []token.Pos {
	name := ""
	for _, imp := range file.Imports {
		if path, _ := strconv.Unquote(imp.Path.Value); path == storagePackage {
			name = "storage"
			if imp.Name != nil {
				name = imp.Name.Name
			}
		}
	}
	if name == "" {
		return nil
	}
	if name == "." {
		return []token.Pos{file.Package} // its calls cannot be told apart
	}
	var at []token.Pos
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || !adapterConstructor.MatchString(sel.Sel.Name) {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == name {
			at = append(at, sel.Pos())
		}
		return true
	})
	return at
}

func TestStorageOpeningsSeesEveryForm(t *testing.T) {
	for src, want := range map[string]int{
		`import "` + storagePackage + `"; var a, _ = storage.NewAdapter("local", "")`:    1,
		`import "` + storagePackage + `"; var open = storage.NewAdapterWithOptions`:      1,
		`import other "` + storagePackage + `"; var a, _ = other.NewSFTPAdapter(cfg)`:    1,
		`import . "` + storagePackage + `"; var a, _ = NewAdapter("local", "")`:          1,
		`import "` + storagePackage + `"; var e = storage.ValidateConfig("local", "")`:   0,
		`import storage "example.com/other"; var a, _ = storage.NewAdapter("local", "")`: 0,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x; "+src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(storageOpenings(file)); got != want {
			t.Errorf("%s: found %d openings, want %d", src, got, want)
		}
	}
}

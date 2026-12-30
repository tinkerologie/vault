package drkit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/pbsdest"
	"github.com/tinkerologie/vault/internal/storage"
)

const classificationGuide = "internal/drkit/destination.go (classify in publicFields, secretFields, or ignoredFields)"

// storageConfigTypes binds every named adapter config struct from
// internal/storage to its backend key. TestStorageAdapterFieldsClassified
// cross-checks this table against internal/storage/factory.go so adding a new
// backend or inline struct field there cannot slip past the guard.
var storageConfigTypes = map[string]reflect.Type{
	"s3":     reflect.TypeOf(storage.S3Config{}),
	"sftp":   reflect.TypeOf(storage.SFTPConfig{}),
	"smb":    reflect.TypeOf(storage.SMBConfig{}),
	"nfs":    reflect.TypeOf(storage.NFSConfig{}),
	"webdav": reflect.TypeOf(storage.WebDAVConfig{}),
	"gdrive": reflect.TypeOf(storage.GDriveConfig{}),
}

// TestStorageAdapterFieldsClassified fails whenever a storage backend or any
// JSON config field accepted by internal/storage is not classified for the
// Disaster Recovery Kit (#840).
func TestStorageAdapterFieldsClassified(t *testing.T) {
	factoryPath := filepath.Join("..", "storage", "factory.go")
	factoryBackends, commonFields, err := parseStorageFactory(factoryPath)
	if err != nil {
		t.Fatalf("parse %s: %v", factoryPath, err)
	}
	if len(factoryBackends) == 0 {
		t.Fatalf("no storage backends found in %s", factoryPath)
	}

	backendFields := make(map[string][]string, len(factoryBackends))
	for backend, spec := range factoryBackends {
		if spec.namedType != "" {
			rt, ok := storageConfigTypes[backend]
			if !ok {
				t.Errorf("storage backend %q (config type %s) is not registered in TestStorageAdapterFieldsClassified; register it and classify its fields in %s",
					backend, spec.namedType, classificationGuide)
				continue
			}
			if rt.Name() != spec.namedType {
				t.Errorf("storage backend %q uses %s in factory.go but %s in storageConfigTypes", backend, spec.namedType, rt.Name())
				continue
			}
			backendFields[backend] = jsonKeysFromType(rt)
		} else {
			backendFields[backend] = spec.inlineFields
		}
	}

	// PBS does not store files, so the factory does not know its config.
	backendFields[pbsdest.Type] = jsonKeysFromType(reflect.TypeOf(pbsdest.PBSConfig{}))

	// Ensure "local" is explicitly covered by the factory scan.
	if _, ok := backendFields["local"]; !ok {
		t.Fatalf(`storage factory %s did not report the "local" backend`, factoryPath)
	}

	for _, problem := range checkStorageFieldClassification(backendFields, commonFields, publicFields, secretFields, ignoredFields) {
		t.Error(problem)
	}
}

func TestStorageFieldClassificationGuardDetectsDrift(t *testing.T) {
	type syntheticBase struct {
		Host string `json:"host"`
	}
	type syntheticConfig struct {
		syntheticBase
		Token      string `json:"token,omitempty"`
		Ignored    string `json:"-"`
		Untagged   string
		Unlabelled string `json:",omitempty"`
		NewSecret  string `json:"new_secret"`
	}

	keys := jsonKeysFromType(reflect.TypeOf(syntheticConfig{}))
	wantKeys := []string{"host", "token", "Untagged", "Unlabelled", "new_secret"}
	if !slices.Equal(keys, wantKeys) {
		t.Fatalf("jsonKeysFromType = %v, want %v", keys, wantKeys)
	}

	t.Run("unclassified backend field names backend field and target", func(t *testing.T) {
		problems := checkStorageFieldClassification(
			map[string][]string{"s3": {"bucket", "access_key", "unclassified_opt"}},
			nil,
			map[string][]string{"s3": {"bucket"}},
			map[string][]string{"s3": {"access_key"}},
			map[string][]string{},
		)
		if len(problems) != 1 {
			t.Fatalf("problems = %v, want 1", problems)
		}
		for _, want := range []string{"s3", "unclassified_opt", "internal/drkit/destination.go", "publicFields", "secretFields", "ignoredFields"} {
			if !strings.Contains(problems[0], want) {
				t.Errorf("failure message %q does not contain %q", problems[0], want)
			}
		}
	})

	t.Run("unclassified common field fails", func(t *testing.T) {
		problems := checkStorageFieldClassification(
			map[string][]string{"local": {"path"}},
			[]string{"bandwidth_limit_mbps", "new_common_opt"},
			map[string][]string{"local": {"path"}},
			map[string][]string{},
			map[string][]string{"*": {"bandwidth_limit_mbps"}},
		)
		if len(problems) != 1 {
			t.Fatalf("problems = %v, want 1", problems)
		}
		for _, want := range []string{"new_common_opt", "internal/drkit/destination.go"} {
			if !strings.Contains(problems[0], want) {
				t.Errorf("failure message %q does not contain %q", problems[0], want)
			}
		}
	})

	t.Run("duplicate classification between public and secret fails", func(t *testing.T) {
		problems := checkStorageFieldClassification(
			map[string][]string{"smb": {"password"}},
			nil,
			map[string][]string{"smb": {"password"}},
			map[string][]string{"smb": {"password"}},
			map[string][]string{},
		)
		if len(problems) != 1 {
			t.Fatalf("problems = %v, want 1", problems)
		}
		if !strings.Contains(problems[0], "smb") || !strings.Contains(problems[0], "password") {
			t.Errorf("failure message %q should name backend and field", problems[0])
		}
	})

	t.Run("stale classified field fails", func(t *testing.T) {
		problems := checkStorageFieldClassification(
			map[string][]string{"local": {"path"}},
			nil,
			map[string][]string{"local": {"path", "removed_field"}},
			map[string][]string{},
			map[string][]string{},
		)
		if len(problems) != 1 {
			t.Fatalf("problems = %v, want 1", problems)
		}
		if !strings.Contains(problems[0], "local") || !strings.Contains(problems[0], "removed_field") {
			t.Errorf("failure message %q should name backend and stale field", problems[0])
		}
	})
}

func checkStorageFieldClassification(
	backendFields map[string][]string,
	commonFields []string,
	pub, sec, ign map[string][]string,
) []string {
	var problems []string

	commonIgnored := toSet(ign["*"])
	for _, field := range commonFields {
		if !commonIgnored[field] {
			problems = append(problems, fmt.Sprintf(
				`common storage config field %q (parsed for every backend in internal/storage/factory.go) is not classified for the Disaster Recovery Kit: update %s`,
				field, classificationGuide,
			))
		}
	}
	commonKnown := toSet(commonFields)
	for _, field := range ign["*"] {
		if !commonKnown[field] {
			problems = append(problems, fmt.Sprintf(
				`ignoredFields["*"] lists unknown common storage config field %q: remove or update it in %s`,
				field, classificationGuide,
			))
		}
	}

	backends := make([]string, 0, len(backendFields))
	for b := range backendFields {
		backends = append(backends, b)
	}
	slices.Sort(backends)

	for _, backend := range backends {
		pubSet := toSet(pub[backend])
		secSet := toSet(sec[backend])
		ignSet := toSet(ign[backend])
		known := toSet(backendFields[backend])

		for _, field := range backendFields[backend] {
			var where []string
			if pubSet[field] {
				where = append(where, "publicFields")
			}
			if secSet[field] {
				where = append(where, "secretFields")
			}
			if ignSet[field] {
				where = append(where, "ignoredFields")
			}
			switch len(where) {
			case 0:
				problems = append(problems, fmt.Sprintf(
					`storage backend %q field %q is not classified for the Disaster Recovery Kit: update %s`,
					backend, field, classificationGuide,
				))
			case 1:
				// Classified cleanly.
			default:
				problems = append(problems, fmt.Sprintf(
					`storage backend %q field %q is classified in multiple lists (%s): keep it in only one list in %s`,
					backend, field, strings.Join(where, ", "), classificationGuide,
				))
			}
		}

		for _, list := range []struct {
			name   string
			fields []string
		}{
			{"publicFields", pub[backend]},
			{"secretFields", sec[backend]},
			{"ignoredFields", ign[backend]},
		} {
			for _, field := range list.fields {
				if !known[field] {
					problems = append(problems, fmt.Sprintf(
						`%s[%q] lists field %q which is not on the %s adapter config: update %s`,
						list.name, backend, field, backend, classificationGuide,
					))
				}
			}
		}
	}

	for _, list := range []struct {
		name string
		m    map[string][]string
	}{
		{"publicFields", pub},
		{"secretFields", sec},
		{"ignoredFields", ign},
	} {
		for backend := range list.m {
			if list.name == "ignoredFields" && backend == "*" {
				continue
			}
			if _, ok := backendFields[backend]; !ok {
				problems = append(problems, fmt.Sprintf(
					`%s lists unknown storage backend %q not present in internal/storage/factory.go: update %s`,
					list.name, backend, classificationGuide,
				))
			}
		}
	}

	return problems
}

func toSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, s := range items {
		out[s] = true
	}
	return out
}

func jsonKeysFromType(t reflect.Type) []string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var keys []string
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous {
			if f.Tag.Get("json") == "-" {
				continue
			}
			keys = append(keys, jsonKeysFromType(f.Type)...)
			continue
		}
		if !f.IsExported() {
			continue
		}
		if key, ok := parseJSONFieldName(f.Name, f.Tag.Get("json")); ok {
			keys = append(keys, key)
		}
	}
	return keys
}

func parseJSONFieldName(fieldName, tag string) (string, bool) {
	if tag == "-" {
		return "", false
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		return fieldName, true
	}
	return name, true
}

type factoryBackendSpec struct {
	namedType    string
	inlineFields []string
}

func parseStorageFactory(path string) (map[string]factoryBackendSpec, []string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, nil, err
	}
	backends := map[string]factoryBackendSpec{}
	var commonFields []string

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		switch fn.Name.Name {
		case "NewAdapterWithOptions":
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				vs, ok := n.(*ast.ValueSpec)
				if !ok || len(vs.Names) == 0 || vs.Names[0].Name != "common" {
					return true
				}
				if st, ok := vs.Type.(*ast.StructType); ok {
					commonFields = append(commonFields, jsonKeysFromASTStruct(st)...)
				}
				return false
			})
		case "newRawAdapter":
			for _, stmt := range fn.Body.List {
				sw, ok := stmt.(*ast.SwitchStmt)
				if !ok {
					continue
				}
				for _, clause := range sw.Body.List {
					cc, ok := clause.(*ast.CaseClause)
					if !ok || len(cc.List) == 0 {
						continue
					}
					for _, expr := range cc.List {
						lit, ok := expr.(*ast.BasicLit)
						if !ok || lit.Kind != token.STRING {
							continue
						}
						backend, err := strconv.Unquote(lit.Value)
						if err != nil {
							return nil, nil, err
						}
						spec, err := parseFactoryCaseSpec(cc.Body)
						if err != nil {
							return nil, nil, fmt.Errorf("backend %q: %w", backend, err)
						}
						backends[backend] = spec
					}
				}
			}
		}
	}
	return backends, commonFields, nil
}

func parseFactoryCaseSpec(stmts []ast.Stmt) (factoryBackendSpec, error) {
	for _, stmt := range stmts {
		declStmt, ok := stmt.(*ast.DeclStmt)
		if !ok {
			continue
		}
		gd, ok := declStmt.Decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, s := range gd.Specs {
			vs, ok := s.(*ast.ValueSpec)
			if !ok {
				continue
			}
			switch typ := vs.Type.(type) {
			case *ast.Ident:
				return factoryBackendSpec{namedType: typ.Name}, nil
			case *ast.StructType:
				return factoryBackendSpec{inlineFields: jsonKeysFromASTStruct(typ)}, nil
			}
		}
	}
	return factoryBackendSpec{}, fmt.Errorf("no config struct declaration found")
}

func jsonKeysFromASTStruct(st *ast.StructType) []string {
	var keys []string
	if st.Fields == nil {
		return nil
	}
	for _, f := range st.Fields.List {
		if len(f.Names) == 0 || !f.Names[0].IsExported() {
			continue
		}
		var jsonTag string
		if f.Tag != nil {
			if raw, err := strconv.Unquote(f.Tag.Value); err == nil {
				jsonTag = reflect.StructTag(raw).Get("json")
			}
		}
		if key, ok := parseJSONFieldName(f.Names[0].Name, jsonTag); ok {
			keys = append(keys, key)
		}
	}
	return keys
}

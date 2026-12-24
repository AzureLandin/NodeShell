//go:build ignore

// Command ipc-go emits the Go side of the Wails IPC contract as JSON.
// Run from the repository root: go run tests/contracts/ipc-go.go
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

type goField struct {
	GoName   string `json:"goName"`
	JSONName string `json:"jsonName"`
	Optional bool   `json:"optional"`
}
type goStruct struct {
	PackageName string    `json:"packageName"`
	Name        string    `json:"name"`
	File        string    `json:"file"`
	Line        int       `json:"line"`
	Fields      []goField `json:"fields"`
}
type goConst struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	File  string `json:"file"`
	Line  int    `json:"line"`
}
type goMethod struct {
	Name  string `json:"name"`
	Arity int    `json:"arity"`
	File  string `json:"file"`
	Line  int    `json:"line"`
}
type report struct {
	Methods    []goMethod `json:"methods"`
	Consts     []goConst  `json:"consts"`
	Structs    []goStruct `json:"structs"`
	KnownCodes []string   `json:"knownCodes"`
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

func receiverName(expr ast.Expr) string {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	id, _ := expr.(*ast.Ident)
	if id == nil {
		return ""
	}
	return id.Name
}

func paramArity(params *ast.FieldList) int {
	count := 0
	for _, field := range params.List {
		count += max(1, len(field.Names))
	}
	return count
}

func stringValue(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(lit.Value)
	return value, err == nil
}

func structFields(st *ast.StructType) []goField {
	fields := make([]goField, 0)
	for _, f := range st.Fields.List {
		tagName, optional := "", false
		if f.Tag != nil {
			raw, err := strconv.Unquote(f.Tag.Value)
			if err != nil {
				panic(fmt.Sprintf("invalid struct tag %s: %v", f.Tag.Value, err))
			}
			if tag, ok := reflect.StructTag(raw).Lookup("json"); ok {
				parts := strings.Split(tag, ",")
				if parts[0] == "-" {
					continue
				}
				tagName, optional = parts[0], slices.Contains(parts[1:], "omitempty")
			}
		}
		for _, name := range f.Names {
			if !ast.IsExported(name.Name) {
				continue
			}
			jsonName := tagName
			if jsonName == "" {
				jsonName = name.Name
			}
			fields = append(fields, goField{GoName: name.Name, JSONName: jsonName, Optional: optional})
		}
	}
	return fields
}

func caseIdents(body *ast.BlockStmt) []string {
	seen := make([]string, 0)
	ast.Inspect(body, func(node ast.Node) bool {
		clause, ok := node.(*ast.CaseClause)
		if !ok {
			return true
		}
		for _, expr := range clause.List {
			ast.Inspect(expr, func(inner ast.Node) bool {
				if id, ok := inner.(*ast.Ident); ok {
					seen = append(seen, id.Name)
				}
				return true
			})
		}
		return false
	})
	return seen
}

func goFiles() []string {
	files := make([]string, 0)
	err := filepath.WalkDir("internal", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			files = append(files, filepath.ToSlash(path))
		}
		return nil
	})
	if err != nil {
		fail(err)
	}
	return files
}

func main() {
	out := report{Methods: []goMethod{}, Consts: []goConst{}, Structs: []goStruct{}, KnownCodes: []string{}}
	fset := token.NewFileSet()
	for _, path := range goFiles() {
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			fail(err)
		}
		line := func(pos token.Pos) int { return fset.Position(pos).Line }
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name.Name == "knownCode" && d.Body != nil && d.Recv == nil {
					out.KnownCodes = append(out.KnownCodes, caseIdents(d.Body)...)
				}
				if !strings.HasPrefix(path, "internal/app/") || d.Recv == nil || len(d.Recv.List) == 0 ||
					receiverName(d.Recv.List[0].Type) != "App" || !ast.IsExported(d.Name.Name) {
					continue
				}
				out.Methods = append(out.Methods, goMethod{
					Name: d.Name.Name, Arity: paramArity(d.Type.Params), File: path, Line: line(d.Name.Pos()),
				})
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.ValueSpec:
						if d.Tok != token.CONST {
							continue
						}
						for i, name := range s.Names {
							if !ast.IsExported(name.Name) || i >= len(s.Values) {
								continue
							}
							if value, ok := stringValue(s.Values[i]); ok {
								out.Consts = append(out.Consts, goConst{Name: name.Name, Value: value, File: path, Line: line(name.Pos())})
							}
						}
					case *ast.TypeSpec:
						st, ok := s.Type.(*ast.StructType)
						if d.Tok != token.TYPE || !ok {
							continue
						}
						out.Structs = append(out.Structs, goStruct{
							PackageName: file.Name.Name, Name: s.Name.Name, File: path,
							Line: line(s.Name.Pos()), Fields: structFields(st),
						})
					}
				}
			}
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		fail(err)
	}
	fmt.Println(string(encoded))
}

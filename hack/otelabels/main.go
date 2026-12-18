// otelabels adds the Ginkgo labels and Serial decorators that OTE's native Ginkgo conventions require for
// the [tags] in spec and container texts. It edits each Ginkgo node whose own text carries the tags, so the
// label sits beside the text that implies it and is inherited by nested specs as Ginkgo labels are.
//
// Usage: go run ./hack/otelabels [-n] <dir>...
//
// Texts that are not built from string literals (variables, function calls other than fmt.Sprintf) are left
// alone; `openshift-tests verify` reports anything still missing.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
)

const ginkgoImport = "github.com/onsi/ginkgo/v2"

var nodeFuncs = map[string]bool{
	"Describe": true, "FDescribe": true, "PDescribe": true, "XDescribe": true,
	"Context": true, "FContext": true, "PContext": true, "XContext": true,
	"When": true, "FWhen": true, "PWhen": true, "XWhen": true,
	"It": true, "FIt": true, "PIt": true, "XIt": true,
	"Specify": true, "FSpecify": true, "PSpecify": true, "XSpecify": true,
	"DescribeTable": true, "FDescribeTable": true, "PDescribeTable": true, "XDescribeTable": true,
	"DescribeTableSubtree": true, "FDescribeTableSubtree": true, "PDescribeTableSubtree": true, "XDescribeTableSubtree": true,
	"Entry": true, "FEntry": true, "PEntry": true, "XEntry": true,
}

type insertion struct {
	offset int
	text   string
}

func main() {
	dryRun := flag.Bool("n", false, "print the files that would change without writing them")
	flag.Parse()

	changed := 0
	for _, root := range flag.Args() {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "vendor" || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") {
				return nil
			}
			ok, err := rewriteFile(path, *dryRun)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			if ok {
				changed++
				fmt.Println(path)
			}
			return nil
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	fmt.Fprintf(os.Stderr, "%d files changed\n", changed)
}

func rewriteFile(path string, dryRun bool) (bool, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return false, err
	}

	alias, ok := ginkgoAlias(file)
	if !ok {
		return false, nil
	}
	qualify := func(name string) string {
		if alias == "." {
			return name
		}
		return alias + "." + name
	}
	consts, err := packageConsts(filepath.Dir(path))
	if err != nil {
		return false, err
	}

	var inserts []insertion
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 || !nodeFuncs[ginkgoFunc(call.Fun, alias)] {
			return true
		}
		text, ok := staticText(call.Args[0], consts)
		if !ok {
			return true
		}

		existing, labelCall, hasSerial := decorators(call.Args[1:], alias)
		var missing []string
		for _, label := range ginkgo.RequiredLabels(text) {
			// Tags with a formatting verb or a non-literal part are only known at runtime.
			if !existing[label] && !strings.ContainsAny(label, "%\x00") {
				missing = append(missing, label)
			}
		}
		needSerial := strings.Contains(text, "[Serial]") && !hasSerial

		after := fset.Position(call.Args[0].End()).Offset
		var add []string
		if len(missing) > 0 {
			quoted := make([]string, len(missing))
			for i, l := range missing {
				quoted[i] = strconv.Quote(l)
			}
			if labelCall != nil {
				prefix := ", "
				if len(labelCall.Args) == 0 {
					prefix = ""
				}
				inserts = append(inserts, insertion{fset.Position(labelCall.Rparen).Offset, prefix + strings.Join(quoted, ", ")})
			} else {
				add = append(add, qualify("Label")+"("+strings.Join(quoted, ", ")+")")
			}
		}
		if needSerial {
			add = append(add, qualify("Serial"))
		}
		if len(add) > 0 {
			inserts = append(inserts, insertion{after, ", " + strings.Join(add, ", ")})
		}
		return true
	})
	if len(inserts) == 0 {
		return false, nil
	}

	sort.SliceStable(inserts, func(i, j int) bool { return inserts[i].offset > inserts[j].offset })
	out := append([]byte(nil), src...)
	for _, ins := range inserts {
		out = append(out[:ins.offset], append([]byte(ins.text), out[ins.offset:]...)...)
	}
	formatted, err := format.Source(out)
	if err != nil {
		return false, fmt.Errorf("formatting rewritten source: %w", err)
	}
	if bytes.Equal(formatted, src) {
		return false, nil
	}
	if dryRun {
		return true, nil
	}
	return true, os.WriteFile(path, formatted, 0o644)
}

func ginkgoAlias(file *ast.File) (string, bool) {
	for _, imp := range file.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p != ginkgoImport {
			continue
		}
		if imp.Name == nil {
			return "ginkgo", true
		}
		if imp.Name.Name == "_" {
			return "", false
		}
		return imp.Name.Name, true
	}
	return "", false
}

func ginkgoFunc(fun ast.Expr, alias string) string {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		if x, ok := f.X.(*ast.Ident); ok && x.Name == alias {
			return f.Sel.Name
		}
	case *ast.Ident:
		if alias == "." {
			return f.Name
		}
	}
	return ""
}

// decorators returns the literal labels already given to a node, its Label call to extend, and whether it is
// already Serial.
func decorators(args []ast.Expr, alias string) (map[string]bool, *ast.CallExpr, bool) {
	labels := map[string]bool{}
	var labelCall *ast.CallExpr
	serial := false
	for _, arg := range args {
		switch a := arg.(type) {
		case *ast.CallExpr:
			if ginkgoFunc(a.Fun, alias) != "Label" {
				continue
			}
			labelCall = a
			for _, l := range a.Args {
				if lit, ok := l.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if s, err := strconv.Unquote(lit.Value); err == nil {
						labels[s] = true
					}
				}
			}
		case *ast.SelectorExpr, *ast.Ident:
			if ginkgoFunc(a, alias) == "Serial" {
				serial = true
			}
		}
	}
	return labels, labelCall, serial
}

var constsByDir = map[string]map[string]string{}

// packageConsts collects the string constants of the package in dir, which some tests use to share tags
// between specs in different files.
func packageConsts(dir string) (map[string]string, error) {
	if consts, ok := constsByDir[dir]; ok {
		return consts, nil
	}
	consts := map[string]string{}
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	// Constants may refer to each other in any order, so resolve until nothing new is learned.
	var files []*ast.File
	for _, p := range paths {
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	for {
		before := len(consts)
		for _, f := range files {
			stringConsts(f, consts)
		}
		if len(consts) == before {
			break
		}
	}
	constsByDir[dir] = consts
	return consts, nil
}

func stringConsts(file *ast.File, consts map[string]string) {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if i < len(vs.Values) {
					if s, ok := staticText(vs.Values[i], consts); ok {
						consts[name.Name] = s
					}
				}
			}
		}
	}
}

// staticText returns the literal parts of a text expression. Parts it cannot evaluate contribute nothing,
// which can only lose tags, never invent them.
func staticText(expr ast.Expr, consts map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.Ident:
		s, ok := consts[e.Name]
		return s, ok
	case *ast.ParenExpr:
		return staticText(e.X, consts)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		l, lok := staticText(e.X, consts)
		r, rok := staticText(e.Y, consts)
		// A non-literal part splits the text, so it must not join tags across it.
		return l + "\x00" + r, lok || rok
	case *ast.CallExpr:
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok && len(e.Args) > 0 {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "fmt" && sel.Sel.Name == "Sprintf" {
				return staticText(e.Args[0], consts)
			}
		}
	}
	return "", false
}

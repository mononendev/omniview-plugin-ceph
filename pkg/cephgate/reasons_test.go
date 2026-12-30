package cephgate

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// Every reason of the gate is a sentence that a person reads, also inside the answer of a change of several OSDs that
// went in part: it starts with a capital letter, and it never says that nothing was changed or sent, which is the
// plugin's to say for the whole change. Every call of refuse and every reason the gate builds are read here.
func TestEveryReasonOfTheGateIsASentence(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	n := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "refuse" {
				return true
			}
			n++
			at := fset.Position(call.Pos())
			text, ok := firstText(call.Args[0])
			switch {
			case !ok:
				t.Errorf("%s: a reason that does not begin with a text of its own; wrap it in sentence()", at)
			case text == "":
			case strings.HasPrefix(text, "%d"):
				// A number.
			case !unicode.IsUpper([]rune(text)[0]):
				t.Errorf("%s: the reason %q begins with a small letter", at, text)
			}
			return true
		})
		ast.Inspect(f, func(node ast.Node) bool {
			lit, ok := node.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			text, _ := strconv.Unquote(lit.Value)
			if strings.Contains(text, "Nothing was sent") || strings.Contains(text, "Nothing was changed") {
				t.Errorf("%s: %q: a reason does not say that nothing was sent", fset.Position(lit.Pos()), text)
			}
			return true
		})
	}
	if n < 30 {
		t.Fatalf("only %d calls of refuse found", n)
	}
	if sentence("the OSD map could not be read") != "The OSD map could not be read" {
		t.Fatal("sentence does not begin with a capital")
	}
}

// firstText is the text a reason begins with: a literal, the format of fmt.Sprintf, the left of a +, or "" for a call of
// sentence, which makes the first letter a capital.
func firstText(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(e.Value)
		return s, err == nil && s != ""
	case *ast.BinaryExpr:
		return firstText(e.X)
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "sentence" {
			return "", true
		}
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Sprintf" && len(e.Args) > 0 {
			return firstText(e.Args[0])
		}
	}
	return "", false
}

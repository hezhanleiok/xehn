//go:build windows

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
)

// TestEveryTranslatedLiteralHasAnEntry walks the package sources and asserts
// that every Chinese string passed to tr()/trf() has an English twin.
//
// A missing entry is invisible in the Chinese build and only shows up as a
// stray Chinese label in the English one, which is exactly the kind of defect
// nobody notices until a screenshot is taken. Parsing the AST rather than
// grepping also catches strings that a future refactor moves into a variable.
func TestEveryTranslatedLiteralHasAnEntry(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var missing []string
	seen := map[string]bool{}

	for _, name := range files {
		if strings.HasPrefix(name, "gui_i18n") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			id, ok := call.Fun.(*ast.Ident)
			if !ok || (id.Name != "tr" && id.Name != "trf") {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			key := unquote(lit.Value)
			if !hasHan(key) || seen[key] {
				return true
			}
			seen[key] = true
			table := enStrings
			if id.Name == "trf" {
				table = enFormats
			}
			if _, ok := table[key]; !ok {
				missing = append(missing, id.Name+"(\""+key+"\") in "+name)
			}
			return true
		})
	}

	if len(missing) > 0 {
		t.Errorf("%d UI strings have no English translation:\n  %s",
			len(missing), strings.Join(missing, "\n  "))
	}
}

// TestEnglishTablesAgreeOnVerbs catches a translation that reorders or drops a
// fmt verb, which turns into "%!d(MISSING)" on screen at runtime.
func TestEnglishTablesAgreeOnVerbs(t *testing.T) {
	for k, v := range enFormats {
		if verbs(k) != verbs(v) {
			t.Errorf("verb mismatch for %q -> %q (%d vs %d)", k, v, verbs(k), verbs(v))
		}
	}
}

// TestNoStrayChineseInEnglishTables: the English column must not silently keep
// a Chinese value (a copy-paste mistake that looks translated).
func TestNoStrayChineseInEnglishTables(t *testing.T) {
	for k, v := range enStrings {
		if hasHan(v) && !hasHan(k) {
			t.Errorf("%q -> %q: the English value still contains Chinese", k, v)
		}
	}
}

// verbs counts fmt verbs, ignoring the literal %% escape.
func verbs(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		if i+1 < len(s) && s[i+1] == '%' {
			i++
			continue
		}
		n++
	}
	return n
}

func hasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// unquote strips the Go string literal quotes and unescapes the common cases.
func unquote(lit string) string {
	if len(lit) < 2 {
		return lit
	}
	body := lit[1 : len(lit)-1]
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' && i+1 < len(body) {
			i++
			switch body[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			default:
				b.WriteByte('\\')
				b.WriteByte(body[i])
			}
			continue
		}
		b.WriteByte(body[i])
	}
	return b.String()
}

package conform

import (
	"go/ast"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestHasTableLine(t *testing.T) {
	for _, tt := range []struct {
		doc  string
		want bool
	}{
		{"Row is one row.\n\nTable: rows", true},
		{"Table: -", true},
		{"  Table: rows_2  ", true},
		{"Table: rows\t", true},
		{"Table:rows", false},
		{"Table:  rows", false},
		{"Table: Rows", false},
		{"Table: rows extra", false},
		{"Table: public.rows", false},
		{"Row is one row.", false},
	} {
		doc := &ast.CommentGroup{List: []*ast.Comment{}}
		for l := range strings.SplitSeq(tt.doc, "\n") {
			doc.List = append(doc.List, &ast.Comment{Text: "// " + l})
		}
		if got := hasTableLine(doc); got != tt.want {
			t.Errorf("hasTableLine(%q) = %v, want %v", tt.doc, got, tt.want)
		}
	}
	if hasTableLine(nil) {
		t.Error("nil doc has a Table line")
	}
}

// kit/schemadoc renders the Table: line conform demands; its tableLine is this one's twin.
func TestTableLineTwinInSchemadoc(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "kit", "schemadoc", "entities.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?m)^var tableLine = regexp.MustCompile\\(`([^`]*)`\\)$").FindSubmatch(src)
	if m == nil {
		t.Fatal("kit/schemadoc/entities.go: no tableLine")
	}
	if got := string(m[1]); got != tableLine.String() {
		t.Errorf("kit/schemadoc tableLine = %q, conform's = %q: keep the twins equal", got, tableLine.String())
	}
}

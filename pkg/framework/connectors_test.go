package framework_test

import (
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// A binary built with "paymux build" runs on the framework: it must carry
// every connector the stock paymux binary does, or live accounts of a missing
// one stop working after a rebuild.
func TestFrameworkHasEveryBuiltInConnector(t *testing.T) {
	imports := func(path string) map[string]bool {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, s := range f.Imports {
			if p, _ := strconv.Unquote(s.Path.Value); strings.Contains(p, "/paymux/connectors/") {
				out[p] = true
			}
		}
		return out
	}
	stock, fw := imports("../../cmd/paymux/connectors.go"), imports("framework.go")
	if len(stock) == 0 {
		t.Fatal("cmd/paymux imports no connectors")
	}
	for p := range stock {
		if !fw[p] {
			t.Errorf("pkg/framework does not import %s", p)
		}
	}
}

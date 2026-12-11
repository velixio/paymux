package httpapi_test

import (
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/httpapi"
)

type captureMux struct{ patterns []string }

func (c *captureMux) HandleFunc(p string, _ http.HandlerFunc) { c.patterns = append(c.patterns, p) }

// TestOpenAPIListsExactlyTheRegisteredRoutes keeps docs/openapi.yaml true: a
// route added without documentation, or documented but missing, fails.
func TestOpenAPIListsExactlyTheRegisteredRoutes(t *testing.T) {
	m := &captureMux{}
	(&httpapi.API{}).Register(m) // Register only binds method values
	var registered []string
	for _, p := range m.patterns {
		if strings.Contains(p, " ") { // skip the method-less /v1/ catch-all
			registered = append(registered, p)
		}
	}

	raw, err := os.ReadFile("../../docs/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var documented []string
	path := ""
	inPaths := false
	pathRE := regexp.MustCompile(`^  (/v1/\S+):$`)
	methodRE := regexp.MustCompile(`^    (get|post|put|patch|delete):$`)
	for _, line := range strings.Split(string(raw), "\n") {
		switch {
		case line == "paths:":
			inPaths = true
		case inPaths && line != "" && !strings.HasPrefix(line, " "):
			inPaths = false
		case inPaths && pathRE.MatchString(line):
			path = pathRE.FindStringSubmatch(line)[1]
		case inPaths && methodRE.MatchString(line):
			documented = append(documented, strings.ToUpper(methodRE.FindStringSubmatch(line)[1])+" "+path)
		}
	}
	sort.Strings(registered)
	sort.Strings(documented)
	if strings.Join(registered, "\n") != strings.Join(documented, "\n") {
		t.Fatalf("openapi.yaml out of sync\nregistered:\n%s\ndocumented:\n%s", strings.Join(registered, "\n"), strings.Join(documented, "\n"))
	}
	if !strings.HasPrefix(string(raw), "openapi: 3.1") {
		t.Error("spec must be OpenAPI 3.1")
	}
}

// errorTypesOfTheSpec lists Error.type's enum.
func errorTypesOfTheSpec(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile("../../docs/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(raw), "          required: [type, message, request_id]")
	if !ok {
		t.Fatal("Error schema not found")
	}
	_, after, _ = strings.Cut(after, "enum:\n")
	var out []string
	for _, line := range strings.Split(after, "\n") {
		v, ok := strings.CutPrefix(line, "                - ")
		if !ok {
			break
		}
		out = append(out, v)
	}
	return out
}

// TestOpenAPIErrorTypesCoverWhatTheHandlersAnswer: a typed client built from
// the spec must be able to decode every error type the API sends.
func TestOpenAPIErrorTypesCoverWhatTheHandlersAnswer(t *testing.T) {
	enum := errorTypesOfTheSpec(t)
	seen := map[string]bool{}
	for _, e := range enum {
		if seen[e] {
			t.Errorf("Error.type lists %q twice", e)
		}
		seen[e] = true
	}
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	failRE := regexp.MustCompile(`\bfail\([^"\n]*"([a-z][a-z_]+)"`)
	typRE := regexp.MustCompile(`status, typ = [^"\n]*"([a-z][a-z_]+)"`)
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, re := range []*regexp.Regexp{failRE, typRE} {
			for _, m := range re.FindAllStringSubmatch(string(src), -1) {
				if !seen[m[1]] {
					t.Errorf("%s answers error type %q, which docs/openapi.yaml's Error.type does not list", f.Name(), m[1])
				}
			}
		}
	}
	// The store codes of the import and of a refund of a store payment, by name.
	for _, want := range []string{"account_mismatch", "already_attached", "environment_mismatch", "invalid_transaction", "provider_unavailable", "refund_made_by_store"} {
		if !seen[want] {
			t.Errorf("Error.type lacks %q", want)
		}
	}
}

// operationResponses returns the response codes the spec declares for an operation.
func operationResponses(t *testing.T, path, method string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile("../../docs/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(raw), "\n  "+path+":")
	if !ok {
		t.Fatalf("%s is not in the spec", path)
	}
	_, after, ok = strings.Cut(after, "\n    "+method+":\n")
	if !ok {
		t.Fatalf("%s %s is not in the spec", method, path)
	}
	_, after, ok = strings.Cut(after, "      responses:\n")
	if !ok {
		t.Fatalf("%s %s has no responses", method, path)
	}
	codes := map[string]bool{}
	codeRE := regexp.MustCompile(`^        "(\d{3})":`)
	for _, line := range strings.Split(after, "\n") {
		if m := codeRE.FindStringSubmatch(line); m != nil {
			codes[m[1]] = true
		} else if line != "" && !strings.HasPrefix(line, "        ") {
			break // the next operation or path
		}
	}
	return codes
}

func TestOpenAPIDeclaresTheResponsesOfTheStoreEndpoints(t *testing.T) {
	imp := operationResponses(t, "/v1/subscriptions/import", "post")
	for _, c := range []string{"200", "201", "400", "401", "403", "409", "422", "502"} {
		if !imp[c] {
			t.Errorf("POST /v1/subscriptions/import declares no %s response", c)
		}
	}
	if ref := operationResponses(t, "/v1/payments/{id}/refunds", "post"); !ref["422"] {
		t.Error("POST /v1/payments/{id}/refunds declares no 422 (refund_made_by_store)")
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBaseURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://pay.example.com":   "https://pay.example.com",
		"https://pay.example.com/":  "https://pay.example.com",
		"http://127.0.0.1:8080":     "http://127.0.0.1:8080",
		"http://localhost:8080":     "http://localhost:8080",
		"http://[::1]:8080":         "http://[::1]:8080",
		"":                          "",
		"http://pay.example.com":    "",
		"https://u:p@pay.example":   "",
		"https://pay.example.com/x": "",
		"https://pay.example.com?a": "",
		"ftp://pay.example.com":     "",
		"pay.example.com":           "",
	} {
		got, err := baseURL(raw)
		if want == "" && err == nil || want != "" && (err != nil || got != want) {
			t.Errorf("%q: %q %v", raw, got, err)
		}
	}
}

func TestReadTokenFileRefusesLooseModes(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tok")
	if err := os.WriteFile(p, []byte("pmat_abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readTokenFile(p); err == nil {
		t.Fatal("0644 accepted")
	}
	_ = os.Chmod(p, 0o600)
	if tok, err := readTokenFile(p); err != nil || tok != "pmat_abc" {
		t.Fatalf("%q %v", tok, err)
	}
	_ = os.WriteFile(p, []byte("vsat_abc"), 0o600)
	if _, err := readTokenFile(p); err == nil {
		t.Fatal("foreign token accepted")
	}
	if _, err := readTokenFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
	_ = os.WriteFile(p, []byte("pmat_abc"), 0o600)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readTokenFile(link); err == nil {
		t.Fatal("symlink followed")
	}
}

type seen struct {
	method, path, query, auth, body string
}

func fakeHub(t *testing.T, status int, reply string, got *seen) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got = seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), string(b)}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func resultText(t *testing.T, res map[string]any) (string, bool) {
	t.Helper()
	content := res["content"].([]map[string]any)
	return content[0]["text"].(string), res["isError"].(bool)
}

func TestCallMapsToolsToRoutes(t *testing.T) {
	var got seen
	srv := fakeHub(t, 200, `{"ok":true}`, &got)
	s := &server{base: srv.URL, token: "pmat_x", client: newClient()}

	text, isErr := resultText(t, s.call(t.Context(), "list_payments", map[string]any{"status": "needs_review", "limit": float64(10)}))
	if isErr || text != untrustedNote+`{"ok":true}` || got.method != "GET" || got.path != "/dashboard/agent/v1/payments" ||
		got.query != "limit=10&status=needs_review" || got.auth != "Bearer pmat_x" {
		t.Fatalf("list: %q %+v", text, got)
	}
	_, isErr = resultText(t, s.call(t.Context(), "approve_payment", map[string]any{"id": "pay_1", "expected_version": float64(3)}))
	if isErr || got.method != "POST" || got.path != "/dashboard/agent/v1/payments/pay_1/approve" || got.body != `{"expected_version":3}` {
		t.Fatalf("approve: %+v", got)
	}

	got = seen{}
	for name, args := range map[string]map[string]any{
		"path traversal":   {"id": "../users", "expected_version": float64(1)},
		"slash":            {"id": "pay_1/../x", "expected_version": float64(1)},
		"no version":       {"id": "pay_1"},
		"unknown argument": {"id": "pay_1", "expected_version": float64(1), "amount": float64(5)},
	} {
		if _, isErr := resultText(t, s.call(t.Context(), "approve_payment", args)); !isErr {
			t.Errorf("%s accepted", name)
		}
	}
	if _, isErr := resultText(t, s.call(t.Context(), "refund_payment", map[string]any{})); !isErr {
		t.Error("unknown tool accepted")
	}
	if got.method != "" {
		t.Fatalf("a refused call reached the hub: %+v", got)
	}
}

func TestCallReportsHTTPErrorsAndNeverFollowsRedirects(t *testing.T) {
	var got seen
	srv := fakeHub(t, 409, `{"error":"version_conflict"}`, &got)
	s := &server{base: srv.URL, token: "pmat_x", client: newClient()}
	text, isErr := resultText(t, s.call(t.Context(), "sync_payment", map[string]any{"id": "pay_1", "expected_version": float64(1)}))
	if !isErr || !strings.HasPrefix(text, untrustedNote+"HTTP 409") {
		t.Fatalf("%q %v", text, isErr)
	}

	var elsewhere seen
	other := fakeHub(t, 200, "stolen", &elsewhere)
	redirect := httptest.NewServer(http.RedirectHandler(other.URL+"/x", http.StatusFound))
	defer redirect.Close()
	s = &server{base: redirect.URL, token: "pmat_x", client: newClient()}
	if _, isErr := resultText(t, s.call(t.Context(), "get_payment", map[string]any{"id": "pay_1"})); !isErr {
		t.Fatal("redirect followed as success")
	}
	if elsewhere.method != "" {
		t.Fatal("the redirect target was contacted")
	}
}

func TestServeSpeaksJSONRPC(t *testing.T) {
	s := &server{base: "http://127.0.0.1:1", token: "pmat_x", client: newClient()}
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"nope"}`,
		`not json`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := s.serve(strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("%d responses:\n%s", len(lines), out.String())
	}
	var list struct {
		Result struct {
			Tools []struct{ Name string } `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal([]byte(lines[1]), &list)
	var names []string
	for _, tl := range list.Result.Tools {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "list_payments,get_payment,approve_payment,reject_payment,sync_payment" {
		t.Fatalf("tools: %v", names)
	}
	if !strings.Contains(lines[2], "-32601") || !strings.Contains(lines[3], "-32700") {
		t.Fatalf("errors: %s / %s", lines[2], lines[3])
	}
	if strings.Contains(out.String(), "pmat_x") {
		t.Fatal("token in output")
	}
}

func TestToolsCarrySafetyAnnotations(t *testing.T) {
	for _, tl := range toolList() {
		a := tl["annotations"].(map[string]any)
		name := tl["name"].(string)
		write := strings.HasPrefix(name, "approve_") || strings.HasPrefix(name, "reject_") || strings.HasPrefix(name, "sync_")
		if a["readOnlyHint"].(bool) == write {
			t.Errorf("%s readOnlyHint %v", name, a["readOnlyHint"])
		}
		if destructive := name == "approve_payment" || name == "reject_payment"; a["destructiveHint"].(bool) != destructive {
			t.Errorf("%s destructiveHint %v", name, a["destructiveHint"])
		}
	}
}

func TestCallRefusesAnOversizedAnswer(t *testing.T) {
	var got seen
	srv := fakeHub(t, 200, strings.Repeat("x", maxResponse+1), &got)
	s := &server{base: srv.URL, token: "pmat_x", client: newClient()}
	if text, isErr := resultText(t, s.call(t.Context(), "list_payments", map[string]any{})); !isErr || !strings.Contains(text, "larger than") {
		t.Fatalf("%.80q %v", text, isErr)
	}
}

func TestInitializeEchoesASupportedVersion(t *testing.T) {
	s := &server{}
	for asked, want := range map[string]string{"2025-03-26": "2025-03-26", "1999-01-01": protocolLatest} {
		r := s.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + asked + `"}}`))
		if got := r.Result.(map[string]any)["protocolVersion"]; got != want {
			t.Errorf("%s: %v", asked, got)
		}
	}
}

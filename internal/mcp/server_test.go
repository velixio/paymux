package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/authz"
)

func testServer(c Caller) *Server {
	noop := func(context.Context, Caller, json.RawMessage) (any, error) { return map[string]any{"ok": true}, nil }
	return &Server{
		Base: "https://hub.example.com/",
		Tools: []Tool{
			{Name: "read_it", Scope: "read", Action: authz.PaymentRead, Call: noop},
			{Name: "cancel_it", Scope: "payments", Action: authz.PaymentCancel, Mutates: true, Call: noop},
		},
		Auth: func(http.ResponseWriter, *http.Request) (Caller, bool) { return c, true },
	}
}

func post(s *Server, body, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("not JSON: %q", w.Body.String())
	}
	return m
}

var reader = Caller{Scopes: []string{"read"}, Actions: []authz.Action{authz.PaymentRead}}

func TestInitializeEchoesSupportedVersion(t *testing.T) {
	s := testServer(reader)
	for in, want := range map[string]string{"2025-03-26": "2025-03-26", "1999-01-01": "2025-06-18"} {
		m := decode(t, post(s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+in+`"}}`, ""))
		res := m["result"].(map[string]any)
		if res["protocolVersion"] != want {
			t.Errorf("%s: got %v", in, res["protocolVersion"])
		}
		if res["serverInfo"].(map[string]any)["name"] != "paymux" || res["instructions"] != UntrustedNote {
			t.Errorf("result %v", res)
		}
	}
}

func TestToolsListFiltersByCaller(t *testing.T) {
	names := func(c Caller) []string {
		m := decode(t, post(testServer(c), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, ""))
		var out []string
		for _, x := range m["result"].(map[string]any)["tools"].([]any) {
			out = append(out, x.(map[string]any)["name"].(string))
		}
		return out
	}
	if got := names(reader); len(got) != 1 || got[0] != "read_it" {
		t.Errorf("reader sees %v", got)
	}
	// Scope granted but the role no longer grants the action: hidden too.
	if got := names(Caller{Scopes: []string{"read", "payments"}, Actions: []authz.Action{authz.PaymentRead}}); len(got) != 1 {
		t.Errorf("downgraded sees %v", got)
	}
	full := Caller{Scopes: []string{"read", "payments"}, Actions: []authz.Action{authz.PaymentRead, authz.PaymentCancel}}
	if got := names(full); len(got) != 2 {
		t.Errorf("full sees %v", got)
	}
}

func TestCallDeniedTool(t *testing.T) {
	m := decode(t, post(testServer(reader), `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cancel_it","arguments":{}}}`, ""))
	res := m["result"].(map[string]any)
	if res["isError"] != true {
		t.Fatalf("result %v", res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.HasPrefix(text, UntrustedNote) || !strings.Contains(text, `"error":"insufficient_scope"`) {
		t.Errorf("text %q", text)
	}
	ok := decode(t, post(testServer(reader), `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_it"}}`, ""))
	if ok["result"].(map[string]any)["isError"] != false {
		t.Errorf("allowed call %v", ok)
	}
}

func TestBatchRefused(t *testing.T) {
	m := decode(t, post(testServer(reader), `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, ""))
	if m["error"].(map[string]any)["code"] != float64(-32600) {
		t.Errorf("got %v", m)
	}
}

func TestForeignOriginRefused(t *testing.T) {
	s := testServer(reader)
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	if w := post(s, body, "https://evil.example"); w.Code != http.StatusForbidden {
		t.Errorf("foreign origin: %d", w.Code)
	}
	if w := post(s, body, "https://hub.example.com"); w.Code != http.StatusOK {
		t.Errorf("same origin: %d", w.Code)
	}
	if w := post(s, body, ""); w.Code != http.StatusOK {
		t.Errorf("no origin: %d", w.Code)
	}
}

func TestNotificationGets202(t *testing.T) {
	w := post(testServer(reader), `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "")
	if w.Code != http.StatusAccepted || w.Body.Len() != 0 {
		t.Errorf("%d %q", w.Code, w.Body.String())
	}
}

func TestUnknownMethod(t *testing.T) {
	m := decode(t, post(testServer(reader), `{"jsonrpc":"2.0","id":1,"method":"nope"}`, ""))
	if m["error"].(map[string]any)["code"] != float64(-32601) {
		t.Errorf("got %v", m)
	}
}

func TestToolWithoutScopeOrActionFailsClosed(t *testing.T) {
	c := Caller{Scopes: []string{"read"}, Actions: []authz.Action{authz.PaymentRead}}
	for _, tl := range []Tool{{Name: "a"}, {Name: "b", Scope: "read"}, {Name: "c", Action: authz.PaymentRead}} {
		if c.Allowed(tl) {
			t.Errorf("%s allowed", tl.Name)
		}
	}
}

func TestToolFailureIsLoggedNotShown(t *testing.T) {
	var buf strings.Builder
	s := testServer(Caller{GrantID: "ogr_1", Scopes: []string{"read"}, Actions: []authz.Action{authz.PaymentRead}})
	s.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	s.Tools = []Tool{{Name: "boom", Scope: "read", Action: authz.PaymentRead,
		Call: func(context.Context, Caller, json.RawMessage) (any, error) { return nil, errors.New("db exploded") }}}
	w := post(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"boom","arguments":{"secret":"x"}}}`, "")
	if strings.Contains(w.Body.String(), "db exploded") || !strings.Contains(w.Body.String(), "internal error") {
		t.Errorf("client saw %s", w.Body.String())
	}
	if l := buf.String(); !strings.Contains(l, "boom") || !strings.Contains(l, "db exploded") || !strings.Contains(l, "ogr_1") || strings.Contains(l, "secret") {
		t.Errorf("log %q", l)
	}
}

func TestProtocolHardening(t *testing.T) {
	s := testServer(reader)
	if w := post(s, `{"jsonrpc":"2.0","id":1,"result":{}}`, ""); w.Code != http.StatusAccepted {
		t.Errorf("client response: %d", w.Code)
	}
	m := decode(t, post(s, `{"jsonrpc":"1.0","id":1,"method":"ping"}`, ""))
	if m["error"].(map[string]any)["code"] != float64(-32600) {
		t.Errorf("bad jsonrpc: %v", m)
	}
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	r.Header.Set("MCP-Protocol-Version", "1999-01-01")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad protocol version: %d", w.Code)
	}
	m = decode(t, post(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"<script>"}}`, ""))
	if strings.Contains(w2s(m), "script") {
		t.Errorf("unknown tool echoed: %v", m)
	}
}

func w2s(m map[string]any) string { b, _ := json.Marshal(m); return string(b) }

func TestOversizedBodyRefused(t *testing.T) {
	m := decode(t, post(testServer(reader), `{"jsonrpc":"2.0","id":1,"method":"ping","params":"`+strings.Repeat("a", 1<<20)+`"}`, ""))
	if m["error"] == nil {
		t.Errorf("got %v", m)
	}
}

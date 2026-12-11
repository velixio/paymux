package appstore

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

func TestHistoryPaginates(t *testing.T) {
	f := newFixture(t, "Sandbox")
	var tokens []string
	var bodies []map[string]int64
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/inApps/v1/notifications/history" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var b map[string]int64
		_ = json.Unmarshal(raw, &b)
		bodies = append(bodies, b)
		tok := r.URL.Query().Get("paginationToken")
		tokens = append(tokens, tok)
		if tok == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"hasMore": true, "paginationToken": "page 2/x",
				"notificationHistory": []any{map[string]any{"signedPayload": "p1"}, map[string]any{"signedPayload": "p2"}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"hasMore": false,
			"notificationHistory": []any{map[string]any{"signedPayload": "p3"}}})
	}
	since := testNow.Add(-48 * time.Hour)
	reqs, err := f.conn.BackfillEvents(context.Background(), since, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	var env struct {
		SignedPayload string `json:"signedPayload"`
	}
	for i, want := range []string{"p1", "p2", "p3"} {
		if err := json.Unmarshal(reqs[i].Body, &env); err != nil || env.SignedPayload != want || reqs[i].Method != http.MethodPost {
			t.Errorf("request %d: %s (%v)", i, reqs[i].Body, err)
		}
	}
	if len(tokens) != 2 || tokens[0] != "" || tokens[1] != "page 2/x" {
		t.Errorf("pagination tokens %q", tokens)
	}
	if bodies[0]["startDate"] != since.UnixMilli() || bodies[0]["endDate"] != testNow.UnixMilli() {
		t.Errorf("window %v, want %d..%d", bodies[0], since.UnixMilli(), testNow.UnixMilli())
	}
}

func TestHistoryWindowIsCappedAt180Days(t *testing.T) {
	f := newFixture(t, "Sandbox")
	var start int64
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		var b map[string]int64
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &b)
		start = b["startDate"]
		_, _ = w.Write([]byte(`{"hasMore":false,"notificationHistory":[]}`))
	}
	if _, err := f.conn.BackfillEvents(context.Background(), testNow.AddDate(-1, 0, 0), testNow); err != nil {
		t.Fatal(err)
	}
	if age := testNow.Sub(time.UnixMilli(start)); age > 180*24*time.Hour || age < 170*24*time.Hour {
		t.Errorf("window starts %v ago, want just under 180 days", age)
	}
}

func TestHistoryAppleFailure(t *testing.T) {
	f := newFixture(t, "Sandbox")
	f.handler = func(w http.ResponseWriter, r *http.Request) { http.Error(w, "{}", 500) }
	if _, err := f.conn.BackfillEvents(context.Background(), testNow.Add(-time.Hour), testNow); err == nil {
		t.Error("an Apple failure must be an error, not an empty history")
	}
	var _ connector.EventBackfiller = f.conn
}

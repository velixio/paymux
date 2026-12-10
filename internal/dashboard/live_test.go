package dashboard

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestDashboardEventStreamResumesAndScopesMode(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, func(o *Options) {
			o.LivePollInterval = time.Millisecond
			o.LiveHeartbeatInterval = time.Millisecond
		})
		viewer := e.roleClient("viewer")
		now := e.clk.Now()
		if err := db.Write(ctx, func(tx store.Tx) error {
			for _, event := range []store.EventRow{
				{ID: "evt_z", OrgID: store.DefaultOrgID, AppID: "app_live", Mode: "live", Type: "payment.created", ObjectType: "payment", ObjectID: "pay_old", ObjectVersion: 1, Data: json.RawMessage(`{"secret":"not streamed"}`), CreatedAt: now},
				{ID: "evt_test", OrgID: store.DefaultOrgID, AppID: "app_test", Mode: "test", Type: "payment.succeeded", ObjectType: "payment", ObjectID: "pay_test", ObjectVersion: 2, Data: json.RawMessage(`{}`), CreatedAt: now},
				// A later insert in the same millisecond may have a lower UUIDv7 ID.
				{ID: "evt_a", OrgID: store.DefaultOrgID, AppID: "app_live", Mode: "live", Type: "payment.succeeded", ObjectType: "payment", ObjectID: "pay_live", ObjectVersion: 2, Data: json.RawMessage(`{"secret":"not streamed"}`), CreatedAt: now},
			} {
				if err := db.InsertEvent(ctx, tx, event); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		streamCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, e.srv.URL+"/dashboard/events", nil)
		req.Header.Set("Last-Event-ID", "evt_z")
		resp, err := viewer.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") || resp.Header.Get("X-Accel-Buffering") != "no" {
			t.Fatalf("stream response: %d %q", resp.StatusCode, resp.Header)
		}
		scanner := bufio.NewScanner(resp.Body)
		var lines []string
		for scanner.Scan() {
			line := scanner.Text()
			lines = append(lines, line)
			if strings.HasPrefix(line, "data: ") && !strings.Contains(line, "dashboard.sync") {
				break
			}
		}
		body := strings.Join(lines, "\n")
		if !strings.Contains(body, "id: evt_a") || !strings.Contains(body, `"object_id":"pay_live"`) ||
			strings.Contains(body, "pay_test") || strings.Contains(body, "not streamed") {
			t.Fatalf("stream body:\n%s", body)
		}
	})
}

func TestScopedLiveEventsOnlyTheirApps(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, func(o *Options) {
			o.LivePollInterval = time.Millisecond
			o.LiveHeartbeatInterval = time.Millisecond
		})
		a, _ := e.taxApp("alpha", supplierGSTIN)
		b, _ := e.taxApp("beta", supplierGSTIN)
		c := e.scopedTo("scoped@example.com", "viewer", a.ID)
		now := e.clk.Now()
		if err := db.Write(ctx, func(tx store.Tx) error {
			for i, ev := range []struct{ id, app, obj string }{
				{"evt_0", a.ID, "pay_old_a"}, {"evt_1", a.ID, "pay_of_a"}, {"evt_2", b.ID, "pay_of_b"},
			} {
				if err := db.InsertEvent(ctx, tx, store.EventRow{ID: ev.id, OrgID: store.DefaultOrgID, AppID: ev.app, Mode: "live",
					Type: "payment.succeeded", ObjectType: "payment", ObjectID: ev.obj, ObjectVersion: 1,
					Data: json.RawMessage(`{}`), CreatedAt: now.Add(time.Duration(i) * time.Millisecond)}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// read returns the stream until n heartbeats.
		read := func(lastID string, n int) string {
			t.Helper()
			streamCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, e.srv.URL+"/dashboard/events", nil)
			req.Header.Set("Last-Event-ID", lastID)
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			sc := bufio.NewScanner(resp.Body)
			var lines []string
			beats := 0
			for sc.Scan() {
				line := sc.Text()
				lines = append(lines, line)
				if strings.Contains(line, "dashboard.sync") {
					if beats++; beats >= n {
						break
					}
				}
			}
			return strings.Join(lines, "\n")
		}
		body := read("evt_0", 20)
		if !strings.Contains(body, "pay_of_a") || strings.Contains(body, "pay_of_b") {
			t.Fatalf("resume from visible event:\n%s", body)
		}
		// B's id is not visible: behaves like an unknown id, starting fresh
		// from the newest visible event, so nothing is replayed and B never sent.
		body = read("evt_2", 20)
		if strings.Contains(body, "pay_of_b") || strings.Contains(body, "pay_of_a") {
			t.Fatalf("resume from other app's event:\n%s", body)
		}
	})
}

// An open stream must not outlive the scope it was opened with.
func TestLiveStreamClosesWhenScopeChanges(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db, func(o *Options) {
			o.LivePollInterval = time.Millisecond
			o.LiveHeartbeatInterval = 5 * time.Millisecond
		})
		a, _ := e.taxApp("alpha", supplierGSTIN)
		b, _ := e.taxApp("beta", supplierGSTIN)
		c := e.scopedTo("scoped@example.com", "viewer", a.ID)
		streamCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, e.srv.URL+"/dashboard/events", nil)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		for beats := 0; beats < 3 && sc.Scan(); {
			if strings.Contains(sc.Text(), "dashboard.sync") {
				beats++
			}
		}
		if err := db.SetUserAppAccess(ctx, "usr_scoped", "apps", []string{b.ID}); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			for sc.Scan() {
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the stream stayed open after the user's apps changed")
		}
		if streamCtx.Err() != nil {
			t.Fatal("the stream only ended with the test's timeout")
		}
	})
}

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/settings"
)

func TestAgentTokenCreateWritesAPrivateFileAndNeverPrintsTheToken(t *testing.T) {
	dir := t.TempDir()
	lookup := migrateEnv(dir)
	if code, _, errs := runWithStdin(t, cliPW+"\n", lookup, "user", "create", "--email", "op@example.com", "--role", "operator", "--password-stdin"); code != 0 {
		t.Fatalf("user create: %s", errs)
	}
	out := filepath.Join(dir, "cfg", "paymux", "agent-token")
	if code, _, errs := runWithStdin(t, "", lookup, "agent-token", "create", "--email", "op@example.com", "--name", "laptop", "--out", out); code == 0 || !strings.Contains(errs, "no org yet") {
		t.Fatalf("no org: %d %s", code, errs)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("a refused create wrote the file")
	}
	db := openDB(t, lookup)
	if _, err := core.Bootstrap(context.Background(), db, settings.New(db)); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if code, _, errs := runWithStdin(t, "", lookup, "agent-token", "create", "--email", "op@example.com", "--name", "laptop"); code == 0 || !strings.Contains(errs, "--out is required") {
		t.Fatalf("no --out: %d %s", code, errs)
	}
	code, stdout, errs := runWithStdin(t, "", lookup, "agent-token", "create", "--email", "op@example.com", "--name", "laptop",
		"--scopes", "read,payments", "--out", out)
	if code != 0 {
		t.Fatalf("create: %d %s", code, errs)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(token, "pmat_") || strings.Contains(stdout+errs, token) {
		t.Fatalf("token %q printed or malformed: %s", token, stdout)
	}
	if info, _ := os.Stat(out); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}
	if info, _ := os.Stat(filepath.Dir(out)); info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", info.Mode().Perm())
	}
	if code, _, errs := runWithStdin(t, "", lookup, "agent-token", "create", "--email", "op@example.com", "--name", "laptop", "--out", out); code == 0 || !strings.Contains(errs, "--force") {
		t.Fatalf("overwrite without --force: %d %s", code, errs)
	}

	shared := filepath.Join(dir, "shared")
	if err := os.Mkdir(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(shared, 0o777)
	if code, _, errs := runWithStdin(t, "", lookup, "agent-token", "create", "--email", "op@example.com", "--name", "x", "--out", filepath.Join(shared, "tok")); code == 0 || !strings.Contains(errs, "writable by other users") {
		t.Fatalf("shared dir: %d %s", code, errs)
	}

	db = openDB(t, lookup)
	rows, err := db.ListAgentTokens(context.Background())
	db.Close()
	if err != nil || len(rows) != 1 || strings.Join(rows[0].Scopes, ",") != "payments,read" {
		t.Fatalf("rows %+v %v", rows, err)
	}
	code, stdout, _ = runWithStdin(t, "", lookup, "agent-token", "list")
	if code != 0 || !strings.Contains(stdout, rows[0].ID) || !strings.Contains(stdout, "active") || strings.Contains(stdout, token) {
		t.Fatalf("list: %s", stdout)
	}
	if code, _, errs := runWithStdin(t, "", lookup, "agent-token", "revoke", "--id", rows[0].ID); code != 0 {
		t.Fatalf("revoke: %s", errs)
	}
	if code, _, _ := runWithStdin(t, "", lookup, "agent-token", "revoke", "--id", rows[0].ID); code == 0 {
		t.Fatal("revoked twice")
	}
	if _, stdout, _ = runWithStdin(t, "", lookup, "agent-token", "list"); !strings.Contains(stdout, "revoked") {
		t.Fatalf("list after revoke: %s", stdout)
	}
}

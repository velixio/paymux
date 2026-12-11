package geoip

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNoDatabase(t *testing.T) {
	if db, err := Open("  "); db != nil || err != nil {
		t.Fatalf("empty path = %v, %v", db, err)
	}
	if _, err := Open("geoip_test.go"); err == nil {
		t.Fatal("a file that is not a database opened")
	}
	missing, err := Open(filepath.Join(t.TempDir(), "geo.mmdb"))
	if err != nil || missing == nil || missing.Loaded() {
		t.Fatalf("missing file = %v, %v", missing, err)
	}
	var none *DB
	for _, db := range []*DB{none, missing} {
		for ip, want := range map[string]string{
			"10.1.2.3": "Private network", "127.0.0.1": "Private network", "::1": "Private network",
			"fe80::1": "Private network", "192.168.0.9": "Private network",
			"8.8.8.8": "", "not an ip": "", "": "",
		} {
			if got := db.Locate(ip); got != want {
				t.Errorf("Locate(%q) = %q, want %q", ip, got, want)
			}
		}
		if text, link := db.Attribution(); text != "" || link != "" {
			t.Errorf("attribution without a database = %q %q", text, link)
		}
	}
}

// A file that appears later, or is replaced by something that is not a
// database, never breaks lookups: a bad file is refused and nothing changes.
func TestReloadKeepsWorkingOnABadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.mmdb")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded, err := db.reload(); loaded || err != nil {
		t.Fatalf("reload of a missing file = %v, %v", loaded, err)
	}
	if err := os.WriteFile(path, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if loaded, err := db.reload(); loaded || err == nil {
		t.Fatalf("reload of a bad file = %v, %v", loaded, err)
	}
	if db.Loaded() || db.Locate("8.8.8.8") != "" {
		t.Fatal("a bad file was loaded")
	}
}

func TestJoin(t *testing.T) {
	if got := Join("Dhaka", "Dhaka", "Bangladesh"); got != "Dhaka, Bangladesh" {
		t.Errorf("got %q", got)
	}
	if got := Join("", " Kolkata ", "", "India"); got != "Kolkata, India" {
		t.Errorf("got %q", got)
	}
}

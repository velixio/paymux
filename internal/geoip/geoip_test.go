package geoip

import "testing"

func TestNoDatabase(t *testing.T) {
	db, err := Open("  ")
	if db != nil || err != nil {
		t.Fatalf("empty path = %v, %v", db, err)
	}
	if db, err := Open("/nonexistent/geo.mmdb"); db != nil || err != nil {
		t.Fatalf("missing file = %v, %v", db, err)
	}
	if _, err := Open("geoip_test.go"); err == nil {
		t.Fatal("a file that is not a database opened")
	}
	for ip, want := range map[string]string{
		"10.1.2.3": "Private network", "127.0.0.1": "Private network", "::1": "Private network",
		"fe80::1": "Private network", "192.168.0.9": "Private network",
		"8.8.8.8": "", "not an ip": "", "": "",
	} {
		if got := db.Locate(ip); got != want {
			t.Errorf("Locate(%q) = %q, want %q", ip, got, want)
		}
	}
}

func TestNilAttribution(t *testing.T) {
	var db *DB
	if text, link := db.Attribution(); text != "" || link != "" {
		t.Errorf("nil db attribution = %q %q", text, link)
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

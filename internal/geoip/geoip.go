// Package geoip names the place an IP address is in, from a local MaxMind-format
// database (GeoLite2 City or DB-IP Lite City). Lookups never leave the host.
//
// The file can be replaced while the hub runs (scripts/update-geoip.sh does it
// weekly): Watch notices the change and loads the new file.
package geoip

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

// DB is a location database file. A nil *DB, or one whose file is missing,
// answers every lookup with "".
type DB struct {
	path string
	mu   sync.RWMutex
	r    *maxminddb.Reader
	mod  time.Time
	size int64
}

// Open opens the database at path. An empty path is no database (nil, nil); a
// missing file is a DB with nothing loaded yet, which Watch fills in once the
// file appears. A file that is not a database is an error.
func Open(path string) (*DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	db := &DB{path: path}
	if _, err := db.reload(); err != nil {
		return nil, err
	}
	return db, nil
}

// reload loads the file when it differs from the loaded one (by size and
// modification time) and reports whether it did. A missing file keeps what is
// loaded.
func (db *DB) reload() (bool, error) {
	st, err := os.Stat(db.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	db.mu.RLock()
	same := db.r != nil && st.ModTime().Equal(db.mod) && st.Size() == db.size
	db.mu.RUnlock()
	if same {
		return false, nil
	}
	r, err := maxminddb.Open(db.path)
	if err != nil {
		return false, err
	}
	db.mu.Lock()
	old := db.r
	db.r, db.mod, db.size = r, st.ModTime(), st.Size()
	db.mu.Unlock()
	if old != nil {
		// Lookups hold the read lock, so none is using old by now.
		_ = old.Close()
	}
	return true, nil
}

// Watch reloads the file every interval until ctx ends, logging each new load
// and each failure (the loaded database stays in use after a failure).
func (db *DB) Watch(ctx context.Context, every time.Duration, log *slog.Logger) {
	if db == nil {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			switch loaded, err := db.reload(); {
			case err != nil:
				log.Warn("geoip: could not load the new database; keeping the current one", "path", db.path, "err", err)
			case loaded:
				log.Info("geoip: database loaded", "path", db.path)
			}
		}
	}
}

// Loaded reports whether a database is in use.
func (db *DB) Loaded() bool {
	if db == nil {
		return false
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.r != nil
}

// Attribution is the credit the database's licence asks for where its
// locations are shown ("" without a database).
func (db *DB) Attribution() (text, link string) {
	if db == nil {
		return "", ""
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.r == nil {
		return "", ""
	}
	t := strings.ToLower(db.r.Metadata.DatabaseType)
	switch {
	case strings.Contains(t, "dbip") || strings.Contains(t, "db-ip"):
		return "IP geolocation by DB-IP", "https://db-ip.com"
	case strings.Contains(t, "geolite"):
		return "Includes GeoLite2 data created by MaxMind", "https://www.maxmind.com"
	}
	return "", ""
}

// Close releases the database.
func (db *DB) Close() error {
	if db == nil {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.r == nil {
		return nil
	}
	err := db.r.Close()
	db.r = nil
	return err
}

type names struct {
	EN string `maxminddb:"en"`
}

type record struct {
	City struct {
		Names names `maxminddb:"names"`
	} `maxminddb:"city"`
	Subdivisions []struct {
		Names names `maxminddb:"names"`
	} `maxminddb:"subdivisions"`
	Country struct {
		Names names `maxminddb:"names"`
	} `maxminddb:"country"`
}

// Locate is "City, Region, Country" for ip, as far as the database knows;
// "Private network" for a private, loopback or link-local address; "" when the
// database is missing, the address is invalid or unknown.
func (db *DB) Locate(ip string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return ""
	}
	a = a.Unmap()
	if a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsUnspecified() {
		return "Private network"
	}
	if db == nil {
		return ""
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.r == nil {
		return ""
	}
	var rec record
	if err := db.r.Lookup(a).Decode(&rec); err != nil {
		return ""
	}
	region := ""
	if len(rec.Subdivisions) > 0 {
		region = rec.Subdivisions[0].Names.EN
	}
	return Join(rec.City.Names.EN, region, rec.Country.Names.EN)
}

// Join lists the non-empty parts, without repeating one (a city named like its
// region).
func Join(parts ...string) string {
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" && (len(out) == 0 || out[len(out)-1] != p) {
			out = append(out, p)
		}
	}
	return strings.Join(out, ", ")
}

// Package geoip names the place an IP address is in, from a local MaxMind-format
// database (GeoLite2 City or DB-IP Lite City). Lookups never leave the host.
package geoip

import (
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"strings"

	"github.com/oschwald/maxminddb-golang/v2"
)

// DB is an open location database. A nil *DB answers every lookup with "".
type DB struct{ r *maxminddb.Reader }

// Open opens the database at path; an empty path or a missing file is no
// database (nil, nil).
func Open(path string) (*DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	r, err := maxminddb.Open(path)
	if err != nil {
		return nil, err
	}
	return &DB{r: r}, nil
}

// Attribution is the credit the database's licence asks for where its
// locations are shown ("" without a database).
func (db *DB) Attribution() (text, link string) {
	if db == nil {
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
	return db.r.Close()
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
	var rec record
	if err := db.r.Lookup(a).Decode(&rec); err != nil {
		return ""
	}
	return Join(rec.City.Names.EN, firstRegion(rec), rec.Country.Names.EN)
}

func firstRegion(rec record) string {
	if len(rec.Subdivisions) == 0 {
		return ""
	}
	return rec.Subdivisions[0].Names.EN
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

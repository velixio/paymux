// Package bincountry maps a card's BIN (its first six digits) to the country
// that issued it, from a table built into the binary. Nothing is looked up
// over the network: a provider that reports the BIN but not the issuing
// country (Whop) gets the country here.
//
// The table is generated from bin-list-data by Venelin Kochev
// (https://github.com/venelinkochev/bin-list-data), licensed under
// Creative Commons Attribution 4.0 International (CC BY 4.0, see
// DATA-LICENSE). Only the BIN and the country code are kept. A BIN the table
// does not know has no country ("").
package bincountry

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/binary"
	"errors"
	"io"
	"sort"
	"strconv"
	"sync"
)

//go:generate go run ./gen -in bin-list-data.csv -out bins.bin.gz

//go:embed bins.bin.gz
var packed []byte

// run is a range of consecutive six-digit BINs issued in one country.
type run struct {
	start   uint32
	length  uint16
	country uint8
}

var (
	loadOnce  sync.Once
	countries []string
	runs      []run
	loadErr   error
)

const magic = "BIN1"

func load() {
	countries, runs, loadErr = decode(packed)
}

// decode reads the table: "BIN1", a uint16 count and that many two-letter
// country codes, then a uint32 count and that many runs (uint32 first BIN,
// uint16 length, uint8 country index), big-endian, sorted by first BIN.
func decode(gz []byte) ([]string, []run, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, nil, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, nil, err
	}
	if len(raw) < 6 || string(raw[:4]) != magic {
		return nil, nil, errors.New("bincountry: not a BIN table")
	}
	n := int(binary.BigEndian.Uint16(raw[4:]))
	pos := 6
	if len(raw) < pos+2*n+4 {
		return nil, nil, errors.New("bincountry: short table")
	}
	cs := make([]string, n)
	for i := range cs {
		cs[i] = string(raw[pos : pos+2])
		pos += 2
	}
	m := int(binary.BigEndian.Uint32(raw[pos:]))
	pos += 4
	if len(raw) != pos+7*m {
		return nil, nil, errors.New("bincountry: bad table length")
	}
	rs := make([]run, m)
	for i := range rs {
		rs[i] = run{binary.BigEndian.Uint32(raw[pos:]), binary.BigEndian.Uint16(raw[pos+4:]), raw[pos+6]}
		if int(rs[i].country) >= n {
			return nil, nil, errors.New("bincountry: bad country index")
		}
		pos += 7
	}
	return cs, rs, nil
}

// Encode writes the table for countries and runs (the generator's half of
// decode). Runs must be sorted by first BIN and must not overlap.
func Encode(w io.Writer, cs []string, starts []uint32, lengths []uint16, idx []uint8) error {
	zw, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	b.WriteString(magic)
	_ = binary.Write(&b, binary.BigEndian, uint16(len(cs)))
	for _, c := range cs {
		b.WriteString(c)
	}
	_ = binary.Write(&b, binary.BigEndian, uint32(len(starts)))
	for i := range starts {
		_ = binary.Write(&b, binary.BigEndian, starts[i])
		_ = binary.Write(&b, binary.BigEndian, lengths[i])
		b.WriteByte(idx[i])
	}
	if _, err := zw.Write(b.Bytes()); err != nil {
		return err
	}
	return zw.Close()
}

// Lookup returns the ISO 3166-1 alpha-2 code of the country that issued the
// card whose number (or BIN) starts with digits, or "" when the table does
// not know it or digits has fewer than six leading digits.
func Lookup(digits string) string {
	if len(digits) < 6 {
		return ""
	}
	n, err := strconv.ParseUint(digits[:6], 10, 32)
	if err != nil {
		return ""
	}
	loadOnce.Do(load)
	if loadErr != nil {
		return ""
	}
	bin := uint32(n)
	i := sort.Search(len(runs), func(i int) bool { return runs[i].start > bin }) - 1
	if i < 0 || bin >= runs[i].start+uint32(runs[i].length) {
		return ""
	}
	return countries[runs[i].country]
}

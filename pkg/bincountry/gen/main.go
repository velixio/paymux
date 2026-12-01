// Command gen builds bins.bin.gz from bin-list-data.csv
// (https://github.com/venelinkochev/bin-list-data, CC BY 4.0): every six-digit
// BIN with a two-letter country, packed as runs of consecutive BINs of one
// country. Run it from pkg/bincountry with go generate after downloading the
// CSV there; the CSV itself is not committed.
package main

import (
	"encoding/csv"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/velixio/paymux/pkg/bincountry"
)

func main() {
	in := flag.String("in", "bin-list-data.csv", "source CSV")
	out := flag.String("out", "bins.bin.gz", "table to write")
	flag.Parse()
	f, err := os.Open(*in)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	head, err := r.Read()
	if err != nil {
		log.Fatal(err)
	}
	col := map[string]int{}
	for i, h := range head {
		col[strings.TrimSpace(h)] = i
	}
	binCol, ccCol := col["BIN"], col["isoCode2"]
	if head[binCol] != "BIN" || head[ccCol] != "isoCode2" {
		log.Fatal("gen: the CSV has no BIN and isoCode2 columns")
	}
	byBIN := map[uint32]string{}
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Fatal(err)
		}
		if len(rec) <= max(binCol, ccCol) {
			continue
		}
		b, cc := strings.TrimSpace(rec[binCol]), strings.ToUpper(strings.TrimSpace(rec[ccCol]))
		if len(b) != 6 || len(cc) != 2 || cc[0] < 'A' || cc[0] > 'Z' || cc[1] < 'A' || cc[1] > 'Z' {
			continue
		}
		n, err := strconv.ParseUint(b, 10, 32)
		if err != nil {
			continue
		}
		if prev, ok := byBIN[uint32(n)]; ok && prev != cc {
			delete(byBIN, uint32(n)) // two countries for one BIN: know neither
			continue
		}
		byBIN[uint32(n)] = cc
	}
	bins := make([]uint32, 0, len(byBIN))
	for b := range byBIN {
		bins = append(bins, b)
	}
	sort.Slice(bins, func(i, j int) bool { return bins[i] < bins[j] })
	index := map[string]uint8{}
	var countries []string
	var starts []uint32
	var lengths []uint16
	var idx []uint8
	for _, b := range bins {
		cc := byBIN[b]
		ci, ok := index[cc]
		if !ok {
			if len(countries) == 256 {
				log.Fatal("gen: more than 256 countries")
			}
			ci = uint8(len(countries))
			index[cc] = ci
			countries = append(countries, cc)
		}
		last := len(starts) - 1
		if last >= 0 && idx[last] == ci && starts[last]+uint32(lengths[last]) == b && lengths[last] < 65535 {
			lengths[last]++
			continue
		}
		starts, lengths, idx = append(starts, b), append(lengths, 1), append(idx, ci)
	}
	o, err := os.Create(*out)
	if err != nil {
		log.Fatal(err)
	}
	if err := bincountry.Encode(o, countries, starts, lengths, idx); err != nil {
		log.Fatal(err)
	}
	if err := o.Close(); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d BINs, %d countries, %d runs\n", len(bins), len(countries), len(starts))
}

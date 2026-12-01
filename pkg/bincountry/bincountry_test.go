package bincountry

import (
	"bytes"
	"testing"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	var b bytes.Buffer
	if err := Encode(&b, []string{"US", "AR"}, []uint32{400000, 400010}, []uint16{3, 1}, []uint8{0, 1}); err != nil {
		t.Fatal(err)
	}
	cs, rs, err := decode(b.Bytes())
	if err != nil || len(cs) != 2 || len(rs) != 2 || rs[1] != (run{400010, 1, 1}) {
		t.Fatalf("decode: %v %v %v", cs, rs, err)
	}
}

func TestLookup(t *testing.T) {
	for in, want := range map[string]string{
		"":         "",
		"41111":    "",
		"abcdef12": "",
		"000000":   "",
	} {
		if got := Lookup(in); got != want {
			t.Errorf("Lookup(%q) = %q, want %q", in, got, want)
		}
	}
	// The built-in table loads and knows well-known BINs.
	if loadOnce.Do(load); loadErr != nil || len(runs) < 1000 {
		t.Fatalf("table: %d runs, %v", len(runs), loadErr)
	}
	for in, want := range map[string]string{
		"002102":   "CN", // first row of the source data
		"00210299": "CN", // eight digits: the first six count
	} {
		if got := Lookup(in); got != want {
			t.Errorf("Lookup(%q) = %q, want %q", in, got, want)
		}
	}
}

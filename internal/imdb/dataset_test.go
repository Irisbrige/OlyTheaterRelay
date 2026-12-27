package imdb

import (
	"bytes"
	"compress/gzip"
	"sort"
	"testing"
)

const sampleTSV = "tconst\taverageRating\tnumVotes\n" +
	"tt0133093\t8.7\t2000000\n" +
	"tt0111161\t9.3\t2900000\n" +
	"tt0068646\t9.2\t2000000\n" +
	"xx123\t5.0\t10\n" +
	"tt0000001\tbad\t100\n" +
	"tt0000002\t8.0\tx\n" +
	"tt0000003\t8.0\t-5\n" +
	"tt0000004\t8.0\n" +
	"tt0000005\tNaN\t10\n"

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParsePlainAndGzip(t *testing.T) {
	for name, input := range map[string][]byte{
		"plain": []byte(sampleTSV),
		"gzip":  gzipBytes(t, []byte(sampleTSV)),
	} {
		ds, stats, err := Parse(bytes.NewReader(input))
		if err != nil {
			t.Fatalf("%s: parse error: %v", name, err)
		}
		if ds.Len() != 3 {
			t.Fatalf("%s: len = %d, want 3", name, ds.Len())
		}
		if stats.Total != 9 || stats.Skipped != 6 {
			t.Fatalf("%s: stats = %+v, want total=9 skipped=6", name, stats)
		}
		r, ok := ds.Lookup("tt0111161")
		if !ok || r.Average != 9.3 || r.Votes != 2900000 {
			t.Fatalf("%s: lookup = %+v ok=%v", name, r, ok)
		}
		if _, ok := ds.Lookup("tt9999999"); ok {
			t.Fatalf("%s: missing id should not resolve", name)
		}
		for _, bad := range []string{"", "tt", "tt123", "abc1234", "TT0111161", "tt0111161x"} {
			if _, ok := ds.Lookup(bad); ok {
				t.Fatalf("%s: invalid id %q should not resolve", name, bad)
			}
		}
	}
}

func TestParseSortsOutOfOrder(t *testing.T) {
	ds, _, err := Parse(bytes.NewReader([]byte(sampleTSV)))
	if err != nil {
		t.Fatal(err)
	}
	if !sort.SliceIsSorted(ds.entries, func(i, j int) bool { return ds.entries[i].id < ds.entries[j].id }) {
		t.Fatal("entries not sorted after Parse")
	}
	if _, ok := ds.Lookup("tt0133093"); !ok {
		t.Fatal("out-of-order entry not found")
	}
}

func TestParseRejectsNonFiniteAndNegativeAverages(t *testing.T) {
	const input = "tconst\taverageRating\tnumVotes\n" +
		"tt0000001\tNaN\t10\n" +
		"tt0000002\tInf\t10\n" +
		"tt0000003\t-Inf\t10\n" +
		"tt0000004\t-5\t10\n" +
		"tt0000005\t7.5\t10\n"
	ds, stats, err := Parse(bytes.NewReader([]byte(input)))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if ds.Len() != 1 {
		t.Fatalf("len = %d, want 1", ds.Len())
	}
	if stats.Total != 5 || stats.Skipped != 4 {
		t.Fatalf("stats = %+v, want total=5 skipped=4", stats)
	}
	if _, ok := ds.Lookup("tt0000005"); !ok {
		t.Fatal("valid entry missing")
	}
}

func TestNilDatasetSafe(t *testing.T) {
	var ds *Dataset
	if ds.Len() != 0 {
		t.Fatal("nil dataset len must be 0")
	}
	if _, ok := ds.Lookup("tt0111161"); ok {
		t.Fatal("nil dataset lookup must miss")
	}
}

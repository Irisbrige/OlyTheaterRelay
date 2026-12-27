// Package imdb provides an in-memory index of IMDb title ratings loaded from
// the official IMDb datasets (title.ratings.tsv.gz).
package imdb

import (
	"bufio"
	"compress/gzip"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Rating is a title's IMDb rating and vote count.
type Rating struct {
	Average float64
	Votes   int64
}

type entry struct {
	id      uint64
	average float64
	votes   int32
}

// Dataset is an immutable, sorted snapshot of IMDb ratings.
type Dataset struct {
	entries []entry
}

// ParseStats summarizes a Parse run.
type ParseStats struct {
	Total   int
	Skipped int
}

// Len reports the number of ratings in the dataset.
func (d *Dataset) Len() int {
	if d == nil {
		return 0
	}
	return len(d.entries)
}

// Lookup returns the rating for a tconst (e.g. "tt0111161").
func (d *Dataset) Lookup(tconst string) (Rating, bool) {
	if d == nil {
		return Rating{}, false
	}
	id, ok := parseTconst(tconst)
	if !ok {
		return Rating{}, false
	}
	i := sort.Search(len(d.entries), func(i int) bool { return d.entries[i].id >= id })
	if i < len(d.entries) && d.entries[i].id == id {
		e := d.entries[i]
		return Rating{Average: e.average, Votes: int64(e.votes)}, true
	}
	return Rating{}, false
}

func parseTconst(s string) (uint64, bool) {
	if len(s) < 7 || len(s) > 14 || s[0] != 't' || s[1] != 't' {
		return 0, false
	}
	var n uint64
	for i := 2; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + uint64(c-'0')
	}
	return n, true
}

// Parse reads a title.ratings.tsv(.gz) stream. It accepts both gzip-compressed
// and plain TSV input, skips the header and malformed rows, and returns a
// dataset sorted by IMDb id.
func Parse(r io.Reader) (*Dataset, ParseStats, error) {
	br := bufio.NewReaderSize(r, 1<<16)
	var src io.Reader = br
	if magic, err := br.Peek(2); err == nil && len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, ParseStats{}, err
		}
		defer gz.Close()
		src = gz
	}

	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<20)

	var entries []entry
	var stats ParseStats
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			first = false
			if strings.HasPrefix(line, "tconst\t") {
				continue
			}
		}
		stats.Total++
		parts := strings.Split(line, "\t")
		if len(parts) != 3 {
			stats.Skipped++
			continue
		}
		id, ok := parseTconst(parts[0])
		if !ok {
			stats.Skipped++
			continue
		}
		avg, err := strconv.ParseFloat(parts[1], 64)
		if err != nil || math.IsNaN(avg) || math.IsInf(avg, 0) || avg < 0 {
			stats.Skipped++
			continue
		}
		votes, err := strconv.ParseInt(parts[2], 10, 32)
		if err != nil || votes < 0 {
			stats.Skipped++
			continue
		}
		entries = append(entries, entry{id: id, average: avg, votes: int32(votes)})
	}
	if err := sc.Err(); err != nil {
		return nil, stats, err
	}
	if !sort.SliceIsSorted(entries, func(i, j int) bool { return entries[i].id < entries[j].id }) {
		sort.Slice(entries, func(i, j int) bool { return entries[i].id < entries[j].id })
	}
	return &Dataset{entries: entries}, stats, nil
}

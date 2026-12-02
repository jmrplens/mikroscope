package dashboards

import (
	"regexp"
	"strings"
	"testing"
)

// unbounded matches a query that can return one row per sample or per second:
// a raw or one-second time, with neither a limit nor a sampled pick.
var unbounded = regexp.MustCompile(`(?i)^SELECT\s+(a\.t AS time|time,|date_bin\(interval '1 second')`)

// TestPanelsStayBoundedOverLongWindows: no heatmap, histogram or scatter asks
// the store for a row per sample, whatever the window. The kernel-log
// histogram is exempt: it has a row per sample that held a record.
func TestPanelsStayBoundedOverLongWindows(t *testing.T) {
	t.Parallel()
	for _, store := range []Store{Influx, Postgres} {
		for _, p := range panelsFor(store, nil) {
			switch p.Type {
			case typeHeatmap, typeHistogram, typeXYChart:
			default:
				continue
			}
			for _, q := range p.Queries {
				switch {
				case strings.Contains(q, "mikroscope_kmsg"):
				case strings.Contains(q, "2654435761"):
				case strings.Contains(strings.ToLower(q), " limit "):
				case unbounded.MatchString(q):
					t.Errorf("%s: %q returns a row per sample or per second of the window:\n%s", store, p.Title, q)
				}
			}
		}
	}
}

func TestBucketColumnsCoverEveryValueOnce(t *testing.T) {
	t.Parallel()
	cols := bucketColumns("v")
	if n := strings.Count(cols, "sum(CASE"); n != len(bucketBounds)+1 {
		t.Fatalf("%d columns, want %d", n, len(bucketBounds)+1)
	}
	for _, want := range []string{`v <= 16 THEN`, `v > 16 AND v <= 23 THEN`, `v > 46341 AND v <= 65536 THEN`, `v > 65536 THEN 1 ELSE 0 END) * 1.0 AS "131072"`} {
		if !strings.Contains(cols, want) {
			t.Errorf("no %q in %s", want, cols)
		}
	}
	for i := 1; i < len(bucketBounds); i++ {
		if bucketBounds[i] <= bucketBounds[i-1] {
			t.Errorf("bounds do not ascend at %d", bucketBounds[i])
		}
	}
}

package dashboards

import (
	"fmt"
	"strings"
)

// A panel that returns one row per sample, or one per second, grows with the
// window. At 10 Hz a day is 864 000 rows: on 2026-12-02 the reference
// InfluxDB answered two of those panels with more than the 8 MiB `dashboards
// check` reads, and the third with "Memory Exhausted while Sorting". What
// this file holds keeps the answer the same size whatever the window: samples
// counted into buckets by the store, or a sample of the points.

// maxPoints is about how many points a sampled panel draws.
const maxPoints = 20000

// bucketBounds is the half-octave ladder of the per-sample heatmaps. It runs
// from 16 to 65 536, wide enough for a quiet amd64 and a loaded RB5009 alike,
// and everything above lands in a column named 131072.
var bucketBounds = []int{16, 23, 32, 45, 64, 91, 128, 181, 256, 362, 512, 724, 1024, 1448, 2048, 2896, 4096, 5793, 8192, 11585, 16384, 23170, 32768, 46341, 65536}

// bucketColumns counts expr into one column per bucket, named by its upper
// bound. Columns and not a `metric` tag, because a heatmap builds its axis
// from field names and only numeric names order.
func bucketColumns(expr string) string {
	cols := make([]string, 0, len(bucketBounds)+1)
	lo := 0
	for i, hi := range bucketBounds {
		cond := fmt.Sprintf("%s <= %d", expr, hi)
		if i > 0 {
			cond = fmt.Sprintf("%s > %d AND %s", expr, lo, cond)
		}
		cols = append(cols, fmt.Sprintf(`sum(CASE WHEN %s THEN 1 ELSE 0 END) * 1.0 AS "%d"`, cond, hi))
		lo = hi
	}
	cols = append(cols, fmt.Sprintf(`sum(CASE WHEN %s > %d THEN 1 ELSE 0 END) * 1.0 AS "131072"`, expr, lo))
	return strings.Join(cols, ", ")
}

// spanOf is a one-row table, k, holding how many seconds of table's window
// go into each point that is kept: 1 up to maxPoints seconds.
func spanOf(table string) string {
	return fmt.Sprintf("(SELECT greatest(CAST((date_part('epoch', max(time)) - date_part('epoch', min(time))) / %d AS BIGINT), 1) AS k FROM %s WHERE $__timeFilter(time))", maxPoints, table)
}

// sampledSecond keeps about one second in k, picked by a multiplicative hash
// of the second and never every k-th. A fixed stride lines up with work that
// runs on the minute: on 2026-12-02 every fourth second of 24 h gave the
// reference RB5009 a 95th percentile of busy of 32.5 % where the whole day's
// is 22.0 %, and this hash gave 21.5 %. The floor is for PostgreSQL, whose
// cast rounds.
const sampledSecond = "(CAST(floor(date_part('epoch', time)) AS BIGINT) * 2654435761) % 4294967296 < 4294967296 / p.k"

// sampledRow is the same pick over a row number rn of n rows.
var sampledRow = fmt.Sprintf("(rn * 2654435761) %% 4294967296 < 4294967296 / greatest(n / %d, 1)", maxPoints)

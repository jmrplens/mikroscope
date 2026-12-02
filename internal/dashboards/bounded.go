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
func spanOf(table string) string { return spanFor(table, maxPoints) }

func spanFor(table string, points int) string {
	return fmt.Sprintf("(SELECT greatest(CAST((date_part('epoch', max(time)) - date_part('epoch', min(time))) / %d AS BIGINT), 1) AS k FROM %s WHERE $__timeFilter(time))", points, table)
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

// maxJoined is about how many seconds a sample-by-sample join reads. A join
// holds one whole side in memory: at 10 Hz on four cores 24 h is 3.5 million
// rows, which the reference InfluxDB's 1 GB holds, and 7 days is 24 million,
// which it does not. 100 000 seconds leaves 24 h exact.
const maxJoined = 100000

// sampledCPU and sampledPerf are the two sides of a join of mikroscope_cpu
// with mikroscope_perf, read from the same seconds. Both measure them on
// mikroscope_self, so k is the same number and the sides match.
func sampledCPU(where string) string {
	return `(SELECT c.time AS time, c.cpu AS cpu, c.host AS host, c.dt_ns AS dt_ns, p.k AS k FROM ` + spanFor("mikroscope_self", maxJoined) + ` p CROSS JOIN (SELECT * FROM mikroscope_cpu c WHERE $__timeFilter(c.time) AND ` + where + `) c WHERE ` + sampledAt("c.time") + `)`
}

func sampledPerf(counter string) string {
	return `(SELECT x.time AS time, x.cpu AS cpu, x.host AS host, x.count AS count FROM ` + spanFor("mikroscope_self", maxJoined) + ` p CROSS JOIN (SELECT time, cpu, host, count FROM mikroscope_perf WHERE $__timeFilter(time) AND counter = '` + counter + `') x WHERE ` + sampledAt("x.time") + `)`
}

// sampledAt is sampledSecond on a qualified time column.
func sampledAt(column string) string {
	return strings.Replace(sampledSecond, "date_part('epoch', time)", "date_part('epoch', "+column+")", 1)
}

// clockOf is the frequency table, which the agent writes on change and on a
// heartbeat: once a minute on the reference RB5009. It goes on the left of a
// RIGHT JOIN so that InfluxDB holds it and streams the large table: written
// as an inner join, the planner held the large one and ran out of memory over
// 7 days (2026-12-02).
const clockOf = `(SELECT time, cpu, host, khz FROM mikroscope_cpufreq WHERE $__timeFilter(time))`

// cyclesAgainstClock is p, the PMU's cycles, beside a.clock, the interval
// times the clock, for the samples that carry a clock.
const cyclesAgainstClock = `(SELECT c.time AS time, c.cpu AS cpu, c.host AS host, c.dt_ns * 1.0 * f.khz AS clock FROM ` + clockOf + ` f RIGHT JOIN (SELECT time, cpu, host, dt_ns FROM mikroscope_cpu WHERE $__timeFilter(time)) c ON c.time = f.time AND c.cpu = f.cpu AND c.host = f.host WHERE f.khz IS NOT NULL) a RIGHT JOIN (SELECT time, cpu, host, count FROM mikroscope_perf WHERE $__timeFilter(time) AND counter = 'cycles') p ON p.time = a.time AND p.cpu = a.cpu AND p.host = a.host WHERE a.clock IS NOT NULL`

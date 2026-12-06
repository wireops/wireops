// Package statemetrics exposes Prometheus metrics for the control plane's
// own state — repository fetch health and stack status counts — so an alert
// can fire when a repository stops fetching or stacks pile up in a state.
//
// Gauges are read from the database at scrape time rather than kept in
// memory, so they are correct straight after a server restart and can never
// drift from what the UI shows. The one counter (fetch failures) is kept in
// memory and, like every Prometheus counter, starts again from zero when the
// process restarts; rate() and increase() handle that reset.
//
// Like internal/deploymetrics it is a leaf package: internal/sync imports it
// to record fetch failures, internal/metrics imports it to expose them.
package statemetrics

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

var labelEscaper = strings.NewReplacer(
	"\\", `\\`,
	`"`, `\"`,
	"\n", `\n`,
)

var (
	fetchFailuresMu sync.Mutex
	// fetchFailures is keyed by repository ID, not name: a rename must not
	// split the series' history, and the name is resolved at scrape time.
	fetchFailures = map[string]int64{}
)

// RecordFetchFailure counts one git clone/fetch of repoID that failed after
// every retry (cloneOrFetchWithRetry giving up).
func RecordFetchFailure(repoID string) {
	fetchFailuresMu.Lock()
	defer fetchFailuresMu.Unlock()
	fetchFailures[repoID]++
}

// ResetForTest clears the fetch failure counters. Package state is
// process-global, so tests that record failures must reset it.
func ResetForTest() {
	fetchFailuresMu.Lock()
	defer fetchFailuresMu.Unlock()
	fetchFailures = map[string]int64{}
}

// FetchFailureCount returns how many fetches of repoID have failed since the
// server started.
func FetchFailureCount(repoID string) int64 {
	fetchFailuresMu.Lock()
	defer fetchFailuresMu.Unlock()
	return fetchFailures[repoID]
}

// Serialize renders the repository and stack state metrics as Prometheus
// text exposition. A collection that does not exist yields no samples.
func Serialize(app core.App) (string, error) {
	var sb strings.Builder
	if err := writeRepositoryMetrics(&sb, app); err != nil {
		return "", err
	}
	if err := writeStackMetrics(&sb, app); err != nil {
		return "", err
	}
	return sb.String(), nil
}

type repoSample struct {
	label       string
	id          string
	status      string
	lastFetched time.Time
}

func writeRepositoryMetrics(sb *strings.Builder, app core.App) error {
	sb.WriteString("# HELP wireops_repository_last_fetch_timestamp_seconds Unix time of the repository's last successful git fetch\n")
	sb.WriteString("# TYPE wireops_repository_last_fetch_timestamp_seconds gauge\n")
	sb.WriteString("# HELP wireops_repository_fetch_failures_total Git fetches that failed after every retry, since the server started\n")
	sb.WriteString("# TYPE wireops_repository_fetch_failures_total counter\n")
	sb.WriteString("# HELP wireops_repository_status Repository status: 1 for the current status, 0 for the others\n")
	sb.WriteString("# TYPE wireops_repository_status gauge\n")

	col, err := app.FindCollectionByNameOrId("repositories")
	if err != nil {
		return nil
	}
	records, err := app.FindAllRecords(col)
	if err != nil {
		return fmt.Errorf("list repositories: %w", err)
	}

	repos := make([]repoSample, 0, len(records))
	nameCount := map[string]int{}
	for _, rec := range records {
		nameCount[rec.GetString("name")]++
	}
	for _, rec := range records {
		// Repository names are not unique, and two series with the same
		// label set would make the exposition invalid; a shared name gets
		// the ID appended.
		label := rec.GetString("name")
		if nameCount[label] > 1 {
			label = fmt.Sprintf("%s (%s)", label, rec.Id)
		}
		repos = append(repos, repoSample{
			label:       label,
			id:          rec.Id,
			status:      rec.GetString("status"),
			lastFetched: rec.GetDateTime("last_fetched_at").Time(),
		})
	}
	sort.Slice(repos, func(i, j int) bool { return repos[i].label < repos[j].label })

	observed := make([]string, 0, len(repos))
	for _, r := range repos {
		observed = append(observed, r.status)
	}
	statuses := knownValues(col, "status", observed)

	for _, r := range repos {
		repoLabel := labelEscaper.Replace(r.label)
		// A repository that has never been fetched has no timestamp to
		// report, so it has no sample rather than a misleading 0.
		if !r.lastFetched.IsZero() {
			fmt.Fprintf(sb, "wireops_repository_last_fetch_timestamp_seconds{repository=\"%s\"} %d\n", repoLabel, r.lastFetched.Unix())
		}
		fmt.Fprintf(sb, "wireops_repository_fetch_failures_total{repository=\"%s\"} %d\n", repoLabel, FetchFailureCount(r.id))
		for _, status := range statuses {
			value := 0
			if status == r.status {
				value = 1
			}
			fmt.Fprintf(sb, "wireops_repository_status{repository=\"%s\",status=\"%s\"} %d\n", repoLabel, labelEscaper.Replace(status), value)
		}
	}
	return nil
}

func writeStackMetrics(sb *strings.Builder, app core.App) error {
	sb.WriteString("# HELP wireops_stacks Number of stacks in each status\n")
	sb.WriteString("# TYPE wireops_stacks gauge\n")

	col, err := app.FindCollectionByNameOrId("stacks")
	if err != nil {
		return nil
	}
	var rows []struct {
		Status string `db:"status"`
		Count  int64  `db:"n"`
	}
	if err := app.DB().
		Select("status", "COUNT(*) AS n").
		From(col.Name).
		GroupBy("status").
		All(&rows); err != nil {
		return fmt.Errorf("count stacks by status: %w", err)
	}

	counts := map[string]int64{}
	observed := make([]string, 0, len(rows))
	for _, row := range rows {
		counts[row.Status] = row.Count
		observed = append(observed, row.Status)
	}
	statuses := knownValues(col, "status", observed)
	for _, status := range statuses {
		fmt.Fprintf(sb, "wireops_stacks{status=\"%s\"} %d\n", labelEscaper.Replace(status), counts[status])
	}
	return nil
}

// knownValues returns every status a series should exist for: the select
// field's allowed values, so a status that currently has no members still
// reports 0 instead of vanishing, plus any non-empty value actually stored
// that the schema does not list. Sorted, for a stable exposition.
func knownValues(col *core.Collection, field string, observed []string) []string {
	var values []string
	if sel, ok := col.Fields.GetByName(field).(*core.SelectField); ok {
		values = append(values, sel.Values...)
	}
	for _, v := range observed {
		if v != "" && !slices.Contains(values, v) {
			values = append(values, v)
		}
	}
	sort.Strings(values)
	return values
}

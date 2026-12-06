package statemetrics

import (
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
)

var stackStatuses = []string{"active", "syncing", "paused", "error", "pending", "degraded"}

func newStateMetricsTestApp(t *testing.T) core.App {
	t.Helper()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("NewTestApp: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })
	t.Cleanup(ResetForTest)

	repos := core.NewBaseCollection("repositories")
	repos.Fields.Add(&core.TextField{Name: "name", Required: true})
	repos.Fields.Add(&core.SelectField{Name: "status", Values: []string{"connected", "error"}})
	repos.Fields.Add(&core.DateField{Name: "last_fetched_at"})
	if err := app.Save(repos); err != nil {
		t.Fatalf("save repositories collection: %v", err)
	}
	stacks := core.NewBaseCollection("stacks")
	stacks.Fields.Add(&core.TextField{Name: "name"})
	stacks.Fields.Add(&core.SelectField{Name: "status", Values: stackStatuses})
	if err := app.Save(stacks); err != nil {
		t.Fatalf("save stacks collection: %v", err)
	}
	return app
}

func createRepo(t *testing.T, app core.App, name, status string, lastFetched time.Time) *core.Record {
	t.Helper()
	col, err := app.FindCollectionByNameOrId("repositories")
	if err != nil {
		t.Fatal(err)
	}
	rec := core.NewRecord(col)
	rec.Set("name", name)
	rec.Set("status", status)
	if !lastFetched.IsZero() {
		rec.Set("last_fetched_at", lastFetched.UTC().Format(time.RFC3339))
	}
	if err := app.Save(rec); err != nil {
		t.Fatalf("save repository: %v", err)
	}
	return rec
}

func createStacks(t *testing.T, app core.App, status string, n int) {
	t.Helper()
	col, err := app.FindCollectionByNameOrId("stacks")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		rec := core.NewRecord(col)
		rec.Set("name", status)
		rec.Set("status", status)
		if err := app.Save(rec); err != nil {
			t.Fatalf("save stack: %v", err)
		}
	}
}

func serialize(t *testing.T, app core.App) string {
	t.Helper()
	out, err := Serialize(app)
	if err != nil {
		t.Fatalf("Serialize: %v", err)
	}
	return out
}

func assertContains(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w+"\n") {
			t.Errorf("missing %q in:\n%s", w, out)
		}
	}
}

func TestSerializeRepositoryLastFetchTimestamp(t *testing.T) {
	app := newStateMetricsTestApp(t)
	fetched := time.Date(2026, 12, 6, 22, 24, 23, 0, time.UTC)
	createRepo(t, app, "infra", "connected", fetched)
	createRepo(t, app, "fresh", "connected", time.Time{})

	out := serialize(t, app)
	assertContains(t, out,
		"# TYPE wireops_repository_last_fetch_timestamp_seconds gauge",
		`wireops_repository_last_fetch_timestamp_seconds{repository="infra"} 1796595863`,
	)
	if strings.Contains(out, `wireops_repository_last_fetch_timestamp_seconds{repository="fresh"}`) {
		t.Errorf("never-fetched repository has a timestamp sample:\n%s", out)
	}
}

func TestSerializeRepositoryFetchFailuresCounter(t *testing.T) {
	app := newStateMetricsTestApp(t)
	failing := createRepo(t, app, "failing", "error", time.Now())
	createRepo(t, app, "healthy", "connected", time.Now())

	RecordFetchFailure(failing.Id)
	RecordFetchFailure(failing.Id)
	// A deleted repository's failures must not produce a series.
	RecordFetchFailure("deleted-repo-id")

	out := serialize(t, app)
	assertContains(t, out,
		"# TYPE wireops_repository_fetch_failures_total counter",
		`wireops_repository_fetch_failures_total{repository="failing"} 2`,
		// Every repository has the series from the first scrape, so an
		// increase() alert sees the first failure.
		`wireops_repository_fetch_failures_total{repository="healthy"} 0`,
	)
	if got := strings.Count(out, "wireops_repository_fetch_failures_total{"); got != 2 {
		t.Errorf("fetch failure series = %d, want 2 (one per existing repository):\n%s", got, out)
	}
}

func TestSerializeRepositoryStatusStateSet(t *testing.T) {
	app := newStateMetricsTestApp(t)
	createRepo(t, app, "up", "connected", time.Now())
	createRepo(t, app, "down", "error", time.Now())

	out := serialize(t, app)
	assertContains(t, out,
		"# TYPE wireops_repository_status gauge",
		`wireops_repository_status{repository="up",status="connected"} 1`,
		`wireops_repository_status{repository="up",status="error"} 0`,
		`wireops_repository_status{repository="down",status="connected"} 0`,
		`wireops_repository_status{repository="down",status="error"} 1`,
	)
}

func TestSerializeStacksCountsPerStatus(t *testing.T) {
	app := newStateMetricsTestApp(t)
	createStacks(t, app, "active", 3)
	createStacks(t, app, "error", 2)
	createStacks(t, app, "syncing", 1)

	out := serialize(t, app)
	assertContains(t, out,
		"# TYPE wireops_stacks gauge",
		`wireops_stacks{status="active"} 3`,
		`wireops_stacks{status="error"} 2`,
		`wireops_stacks{status="syncing"} 1`,
		// Statuses with no stacks still report 0 rather than vanishing.
		`wireops_stacks{status="paused"} 0`,
		`wireops_stacks{status="pending"} 0`,
		`wireops_stacks{status="degraded"} 0`,
	)
}

// TestSerializeGaugesComeFromDatabase covers a server restart: with no
// in-process state at all, the gauges already describe what the database
// holds.
func TestSerializeGaugesComeFromDatabase(t *testing.T) {
	app := newStateMetricsTestApp(t)
	createRepo(t, app, "infra", "error", time.Unix(1700000000, 0))
	createStacks(t, app, "error", 10)
	ResetForTest()

	out := serialize(t, app)
	assertContains(t, out,
		`wireops_repository_last_fetch_timestamp_seconds{repository="infra"} 1700000000`,
		`wireops_repository_status{repository="infra",status="error"} 1`,
		`wireops_repository_fetch_failures_total{repository="infra"} 0`,
		`wireops_stacks{status="error"} 10`,
	)
}

func TestSerializeDisambiguatesDuplicateRepositoryNames(t *testing.T) {
	app := newStateMetricsTestApp(t)
	a := createRepo(t, app, "app", "connected", time.Now())
	b := createRepo(t, app, "app", "error", time.Now())

	out := serialize(t, app)
	assertContains(t, out,
		`wireops_repository_status{repository="app (`+a.Id+`)",status="connected"} 1`,
		`wireops_repository_status{repository="app (`+b.Id+`)",status="error"} 1`,
	)
	if strings.Contains(out, `{repository="app"`) {
		t.Errorf("duplicate name emitted without disambiguation:\n%s", out)
	}
}

func TestSerializeEscapesRepositoryLabel(t *testing.T) {
	app := newStateMetricsTestApp(t)
	createRepo(t, app, "we\"ird\\name\nx", "connected", time.Now())

	out := serialize(t, app)
	assertContains(t, out, `wireops_repository_status{repository="we\"ird\\name\nx",status="connected"} 1`)
}

func TestSerializeReportsUnlistedStoredStatus(t *testing.T) {
	app := newStateMetricsTestApp(t)
	createStacks(t, app, "active", 1)
	if _, err := app.DB().NewQuery("UPDATE stacks SET status = 'legacy'").Execute(); err != nil {
		t.Fatal(err)
	}

	out := serialize(t, app)
	assertContains(t, out, `wireops_stacks{status="legacy"} 1`, `wireops_stacks{status="active"} 0`)
}

func TestSerializeSkipsMissingCollections(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("NewTestApp: %v", err)
	}
	t.Cleanup(func() { app.Cleanup() })

	out, err := Serialize(app)
	if err != nil {
		t.Fatalf("Serialize without the collections: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(line, "#") {
			t.Errorf("unexpected sample without collections: %q", line)
		}
	}
}

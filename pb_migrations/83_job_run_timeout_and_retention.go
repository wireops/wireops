package pb_migrations

import (
	"slices"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

const jobRunExpiryIndex = "CREATE INDEX idx_job_runs_terminal_expiry ON job_runs (expires_at) WHERE status IN ('success', 'error', 'stalled', 'forgotten') AND expires_at != ''"

func init() {
	m.Register(func(app core.App) error {
		col, err := app.FindCollectionByNameOrId("job_runs")
		if err != nil {
			return err
		}
		col.Fields.Add(&core.NumberField{Name: "timeout_seconds", OnlyInt: true})
		if !slices.Contains(col.Indexes, jobRunExpiryIndex) {
			col.Indexes = append(col.Indexes, jobRunExpiryIndex)
		}
		return app.Save(col)
	}, func(app core.App) error {
		col, err := app.FindCollectionByNameOrId("job_runs")
		if err != nil {
			return err
		}
		col.Fields.RemoveByName("timeout_seconds")
		col.Indexes = slices.DeleteFunc(col.Indexes, func(index string) bool {
			return index == jobRunExpiryIndex
		})
		return app.Save(col)
	})
}

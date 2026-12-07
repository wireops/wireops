package pb_migrations

import (
	"slices"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

const workerCommandExpiryIndex = "CREATE INDEX idx_worker_commands_terminal_expiry ON worker_commands (expires_at) WHERE status IN ('success', 'error', 'timed_out', 'cancelled') AND expires_at != ''"

func init() {
	m.Register(func(app core.App) error {
		col, err := app.FindCollectionByNameOrId("worker_commands")
		if err != nil {
			return err
		}
		col.ListRule = nil
		col.ViewRule = nil
		col.Fields.GetByName("payload").SetHidden(true)
		col.Fields.GetByName("result").SetHidden(true)
		if !slices.Contains(col.Indexes, workerCommandExpiryIndex) {
			col.Indexes = append(col.Indexes, workerCommandExpiryIndex)
		}
		return app.Save(col)
	}, func(app core.App) error {
		col, err := app.FindCollectionByNameOrId("worker_commands")
		if err != nil {
			return err
		}
		col.Indexes = slices.DeleteFunc(col.Indexes, func(index string) bool {
			return index == workerCommandExpiryIndex
		})
		// Keep the access restriction on rollback because legacy records can
		// still contain credentials.
		return app.Save(col)
	})
}

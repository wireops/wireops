package pb_migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

const deployOperationsCollection = "deploy_operations"

func init() {
	m.Register(func(app core.App) error {
		stacks, err := app.FindCollectionByNameOrId("stacks")
		if err != nil {
			return err
		}
		logs, err := app.FindCollectionByNameOrId("sync_logs")
		if err != nil {
			return err
		}

		operations := core.NewBaseCollection(deployOperationsCollection)
		operations.Fields.Add(
			&core.RelationField{Name: "stack", CollectionId: stacks.Id, MaxSelect: 1, Required: true, CascadeDelete: true},
			&core.RelationField{Name: "sync_log", CollectionId: logs.Id, MaxSelect: 1},
			&core.TextField{Name: "trigger", Max: 32, Required: true},
			&core.TextField{Name: "requested_by", Max: 64, Required: true},
			&core.SelectField{Name: "state", MaxSelect: 1, Required: true,
				Values: []string{"queued", "running", "success", "error", "degraded", "noop", "busy", "commit_mismatch"}},
			&core.TextField{Name: "expected_commit", Max: 40},
			&core.TextField{Name: "observed_commit", Max: 40},
			&core.TextField{Name: "deployed_commit", Max: 40},
			&core.NumberField{Name: "deployed_version", OnlyInt: true},
			&core.TextField{Name: "stack_status", Max: 32},
			&core.TextField{Name: "busy_operation_id", Max: 64},
			&core.TextField{Name: "busy_sync_log_id", Max: 64},
			&core.TextField{Name: "error", Max: 2048},
			&core.JSONField{Name: "health"},
			&core.JSONField{Name: "image_digests"},
			&core.DateField{Name: "queued_at", Required: true},
			&core.DateField{Name: "started_at"},
			&core.DateField{Name: "finished_at"},
		)
		operations.AddIndex("idx_deploy_operations_stack_queued", false, "stack, queued_at DESC, id DESC", "")
		operations.AddIndex("idx_deploy_operations_state", false, "state", "")
		return app.Save(operations)
	}, func(app core.App) error {
		collection, err := app.FindCollectionByNameOrId(deployOperationsCollection)
		if err != nil {
			return err
		}
		return app.Delete(collection)
	})
}

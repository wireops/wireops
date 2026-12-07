package pb_migrations

import (
	"slices"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

const syncLogRetentionIndex = "CREATE INDEX idx_sync_logs_stack_created ON sync_logs (stack, created DESC, id DESC)"
const stackRevisionRetentionIndex = "CREATE INDEX idx_stack_revisions_stack_version ON stack_revisions (stack, version DESC)"
const stackPendingLookupIndex = "CREATE INDEX idx_stack_pending_reconciles_stack_created ON stack_pending_reconciles (stack, created DESC, id DESC)"

func init() {
	m.Register(func(app core.App) error {
		logs, err := app.FindCollectionByNameOrId("sync_logs")
		if err != nil {
			return err
		}
		status := logs.Fields.GetByName("status").(*core.SelectField)
		for _, value := range []string{"queue_resumed", "queue_superseded"} {
			if !slices.Contains(status.Values, value) {
				status.Values = append(status.Values, value)
			}
		}
		addRetentionIndex(logs, syncLogRetentionIndex)
		if err := app.Save(logs); err != nil {
			return err
		}

		pending, err := app.FindCollectionByNameOrId("stack_pending_reconciles")
		if err != nil {
			return err
		}
		if pending.Fields.GetByName("sync_log") == nil {
			pending.Fields.Add(&core.RelationField{Name: "sync_log", CollectionId: logs.Id, MaxSelect: 1})
		}
		addRetentionIndex(pending, stackPendingLookupIndex)
		if err := app.Save(pending); err != nil {
			return err
		}
		// Legacy writes saved the pending row first, then its queue log.
		// Leave the link empty if the historical pair cannot be identified.
		if _, err := app.DB().NewQuery(`
			UPDATE stack_pending_reconciles
			SET sync_log = (
				SELECT CASE WHEN count(*) = 1 THEN min(l.id) ELSE '' END FROM sync_logs l
				WHERE l.stack = stack_pending_reconciles.stack AND l.trigger = 'queue' AND l.status = 'queued'
				  AND l.commit_sha = stack_pending_reconciles.commit_sha AND l.created >= stack_pending_reconciles.created
				  AND l.commit_message = 'Added to offline queue (original trigger: ' || stack_pending_reconciles.trigger || ')'
			)
			WHERE sync_log = ''
			  AND NOT EXISTS (
				SELECT 1 FROM stack_pending_reconciles other
				WHERE other.stack = stack_pending_reconciles.stack AND other.id != stack_pending_reconciles.id
				  AND other.commit_sha = stack_pending_reconciles.commit_sha AND other.trigger = stack_pending_reconciles.trigger
			  )
		`).Execute(); err != nil {
			return err
		}

		revisions, err := app.FindCollectionByNameOrId("stack_revisions")
		if err != nil {
			return err
		}
		addRetentionIndex(revisions, stackRevisionRetentionIndex)
		return app.Save(revisions)
	}, nil)
}

func addRetentionIndex(col *core.Collection, index string) {
	if !slices.Contains(col.Indexes, index) {
		col.Indexes = append(col.Indexes, index)
	}
}

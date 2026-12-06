package pb_migrations

import (
	"slices"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// "interrupted" marks a stack the boot recovery (internal/sync/boot.go) moved
// from "syncing" to "error" because a server restart cut its reconcile short.
// It is not a deploy failure — the reconcile's outcome is unknown — and it is
// what lets the reconciler return such a stack to "active" once it finds
// nothing left to deploy, while a genuine error keeps its status.
//
// Rows recovered before this migration carry no reason and cannot be told
// apart from other errors after the fact, so none is backfilled.
const lastErrorReasonInterrupted = "interrupted"

func init() {
	m.Register(func(app core.App) error {
		col, err := app.FindCollectionByNameOrId("stacks")
		if err != nil {
			return err
		}
		field, ok := col.Fields.GetByName("last_error_reason").(*core.SelectField)
		if !ok || slices.Contains(field.Values, lastErrorReasonInterrupted) {
			return nil
		}
		field.Values = append(field.Values, lastErrorReasonInterrupted)
		return app.Save(col)
	}, func(app core.App) error {
		col, err := app.FindCollectionByNameOrId("stacks")
		if err != nil {
			return err
		}
		field, ok := col.Fields.GetByName("last_error_reason").(*core.SelectField)
		if !ok || !slices.Contains(field.Values, lastErrorReasonInterrupted) {
			return nil
		}
		// Clear the value first, or those rows would fail validation on
		// their next save.
		if _, err := app.DB().Update("stacks", dbx.Params{"last_error_reason": ""}, dbx.HashExp{"last_error_reason": lastErrorReasonInterrupted}).Execute(); err != nil {
			return err
		}
		field.Values = slices.DeleteFunc(field.Values, func(v string) bool { return v == lastErrorReasonInterrupted })
		return app.Save(col)
	})
}

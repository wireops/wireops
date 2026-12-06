package pb_migrations

import (
	"testing"

	"github.com/pocketbase/pocketbase/core"
)

const migration80File = "80_add_interrupted_last_error_reason.go"

func migration80(t *testing.T) *core.Migration {
	t.Helper()
	for _, item := range core.AppMigrations.Items() {
		if item.File == migration80File {
			return item
		}
	}
	t.Fatalf("migration %q not found", migration80File)
	return nil
}

func TestMigration80AddsAndRemovesInterruptedReason(t *testing.T) {
	app := newLastErrorReasonMigrationTestApp(t)
	if err := migration78(t).Up(app); err != nil {
		t.Fatalf("migration 78 up(): %v", err)
	}
	migration := migration80(t)
	if err := migration.Up(app); err != nil {
		t.Fatalf("up(): %v", err)
	}
	// Replaying must not add the value twice.
	if err := migration.Up(app); err != nil {
		t.Fatalf("second up(): %v", err)
	}
	stacks, err := app.FindCollectionByNameOrId("stacks")
	if err != nil {
		t.Fatal(err)
	}
	field := stacks.Fields.GetByName("last_error_reason").(*core.SelectField)
	want := []string{"timeout", "dispatch", "compose", "interrupted"}
	if len(field.Values) != len(want) {
		t.Fatalf("last_error_reason values = %v, want %v", field.Values, want)
	}
	for i, v := range want {
		if field.Values[i] != v {
			t.Fatalf("last_error_reason values = %v, want %v", field.Values, want)
		}
	}

	record := core.NewRecord(stacks)
	record.Set("name", "example")
	record.Set("last_error_reason", "interrupted")
	if err := app.Save(record); err != nil {
		t.Fatalf("saving last_error_reason=interrupted: %v", err)
	}

	if err := migration.Down(app); err != nil {
		t.Fatalf("down(): %v", err)
	}
	stacks, err = app.FindCollectionByNameOrId("stacks")
	if err != nil {
		t.Fatal(err)
	}
	field = stacks.Fields.GetByName("last_error_reason").(*core.SelectField)
	if len(field.Values) != 3 {
		t.Fatalf("last_error_reason values after down = %v, want the three deploy reasons", field.Values)
	}
	record, err = app.FindRecordById("stacks", record.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got := record.GetString("last_error_reason"); got != "" {
		t.Fatalf("last_error_reason after down = %q, want it cleared", got)
	}
	// The cleared row must still be savable under the narrowed option set.
	if err := app.Save(record); err != nil {
		t.Fatalf("saving a row after down(): %v", err)
	}
}

func TestMigration80SkipsWithoutLastErrorReason(t *testing.T) {
	app := newLastErrorReasonMigrationTestApp(t)
	if err := migration80(t).Up(app); err != nil {
		t.Fatalf("up() without last_error_reason: %v", err)
	}
	if err := migration80(t).Down(app); err != nil {
		t.Fatalf("down() without last_error_reason: %v", err)
	}
}

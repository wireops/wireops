package backup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPruneRemoteScheduledBackupsKeepsManualAndReservedCopies(t *testing.T) {
	app := newS3TestApp(t)
	server := newFakeS3Server()
	defer server.Close()
	saveS3Integration(t, app, true, fakeS3Config(t, server, "wireops-backups"))
	app.Settings().Backups.CronMaxKeep = 1

	const newest = "@auto_pb_backup_wireops_20261204030000.zip"
	const old = "@auto_pb_backup_wireops_20261203030000.zip"
	const reserved = "@auto_pb_backup_wireops_20261202030000.zip"
	const manual = "manual.zip"
	const likeAuto = "@auto_pb_backup_notes.zip"
	for _, name := range []string{newest, old, reserved, manual, likeAuto} {
		if err := PutRemote(t.Context(), app, name, strings.NewReader("test"), 4); err != nil {
			t.Fatal(err)
		}
	}
	reservePendingRestoreKey(reserved)
	defer releasePendingRestoreKey(reserved)

	if err := PruneRemoteScheduledBackups(t.Context(), app, "@auto_pb_backup_wireops_20261205030000.zip"); err == nil {
		t.Fatal("pruning requires the new replica to be visible")
	}
	if err := PruneRemoteScheduledBackups(t.Context(), app, newest); err != nil {
		t.Fatal(err)
	}
	objects, err := List(app)
	if err != nil {
		t.Fatal(err)
	}
	remaining := make(map[string]bool)
	for _, info := range objects {
		remaining[info.Key] = info.Remote
	}
	if remaining[old] || !remaining[newest] || !remaining[reserved] || !remaining[manual] || !remaining[likeAuto] {
		t.Fatalf("unexpected remaining replicas: %v", remaining)
	}
}

func TestRemoteScheduledPruningSerializesListingsWithDeletions(t *testing.T) {
	app := newS3TestApp(t)
	deleting, releaseDelete := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseDelete) })
	listings := make(chan struct{}, 3)
	server := &fakeS3Server{objects: make(map[string]fakeS3Object)}
	server.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete:
			select {
			case <-deleting:
			default:
				close(deleting)
			}
			<-releaseDelete
		case r.URL.Query().Get("list-type") == "2":
			listings <- struct{}{}
		}
		server.handle(w, r)
	}))
	t.Cleanup(server.Close)
	defer release()
	saveS3Integration(t, app, true, fakeS3Config(t, server, "wireops-backups"))
	app.Settings().Backups.CronMaxKeep = 1
	const newer = "@auto_pb_backup_wireops_20261204030000.zip"
	const older = "@auto_pb_backup_wireops_20261203030000.zip"
	for _, key := range []string{newer, older} {
		if err := PutRemote(t.Context(), app, key, strings.NewReader("test"), 4); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- PruneRemoteScheduledBackups(ctx, app, newer) }()
	select {
	case <-deleting:
	case <-ctx.Done():
		t.Fatal("first pruning pass did not start deleting its candidate")
	}
	<-listings
	go func() { second <- PruneRemoteScheduledBackups(ctx, app, older) }()
	select {
	case <-listings:
		t.Error("second pruning pass listed replicas during the first pass")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err == nil || !strings.Contains(err.Error(), "missing from the remote listing") {
		t.Fatalf("second prune should observe that its replica was removed, got %v", err)
	}
	if server.objectCount() != 1 {
		t.Fatal("pruning must leave a scheduled backup in remote storage")
	}
}

func TestReplicationKeepsLocalCopyAndFlagsRemoteInList(t *testing.T) {
	app := newS3TestApp(t)
	server := newFakeS3Server()
	defer server.Close()

	saveS3Integration(t, app, true, fakeS3Config(t, server, "wireops-backups"))

	const name = "wireops_replication_test.zip"
	if err := Create(context.Background(), app, name); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	attempted, err := MirrorLocalBackupToRemote(context.Background(), app, name)
	if !attempted {
		t.Fatal("expected a mirror attempt with remote storage enabled")
	}
	if err != nil {
		t.Fatalf("MirrorLocalBackupToRemote failed: %v", err)
	}

	// Local copy must still be there — mirroring replicates, it doesn't move.
	fsys, fsErr := app.NewBackupsFilesystem()
	if fsErr != nil {
		t.Fatalf("failed to load local backups filesystem: %v", fsErr)
	}
	exists, existsErr := fsys.Exists(name)
	fsys.Close()
	if existsErr != nil {
		t.Fatalf("failed to check local backup: %v", existsErr)
	}
	if !exists {
		t.Fatal("expected the local copy to survive a successful mirror")
	}

	if server.objectCount() == 0 {
		t.Fatal("expected the fake S3 server to have received the mirrored object")
	}

	list, err := List(app)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	var found *Info
	for i := range list {
		if list[i].Key == name {
			found = &list[i]
		}
	}
	if found == nil {
		t.Fatalf("expected %q in list, got %+v", name, list)
	}
	if !found.Remote {
		t.Fatalf("expected %q to be flagged Remote after a successful mirror, got %+v", name, found)
	}
}

func TestReplicationDeleteRemovesBothCopies(t *testing.T) {
	app := newS3TestApp(t)
	server := newFakeS3Server()
	defer server.Close()

	saveS3Integration(t, app, true, fakeS3Config(t, server, "wireops-backups"))

	const name = "wireops_replication_delete_test.zip"
	if err := Create(context.Background(), app, name); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if _, err := MirrorLocalBackupToRemote(context.Background(), app, name); err != nil {
		t.Fatalf("MirrorLocalBackupToRemote failed: %v", err)
	}

	if err := Delete(app, name); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	fsys, fsErr := app.NewBackupsFilesystem()
	if fsErr != nil {
		t.Fatalf("failed to load local backups filesystem: %v", fsErr)
	}
	exists, existsErr := fsys.Exists(name)
	fsys.Close()
	if existsErr != nil {
		t.Fatalf("failed to check local backup: %v", existsErr)
	}
	if exists {
		t.Fatal("expected the local copy to be removed by Delete")
	}

	list, err := List(app)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	for _, info := range list {
		if info.Key == name {
			t.Fatalf("expected %q to be fully removed, still present in %+v", name, list)
		}
	}
}

func TestSyncLocalFetchesRemoteOnlyBackup(t *testing.T) {
	app := newS3TestApp(t)
	server := newFakeS3Server()
	defer server.Close()

	saveS3Integration(t, app, true, fakeS3Config(t, server, "wireops-backups"))

	const name = "wireops_sync_local_test.zip"
	if err := Create(context.Background(), app, name); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if _, err := MirrorLocalBackupToRemote(context.Background(), app, name); err != nil {
		t.Fatalf("MirrorLocalBackupToRemote failed: %v", err)
	}

	// Simulate a remote-only backup: local copy removed independently of
	// backup.Delete (e.g. manual disk cleanup, or an object uploaded
	// straight into the bucket and never created locally).
	fsys, fsErr := app.NewBackupsFilesystem()
	if fsErr != nil {
		t.Fatalf("failed to load local backups filesystem: %v", fsErr)
	}
	if err := fsys.Delete(name); err != nil {
		t.Fatalf("failed to remove local copy: %v", err)
	}
	fsys.Close()

	list, err := List(app)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	var before *Info
	for i := range list {
		if list[i].Key == name {
			before = &list[i]
		}
	}
	if before == nil || before.Local || !before.Remote {
		t.Fatalf("expected %q to be remote-only before sync, got %+v", name, before)
	}

	if err := SyncLocal(context.Background(), app, name); err != nil {
		t.Fatalf("SyncLocal failed: %v", err)
	}

	fsys, fsErr = app.NewBackupsFilesystem()
	if fsErr != nil {
		t.Fatalf("failed to load local backups filesystem: %v", fsErr)
	}
	exists, existsErr := fsys.Exists(name)
	fsys.Close()
	if existsErr != nil {
		t.Fatalf("failed to check local backup: %v", existsErr)
	}
	if !exists {
		t.Fatal("expected SyncLocal to have restored the local copy")
	}
}

func TestSyncLocalNoopWhenAlreadyLocal(t *testing.T) {
	app := newS3TestApp(t)

	const name = "wireops_sync_local_noop_test.zip"
	if err := Create(context.Background(), app, name); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := SyncLocal(context.Background(), app, name); err != nil {
		t.Fatalf("expected no error for an already-local backup, got %v", err)
	}
}

func TestSyncLocalErrorsWhenRemoteDisabledAndNotLocal(t *testing.T) {
	app := newS3TestApp(t)

	if err := SyncLocal(context.Background(), app, "does_not_exist.zip"); err == nil {
		t.Fatal("expected an error when the backup isn't local and remote storage isn't enabled")
	}
}

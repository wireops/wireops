package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
	"golang.org/x/sync/semaphore"

	"github.com/wireops/wireops/internal/backup/remote"
	"github.com/wireops/wireops/internal/safepath"
)

var remotePruneSlot = semaphore.NewWeighted(1)

// PutRemote uploads r (size bytes) under key to the configured S3
// integration, encrypting content first unless explicitly disabled (see
// remoteEncryptContent) — used both by Upload (operator-provided files) and
// MirrorLocalBackupToRemote (locally-created backups).
func PutRemote(ctx context.Context, app core.App, key string, r io.Reader, size int64) error {
	storage, err := buildRemoteStorage(app)
	if err != nil {
		return fmt.Errorf("failed to load remote backup storage: %w", err)
	}
	defer storage.Close()

	if err := storage.EnsurePrefix(ctx); err != nil {
		app.Logger().Warn("failed to ensure remote backup prefix", "error", err.Error())
	}

	if !remoteEncryptContent(app) {
		return storage.Put(ctx, key, r, size, nil)
	}

	km, err := buildRemoteKeyManager(app)
	if err != nil {
		return fmt.Errorf("failed to load KMS key manager: %w", err)
	}
	return remote.EncryptedPut(ctx, storage, key, r, secretKeyFromEnv(), km)
}

// GetRemote downloads key from the configured S3 integration, reversing
// whatever content encryption was applied at upload time.
//
// Which decryption (if any) to apply is decided from the object's own
// metadata (see remote.EncryptedGet), not from the current encrypt_content
// setting — an object stays encrypted (or plain) as it was written even if
// encrypt_content is later toggled, so decrypting on the current setting
// would either fail or silently return ciphertext.
func GetRemote(ctx context.Context, app core.App, key string) (io.ReadCloser, error) {
	storage, err := buildRemoteStorage(app)
	if err != nil {
		return nil, fmt.Errorf("failed to load remote backup storage: %w", err)
	}

	km, err := buildRemoteKeyManager(app)
	if err != nil {
		return nil, fmt.Errorf("failed to load KMS key manager: %w", err)
	}
	body, err := remote.EncryptedGet(ctx, storage, key, secretKeyFromEnv(), km)
	if err != nil {
		return nil, fmt.Errorf("failed to download remote backup: %w", err)
	}
	return body, nil
}

// MirrorLocalBackupToRemote replicates a local backup to remote storage (if
// enabled) — the local copy is never removed; remote storage is an
// additional copy, not a replacement. wireops's own S3 client does the
// upload instead of PocketBase's native one (see internal/backup/s3_integration.go).
//
// Bound to app.OnBackupCreate() (see internal/hooks), so it runs for both
// manual creation (backup.Create) and PocketBase's cron autobackup job —
// both call app.CreateBackup internally, and that hook fires either way.
// Also called directly from Upload for operator-provided files.
//
// attempted reports whether a mirror was actually attempted (remote storage
// enabled) — callers use it to decide whether to audit-log/notify, since a
// disabled remote is the normal, silent no-op case, not worth recording.
func MirrorLocalBackupToRemote(ctx context.Context, app core.App, name string) (attempted bool, err error) {
	if name == "" {
		return false, nil
	}
	enabled, err := remoteEnabled(app)
	if err != nil {
		return false, fmt.Errorf("failed to check remote backup storage: %w", err)
	}
	if !enabled {
		return false, nil
	}

	fsys, err := app.NewBackupsFilesystem()
	if err != nil {
		return true, fmt.Errorf("failed to load local backups filesystem: %w", err)
	}
	defer fsys.Close()

	reader, err := fsys.GetReader(name)
	if err != nil {
		return true, fmt.Errorf("failed to open local backup %q: %w", name, err)
	}
	defer reader.Close()

	if err := PutRemote(ctx, app, name, reader, reader.Size()); err != nil {
		return true, fmt.Errorf("failed to mirror backup %q to remote storage: %w", name, err)
	}
	return true, nil
}

// PruneRemoteScheduledBackups applies the automatic backup count to the S3
// replica after a successful scheduled mirror. PocketBase rotates local backups.
func PruneRemoteScheduledBackups(ctx context.Context, app core.App, createdKey string) error {
	keep := app.Settings().Backups.CronMaxKeep
	if keep <= 0 || !isScheduledBackupKey(createdKey) {
		return nil
	}
	// Concurrent passes must choose their deletions from successive listings.
	if err := remotePruneSlot.Acquire(ctx, 1); err != nil {
		return err
	}
	defer remotePruneSlot.Release(1)

	storage, err := buildRemoteStorage(app)
	if err != nil {
		return err
	}
	defer storage.Close()

	objects, err := storage.List(ctx)
	if err != nil {
		return err
	}
	old := make([]remote.Info, 0, len(objects))
	found := false
	for _, object := range objects {
		if object.Key == createdKey {
			found = true
		} else if isScheduledBackupKey(object.Key) {
			old = append(old, object)
		}
	}
	if !found {
		return fmt.Errorf("new scheduled backup %q is missing from the remote listing", createdKey)
	}
	sort.Slice(old, func(i, j int) bool {
		if old[i].Modified.Equal(old[j].Modified) {
			return old[i].Key > old[j].Key
		}
		return old[i].Modified.After(old[j].Modified)
	})

	var errs []error
	for _, object := range old[min(keep-1, len(old)):] {
		if err := deleteScheduledReplica(ctx, app, storage, object.Key); err != nil {
			errs = append(errs, fmt.Errorf("delete scheduled backup replica %q: %w", object.Key, err))
		}
	}
	return errors.Join(errs...)
}

func isScheduledBackupKey(key string) bool {
	// PocketBase names automatic archives @auto_pb_backup_<app>_<UTC timestamp>.zip.
	if !strings.HasPrefix(key, "@auto_pb_backup_") || !strings.HasSuffix(key, ".zip") || safepath.ValidateBackupKey(key) != nil {
		return false
	}
	base := strings.TrimSuffix(key, ".zip")
	_, err := time.Parse("20060102150405", base[strings.LastIndexByte(base, '_')+1:])
	return err == nil
}

func deleteScheduledReplica(ctx context.Context, app core.App, storage remote.Storage, key string) error {
	restoreMu.Lock()
	defer restoreMu.Unlock()

	if active, _ := app.Store().Get(core.StoreKeyActiveBackup).(string); active == key || pendingRestoreKeys[key] > 0 {
		return nil
	}
	return storage.Delete(ctx, key)
}

// downloadRemoteToLocal fetches key from remote storage into fsys (the
// local backups filesystem) — used by Restore when the requested backup
// isn't present locally (the normal case once remote storage is enabled;
// see MirrorLocalBackupToRemote).
func downloadRemoteToLocal(ctx context.Context, app core.App, fsys *filesystem.System, key string) error {
	body, err := GetRemote(ctx, app, key)
	if err != nil {
		return err
	}
	defer body.Close()

	data, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("failed to read remote backup: %w", err)
	}
	return fsys.Upload(data, key)
}

// SyncLocal pulls a remote-only backup (uploaded straight into the bucket,
// or whose local copy was removed independently) down onto local disk, so
// it can be restored — core.App.RestoreBackup always reads locally, it
// never has a remote fallback of its own. A no-op if key is already local.
func SyncLocal(ctx context.Context, app core.App, key string) error {
	if err := safepath.ValidateBackupKey(key); err != nil {
		return err
	}

	fsys, err := app.NewBackupsFilesystem()
	if err != nil {
		return fmt.Errorf("failed to load local backups filesystem: %w", err)
	}
	defer fsys.Close()

	localExists, err := fsys.Exists(key)
	if err != nil {
		return fmt.Errorf("failed to check for existing local backup: %w", err)
	}
	if localExists {
		return nil
	}

	enabled, err := remoteEnabled(app)
	if err != nil {
		return fmt.Errorf("failed to check remote backup storage: %w", err)
	}
	if !enabled {
		return errors.New("remote backup storage is not enabled")
	}

	if err := downloadRemoteToLocal(ctx, app, fsys, key); err != nil {
		return fmt.Errorf("failed to fetch backup %q from remote storage: %w", key, err)
	}
	return nil
}

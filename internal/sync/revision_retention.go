package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/wireops/wireops/internal/config"
)

const revisionPruneSuffix = ".wireops-prune"

// RecoverStagedRevisions finishes interrupted pruning before the server
// starts serving revisions, regardless of its current retention policy.
func (s *Scheduler) RecoverStagedRevisions() error {
	storage, err := os.OpenRoot(s.reconciler.renderer.stackStorage)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer storage.Close()
	entries, err := fs.ReadDir(storage.FS(), ".")
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() {
			if err := s.reconciler.recoverStackRevisionStorage(storage, entry.Name()); err != nil {
				errs = append(errs, fmt.Errorf("stack %s: %w", entry.Name(), err))
			}
		}
	}
	return errors.Join(errs...)
}

func (r *Reconciler) recoverStackRevisionStorage(storage *os.Root, stackID string) error {
	dir, err := storage.OpenRoot(stackID)
	if err != nil {
		return err
	}
	defer dir.Close()
	staged, err := stagedRevisionFiles(dir)
	if err != nil || len(staged) == 0 {
		return err
	}
	stack, err := r.app.FindRecordById("stacks", stackID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	revisions, err := r.app.FindRecordsByFilter("stack_revisions", "stack = {:stack}", "", 0, 0, dbx.Params{"stack": stackID})
	if err != nil {
		return err
	}
	return recoverStagedRevisions(dir, staged, revisionVersionCounts(revisions), stack.GetInt("current_version"), stack.GetInt("deployed_version"))
}

func revisionVersionCounts(revisions []*core.Record) map[int]int {
	counts := make(map[int]int, len(revisions))
	for _, revision := range revisions {
		counts[revision.GetInt("version")]++
	}
	return counts
}

func (r *Reconciler) retainRevisions(ctx context.Context, stack *core.Record, now time.Time, policy config.StackRetention, apply bool) (RetentionCounts, error) {
	var counts RetentionCounts
	revisions, err := r.app.FindRecordsByFilter("stack_revisions", "stack = {:stack}", "-version,-id", 0, 0, dbx.Params{"stack": stack.Id})
	if err != nil || len(revisions) == 0 {
		return counts, err
	}

	// Open a root so a misnamed file or a symlink cannot redirect deletions
	// outside the configured stack storage.
	storage, err := os.OpenRoot(r.renderer.stackStorage)
	if err != nil {
		return counts, err
	}
	defer storage.Close()
	if !filepath.IsLocal(stack.Id) || filepath.Base(stack.Id) != stack.Id || stack.Id == "." {
		return counts, fmt.Errorf("invalid stack ID in revision storage: %q", stack.Id)
	}
	entry, err := storage.Lstat(stack.Id)
	if err != nil {
		return counts, err
	}
	if !entry.IsDir() {
		return counts, fmt.Errorf("revision storage for stack %s is not a directory", stack.Id)
	}
	directory, err := storage.OpenRoot(stack.Id)
	if err != nil {
		return counts, err
	}
	defer directory.Close()

	current, deployed := stack.GetInt("current_version"), stack.GetInt("deployed_version")
	versionCounts := revisionVersionCounts(revisions)
	var errs []error
	if apply {
		staged, err := stagedRevisionFiles(directory)
		if err != nil {
			errs = append(errs, err)
		} else if err := recoverStagedRevisions(directory, staged, versionCounts, current, deployed); err != nil {
			errs = append(errs, err)
		}
	}

	cutoff := now.AddDate(0, 0, -policy.RevisionDays)
	var candidates []*core.Record
	for index, revision := range revisions {
		version := revision.GetInt("version")
		created := revision.GetDateTime("created")
		if index < policy.KeepRevisions || version == current || version == deployed || version <= 0 ||
			versionCounts[version] > 1 || created.IsZero() || created.Time().After(cutoff) {
			counts.Protected++
			continue
		}
		filename := fmt.Sprintf("v%d.yml", version)
		info, err := directory.Lstat(filename)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			counts.Protected++
			continue
		}
		if info != nil && !info.Mode().IsRegular() {
			counts.Protected++
			continue
		}
		if info != nil {
			counts.PayloadBytes += info.Size()
		}
		counts.Candidates++
		candidates = append(candidates, revision)
	}
	if !apply {
		return counts, errors.Join(errs...)
	}

	const batchSize = 50
	slices.Reverse(candidates)
	for _, revision := range candidates[:min(batchSize, len(candidates))] {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := r.pruneRevision(directory, revision); err != nil {
			errs = append(errs, err)
			continue
		}
		counts.Removed++
	}
	return counts, errors.Join(errs...)
}

func (r *Reconciler) pruneRevision(root *os.Root, revision *core.Record) error {
	filename := fmt.Sprintf("v%d.yml", revision.GetInt("version"))
	staged := filename + revisionPruneSuffix
	if _, err := root.Lstat(staged); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot prune %s with an unrecovered staging file", filename)
	}
	entry, statErr := root.Lstat(filename)
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return statErr
	}
	if entry != nil {
		if !entry.Mode().IsRegular() {
			return fmt.Errorf("revision %s is not a regular file", filename)
		}
		if err := root.Rename(filename, staged); err != nil {
			return err
		}
	}
	if err := r.app.Delete(revision); err != nil {
		if entry != nil {
			return errors.Join(err, root.Rename(staged, filename))
		}
		return err
	}
	if entry != nil {
		return root.Remove(staged)
	}
	return nil
}

func stagedRevisionFiles(root *os.Root) (map[int]string, error) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	stagedFiles := make(map[int]string)
	for _, entry := range entries {
		filename, staged := strings.CutSuffix(entry.Name(), revisionPruneSuffix)
		if !staged || !entry.Type().IsRegular() {
			continue
		}
		version, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filename, "v"), ".yml"))
		if err != nil || version <= 0 || filename != fmt.Sprintf("v%d.yml", version) {
			continue
		}
		stagedFiles[version] = filename
	}
	return stagedFiles, nil
}

// A staged file with a live DB row belongs to an interrupted deletion and
// must be restored. If the DB deletion committed, only the file cleanup remains.
func recoverStagedRevisions(root *os.Root, stagedFiles map[int]string, versions map[int]int, current, deployed int) error {
	var errs []error
	for version, filename := range stagedFiles {
		staged := filename + revisionPruneSuffix
		var err error
		if versions[version] > 0 || version == current || version == deployed {
			if _, err := root.Lstat(filename); !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("cannot restore staged revision %s because its original path is occupied", filename))
				continue
			}
			err = root.Rename(staged, filename)
		} else {
			err = root.Remove(staged)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

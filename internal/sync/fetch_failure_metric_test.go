package sync

import (
	"context"
	"testing"

	"github.com/wireops/wireops/internal/statemetrics"
)

// An invalid repository ID fails inside CloneOrFetchContext before touching
// the network, with an error that is not retried — the cheapest way to make
// cloneOrFetchWithRetry give up.
const unfetchableRepoID = "../escape"

func TestCloneOrFetchWithRetryCountsGiveUp(t *testing.T) {
	statemetrics.ResetForTest()
	t.Cleanup(statemetrics.ResetForTest)
	r := &Reconciler{}

	for i := 0; i < 2; i++ {
		if _, err := r.cloneOrFetchWithRetry(context.Background(), unfetchableRepoID, "https://example.com/r.git", "main", nil, t.TempDir()); err == nil {
			t.Fatal("cloneOrFetchWithRetry succeeded, want an error")
		}
	}
	if got := statemetrics.FetchFailureCount(unfetchableRepoID); got != 2 {
		t.Fatalf("fetch failures = %d, want 2", got)
	}
}

func TestCloneOrFetchWithRetrySkipsCountOnCancel(t *testing.T) {
	statemetrics.ResetForTest()
	t.Cleanup(statemetrics.ResetForTest)
	r := &Reconciler{}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.cloneOrFetchWithRetry(ctx, unfetchableRepoID, "https://example.com/r.git", "main", nil, t.TempDir()); err == nil {
		t.Fatal("cloneOrFetchWithRetry succeeded, want an error")
	}
	if got := statemetrics.FetchFailureCount(unfetchableRepoID); got != 0 {
		t.Fatalf("fetch failures = %d after a cancelled fetch, want 0", got)
	}
}

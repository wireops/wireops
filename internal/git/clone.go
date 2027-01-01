package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

func CloneOrFetch(repoID, gitURL, branch string, auth transport.AuthMethod, workspace string) (*gogit.Repository, error) {
	return CloneOrFetchContext(context.Background(), repoID, gitURL, branch, auth, workspace)
}

func CloneOrFetchContext(ctx context.Context, repoID, gitURL, branch string, auth transport.AuthMethod, workspace string) (*gogit.Repository, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// A repository ID must resolve to exactly one directory entry directly
	// under workspace. Checking the *cleaned* value (rather than the raw
	// input) is what catches an empty or "." ID, which would otherwise slip
	// through every separator/traversal check and make repoDir the workspace
	// root itself. Once the ID is known to be a single component already in
	// clean form, the only traversal-capable value left is exactly "..",
	// which IsLocal refuses together with absolute paths — consecutive dots
	// elsewhere in a name (e.g. "repo..mirror") are just characters in a
	// directory entry.
	cleaned := filepath.Clean(repoID)
	if cleaned != repoID || cleaned == "." || !filepath.IsLocal(cleaned) || filepath.Base(cleaned) != cleaned {
		return nil, fmt.Errorf("invalid repository ID: %s", repoID)
	}

	repoDir := filepath.Join(workspace, cleaned)
	if rel, err := filepath.Rel(workspace, repoDir); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return nil, fmt.Errorf("invalid repository path traversal: %s", repoID)
	}

	if _, err := os.Stat(filepath.Join(repoDir, ".git")); os.IsNotExist(err) {
		return cloneRepo(ctx, repoDir, gitURL, branch, auth)
	}

	return fetchRepo(ctx, repoDir, branch, auth)
}

func cloneRepo(ctx context.Context, dir, gitURL, branch string, auth transport.AuthMethod) (*gogit.Repository, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create repo dir: %w", err)
	}

	opts := &gogit.CloneOptions{
		URL:           gitURL,
		ReferenceName: plumbing.NewBranchReferenceName(branch),
		SingleBranch:  true,
		Depth:         0,
		Auth:          auth,
	}

	repo, err := gogit.PlainCloneContext(ctx, dir, false, opts)
	if err != nil {
		return nil, fmt.Errorf("git clone failed: %w", err)
	}

	return repo, nil
}

func fetchRepo(ctx context.Context, dir, branch string, auth transport.AuthMethod) (*gogit.Repository, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	repo, err := gogit.PlainOpen(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to open repo: %w", err)
	}

	fetchOpts := &gogit.FetchOptions{
		Auth:  auth,
		Force: true,
	}

	err = repo.FetchContext(ctx, fetchOpts)
	if err != nil && err != gogit.NoErrAlreadyUpToDate {
		return nil, fmt.Errorf("git fetch failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	wt, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("failed to get worktree: %w", err)
	}

	resetOpts := &gogit.ResetOptions{
		Commit: plumbing.ZeroHash,
		Mode:   gogit.HardReset,
	}

	remoteRef, err := repo.Reference(plumbing.NewRemoteReferenceName("origin", branch), true)
	if err != nil {
		return nil, fmt.Errorf("failed to get remote ref: %w", err)
	}
	resetOpts.Commit = remoteRef.Hash()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := wt.Reset(resetOpts); err != nil {
		return nil, fmt.Errorf("git reset failed: %w", err)
	}

	return repo, nil
}

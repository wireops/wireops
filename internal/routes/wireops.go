package routes

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/wireops/wireops/internal/compose"
	"github.com/wireops/wireops/internal/safepath"
	"github.com/wireops/wireops/internal/manifest"
)

// composeFilenamePattern matches conventional compose filenames (compose.yml,
// docker-compose.yaml, etc) so a file with a YAML syntax error or no services
// can be reported as "found but invalid" instead of silently being treated as
// just another non-compose file in the directory.
var composeFilenamePattern = regexp.MustCompile(`(?i)^(docker-)?compose\.ya?ml$`)

func wireopsValidationErrors(err error) []string {
	var valErr *manifest.ValidationError
	if errors.As(err, &valErr) {
		return valErr.Errors
	}
	return []string{err.Error()}
}

// resolveWireopsComposeFile locates the single compose file alongside a
// wireops.yaml at wireopsFile (relative to repoDir), non-recursively. It
// never returns a Go error for "not found"/"ambiguous" cases — those are
// reported back via def.ResolutionError so the frontend can surface them
// without treating a valid wireops.yaml as a 422.
func resolveWireopsComposeFile(repoDir, wireopsFile string, def *manifest.Definition) {
	cleanWireopsFile, err := safepath.CleanRelativePath(wireopsFile)
	if err != nil {
		def.ResolutionError = fmt.Sprintf("invalid wireops file path %q: %v", wireopsFile, err)
		return
	}

	dir := filepath.Dir(cleanWireopsFile)

	// Repository content is attacker-influenced and git keeps symlinks, so
	// neither the directory nor its entries may resolve outside the checkout.
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		def.ResolutionError = fmt.Sprintf("cannot open repository checkout: %v", err)
		return
	}
	defer root.Close()

	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(dir))
	if err != nil {
		def.ResolutionError = fmt.Sprintf("cannot read directory %q: %v", dir, err)
		return
	}

	var matches []string
	var invalidCandidates []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := root.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		if compose.IsComposeFile(data) {
			matches = append(matches, entry.Name())
			continue
		}
		if composeFilenamePattern.MatchString(entry.Name()) {
			if candErr := compose.ComposeCandidateError(data); candErr != nil {
				invalidCandidates = append(invalidCandidates, fmt.Sprintf("%s: %v", entry.Name(), candErr))
			}
		}
	}
	sort.Strings(matches)

	switch len(matches) {
	case 0:
		if len(invalidCandidates) > 0 {
			def.ResolutionError = fmt.Sprintf("found compose file in %q but it's invalid - %s", dir, strings.Join(invalidCandidates, "; "))
		} else {
			def.ResolutionError = fmt.Sprintf("no compose file found in %q", dir)
		}
	case 1:
		def.ResolvedComposePath = dir
		def.ResolvedComposeFile = matches[0]
	default:
		def.ResolutionError = fmt.Sprintf("multiple compose files in %q, ambiguous: [%s]", dir, strings.Join(matches, ", "))
	}
}

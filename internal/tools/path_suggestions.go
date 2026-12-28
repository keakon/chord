package tools

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/keakon/chord/internal/filefilter"
)

const (
	pathSuggestionTimeout           = 800 * time.Millisecond
	pathSuggestionMaxVisitedEntries = 10_000
	pathSuggestionMaxCandidates     = 2_000
	pathSuggestionMaxResults        = 3
	pathSuggestionMinScore          = 70
)

type pathSuggestionOptions struct {
	Timeout        time.Duration
	MaxVisited     int
	MaxCandidates  int
	MaxSuggestions int
	MinScore       int
}

type pathSuggestion struct {
	Path  string
	Score int
}

var errStopPathSuggestionWalk = errors.New("stop path suggestion walk")

func defaultPathSuggestionOptions() pathSuggestionOptions {
	return pathSuggestionOptions{
		Timeout:        pathSuggestionTimeout,
		MaxVisited:     pathSuggestionMaxVisitedEntries,
		MaxCandidates:  pathSuggestionMaxCandidates,
		MaxSuggestions: pathSuggestionMaxResults,
		MinScore:       pathSuggestionMinScore,
	}
}

func fileNotFoundErrorWithPathSuggestionsInDir(path, baseDir string, kind PathTargetKind) error {
	msg := fmt.Sprintf("file not found: %s", formatToolPathInDir(path, baseDir, path))
	return withPathSuggestionsInDir(msg+missingParentDirectoryHint(path, baseDir), path, baseDir, kind)
}

// missingParentDirectoryHint explains a not-found path whose parent directory
// is gone too. Such paths usually point into a removed temporary worktree or
// assume a different working directory, so retrying sibling file names cannot
// help; naming the nearest directory that exists tells the model where the
// path stopped resolving. The ancestor is a prefix of the requested path, so
// the hint discloses nothing beyond its existence.
func missingParentDirectoryHint(path, baseDir string) string {
	resolved, err := resolveToolPathInDir(path, baseDir)
	if err != nil {
		return ""
	}
	parent := filepath.Dir(resolved)
	if directoryExists(parent) {
		return ""
	}
	hint := fmt.Sprintf("\nThe parent directory %s does not exist", formatToolPathInDir(parent, baseDir, parent))
	if ancestor, ok := nearestExistingAncestor(resolved); ok {
		// A relative request gets a relative answer: an ancestor the formatter
		// leaves absolute (the working directory itself, or a directory above
		// it) would expose the workdir the request never named.
		if shown := formatToolPathInDir(ancestor, baseDir, ancestor); shown != ancestor || filepath.IsAbs(path) {
			hint += fmt.Sprintf(" (nearest existing directory: %s)", shown)
		}
	}
	return hint + "; it may have been removed, or the path assumes a different working directory."
}

// withPathSuggestionsInDir returns baseMsg, optionally followed by a "Did you mean:"
// block when existing-path suggestions are found for path. It lets callers that
// need a custom base message (e.g. patch's "use write to create files" guidance)
// still reuse the same suggestion discovery.
func withPathSuggestionsInDir(baseMsg, path string, baseDir string, kind PathTargetKind) error {
	suggestions := suggestExistingToolPathsInDir(path, baseDir, kind)
	if len(suggestions) == 0 {
		return errors.New(baseMsg)
	}
	var b strings.Builder
	b.WriteString(baseMsg)
	b.WriteString("\nDid you mean:")
	for _, s := range suggestions {
		b.WriteString("\n- ")
		b.WriteString(s)
	}
	return errors.New(b.String())
}

func suggestExistingToolPathsInDir(path string, baseDir string, kind PathTargetKind) []string {
	return suggestExistingToolPathsWithOptionsInDir(path, baseDir, kind, defaultPathSuggestionOptions())
}

func suggestExistingToolPathsWithOptionsInDir(path string, baseDir string, kind PathTargetKind, opts pathSuggestionOptions) []string {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if opts.Timeout <= 0 {
		opts.Timeout = pathSuggestionTimeout
	}
	if opts.MaxVisited <= 0 {
		opts.MaxVisited = pathSuggestionMaxVisitedEntries
	}
	if opts.MaxCandidates <= 0 {
		opts.MaxCandidates = pathSuggestionMaxCandidates
	}
	if opts.MaxSuggestions <= 0 {
		opts.MaxSuggestions = pathSuggestionMaxResults
	}
	if opts.MinScore <= 0 {
		opts.MinScore = pathSuggestionMinScore
	}

	resolved, err := resolveToolPathInDir(path, baseDir)
	if err != nil {
		return nil
	}
	roots := allowedPathSuggestionRootsInDir(baseDir)
	if repaired, ok := suggestWhitespacePathRepairInDir(path, baseDir, kind); ok {
		repairedResolved, err := resolveToolPathInDir(repaired, baseDir)
		if err == nil && pathWithinSuggestionRoots(repairedResolved, roots) {
			return []string{repaired}
		}
		return nil
	}
	// Resolve existing ancestors through symlinks before accepting the path.
	// A lexical /workspace/link/passwdd path must not list /etc when link points
	// there, and an absolute typo outside every root stays silent.
	if !pathWithinSuggestionRoots(resolved, roots) {
		return nil
	}
	deadline := time.Now().Add(opts.Timeout)
	candidateSet := make(map[string]struct{})
	candidates := make([]pathSuggestion, 0, opts.MaxSuggestions)
	addCandidate := func(candidate string, info fs.FileInfo) {
		if len(candidateSet) >= opts.MaxCandidates || time.Now().After(deadline) {
			return
		}
		if !pathSuggestionMatchesKind(info, kind) {
			return
		}
		if _, ok := candidateSet[candidate]; ok {
			return
		}
		score := scorePathSuggestion(resolved, candidate)
		if score < opts.MinScore {
			return
		}
		candidateSet[candidate] = struct{}{}
		candidates = append(candidates, pathSuggestion{Path: formatSuggestedPathInDir(path, candidate, baseDir), Score: score})
	}

	visited := 0
	if parent := filepath.Dir(resolved); parent != "." && directoryExists(parent) {
		scanDirectoryPathSuggestions(parent, kind, deadline, opts, &visited, addCandidate)
	}

	if len(candidates) == 0 {
		ancestor, ok := pathSuggestionSearchRoot(path, resolved, baseDir, roots)
		if ok && pathWithinSuggestionRoots(ancestor, roots) && shouldWalkForPathSuggestions(ancestor) {
			matcher := filefilter.NewGitIgnoreMatcher(ancestor)
			_ = filepath.WalkDir(ancestor, func(candidate string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if time.Now().After(deadline) || visited >= opts.MaxVisited || len(candidateSet) >= opts.MaxCandidates {
					return errStopPathSuggestionWalk
				}
				visited++
				if candidate == ancestor {
					return nil
				}
				rel, relErr := filepath.Rel(ancestor, candidate)
				if relErr == nil {
					relSlash := filepath.ToSlash(rel)
					if matcher.Match(relSlash, d.IsDir()) {
						if d.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
				}
				if d.IsDir() {
					if filefilter.IsSkippedDirName(d.Name()) {
						return filepath.SkipDir
					}
					return nil
				}
				info, infoErr := d.Info()
				if infoErr != nil {
					return nil
				}
				addCandidate(candidate, info)
				return nil
			})
		}
	}

	if len(candidates) == 0 {
		return nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score > candidates[j].Score
		}
		return candidates[i].Path < candidates[j].Path
	})
	limit := min(opts.MaxSuggestions, len(candidates))
	out := make([]string, 0, limit)
	seen := make(map[string]struct{}, limit)
	for _, c := range candidates {
		if _, ok := seen[c.Path]; ok {
			continue
		}
		seen[c.Path] = struct{}{}
		out = append(out, c.Path)
		if len(out) == limit {
			break
		}
	}
	return out
}

func suggestWhitespacePathRepairInDir(path, baseDir string, kind PathTargetKind) (string, bool) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || !strings.Contains(trimmed, " ") {
		return "", false
	}
	for _, repaired := range whitespaceRepairCandidates(trimmed) {
		resolved, err := resolveToolPathInDir(repaired, baseDir)
		if err != nil {
			continue
		}
		if info, statErr := os.Stat(resolved); statErr == nil && pathSuggestionMatchesKind(info, kind) {
			return formatSuggestedPathInDir(path, resolved, baseDir), true
		}
	}
	return "", false
}

// whitespaceRepairCandidates returns paths derived from path by removing spaces.
// It removes one space at a time first (preserving legitimate spaces elsewhere,
// e.g. a real "my folder" component) and only collapses all spaces as a last
// resort, so a single misplaced space does not erase an intentional one. Only
// candidates that stat to an existing path are used by the caller, so removing
// a space from a legitimate spaced path simply yields no match.
func whitespaceRepairCandidates(path string) []string {
	spaceAt := make([]int, 0, strings.Count(path, " "))
	for i := 0; i < len(path); i++ {
		if path[i] == ' ' {
			spaceAt = append(spaceAt, i)
		}
	}
	if len(spaceAt) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(spaceAt)+1)
	out := make([]string, 0, len(spaceAt)+1)
	add := func(s string) {
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, i := range spaceAt {
		add(path[:i] + path[i+1:])
	}
	add(strings.ReplaceAll(path, " ", ""))
	return out
}

func scanDirectoryPathSuggestions(dir string, kind PathTargetKind, deadline time.Time, opts pathSuggestionOptions, visited *int, addCandidate func(string, fs.FileInfo)) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	for time.Now().Before(deadline) && *visited < opts.MaxVisited {
		entries, err := f.ReadDir(128)
		for _, entry := range entries {
			if time.Now().After(deadline) || *visited >= opts.MaxVisited {
				return
			}
			(*visited)++
			if !pathSuggestionDirEntryNeedsInfo(entry, kind) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			addCandidate(filepath.Join(dir, entry.Name()), info)
		}
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			return
		}
	}
}

func pathSuggestionDirEntryNeedsInfo(entry fs.DirEntry, kind PathTargetKind) bool {
	if entry == nil {
		return false
	}
	switch kind {
	case PathTargetRegularFile:
		return entry.Type() == 0
	case PathTargetDirectory:
		return entry.IsDir() || entry.Type() == 0
	default:
		return true
	}
}

func pathSuggestionMatchesKind(info fs.FileInfo, kind PathTargetKind) bool {
	if info == nil {
		return false
	}
	switch kind {
	case PathTargetRegularFile:
		return info.Mode().IsRegular()
	case PathTargetDirectory:
		return info.IsDir()
	default:
		return true
	}
}

func directoryExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func nearestExistingAncestor(path string) (string, bool) {
	cur := filepath.Clean(path)
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		if directoryExists(parent) {
			return parent, true
		}
		cur = parent
	}
}

// allowedPathSuggestionRootsInDir returns the directories whose contents may
// ever be listed or walked for path suggestions. Without a baseDir the
// session working directory (the process cwd) qualifies; with one, that
// baseDir qualifies alongside the user's home directory. A typo must
// not turn unrelated directories (/etc, /Users, ...) into suggestion material
// that would then enter the LLM request surface. Home is listed first so
// home-relative requests keep their natural ~/ form.
func allowedPathSuggestionRootsInDir(baseDir string) []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = ""
	}
	var roots []string
	if home != "" {
		roots = append(roots, filepath.Clean(home))
	}
	if strings.TrimSpace(baseDir) != "" {
		if abs, err := resolveToolPathAbs(baseDir); err == nil {
			roots = append(roots, filepath.Clean(abs))
		}
	} else if wd, err := os.Getwd(); err == nil {
		roots = append(roots, filepath.Clean(wd))
	}
	return roots
}

// pathWithinSuggestionRoots reports whether path is inside one of the allowed
// suggestion roots after resolving symlinks through its nearest existing
// ancestor. An empty root set allows nothing.
func pathWithinSuggestionRoots(path string, roots []string) bool {
	cleaned, ok := canonicalPathForSuggestionBoundary(path)
	if !ok {
		return false
	}
	for _, root := range roots {
		canonicalRoot, ok := canonicalPathForSuggestionBoundary(root)
		if !ok {
			continue
		}
		if cleaned == canonicalRoot {
			return true
		}
		if rel, err := filepath.Rel(canonicalRoot, cleaned); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func canonicalPathForSuggestionBoundary(path string) (string, bool) {
	cleaned, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", false
	}
	existing := cleaned
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", false
		}
		existing = parent
	}
	canonicalExisting, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", false
	}
	suffix, err := filepath.Rel(existing, cleaned)
	if err != nil {
		return "", false
	}
	return filepath.Clean(filepath.Join(canonicalExisting, suffix)), true
}

func pathSuggestionSearchRoot(requested, resolved, baseDir string, roots []string) (string, bool) {
	requestedResolved, _ := resolveToolPath(requested)
	relativeRequest := !filepath.IsAbs(requestedResolved)
	if relativeRequest && strings.TrimSpace(baseDir) != "" {
		root, err := resolveToolPathAbs(baseDir)
		if err == nil && directoryExists(root) {
			return root, true
		}
	}

	// A relative request from a marked working tree may refer to a file that
	// moved to another project directory. Keep unmarked directories local-only
	// so a typo does not trigger an unexpected broad filesystem walk.
	if relativeRequest && directoryLooksLikeProjectRoot(".") {
		root, err := filepath.Abs(".")
		if err == nil {
			return root, true
		}
	}

	// Absolute requests: the nearest marked project ancestor is the working
	// tree the model legitimately targets and a safe walk root; an unmarked
	// ancestor (/etc, /Users, ...) must never be walked for suggestions. An
	// absolute request inside the user's home directory is similarly allowed.
	// The climb stops at the allowed roots: a marker above them (for example a
	// stray go.mod above the home directory) names a root that can never be
	// walked and must not hide the bounded home ancestor.
	if ancestor, ok := nearestExistingAncestor(resolved); ok {
		cur := ancestor
		for pathWithinSuggestionRoots(cur, roots) {
			if directoryLooksLikeProjectRoot(cur) {
				return cur, true
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" && pathWithinSuggestionRoots(resolved, []string{filepath.Clean(home)}) {
			return ancestor, true
		}
	}
	return "", false
}

func directoryLooksLikeProjectRoot(dir string) bool {
	for _, marker := range []string{".git", "go.mod", "package.json", "Cargo.toml", "pyproject.toml"} {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}

func shouldWalkForPathSuggestions(root string) bool {
	cleaned := filepath.Clean(root)
	return cleaned != string(filepath.Separator)
}

func formatSuggestedPathInDir(requested, candidate, baseDir string) string {
	if rel, ok := pathRelativeToBaseDir(candidate, baseDir); ok {
		return filepath.ToSlash(rel)
	}
	if displayPath, ok := toolPathInCurrentDirectory(candidate); ok {
		return displayPath
	}
	if rel, ok := pathRelativeToHome(candidate); ok {
		return rel
	}
	trimmed := strings.TrimSpace(requested)
	if filepath.IsAbs(trimmed) {
		return candidate
	}
	wd, err := os.Getwd()
	if err != nil {
		return candidate
	}
	rel, err := filepath.Rel(wd, candidate)
	if err != nil || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return candidate
	}
	return rel
}

func formatToolPathInDir(path, baseDir, fallback string) string {
	if strings.TrimSpace(baseDir) != "" {
		resolved, err := resolveToolPathInDir(path, baseDir)
		if err == nil {
			if rel, ok := pathRelativeToBaseDir(resolved, baseDir); ok {
				return filepath.ToSlash(rel)
			}
		}
	}
	return formatToolPathInCurrentDirectory(path, fallback)
}

func pathRelativeToBaseDir(path, baseDir string) (string, bool) {
	if strings.TrimSpace(path) == "" || strings.TrimSpace(baseDir) == "" {
		return "", false
	}
	base, err := resolveToolPathAbs(baseDir)
	if err != nil {
		return "", false
	}
	absPath, err := resolveToolPathAbs(path)
	if err != nil {
		return "", false
	}
	for _, pair := range [][2]string{{base, absPath}, cleanSymlinkedPathPair(base, absPath)} {
		rel, ok := relativePathIfWithin(pair[0], pair[1])
		if ok {
			return rel, true
		}
	}
	return "", false
}

// pathRelativeToHome renders candidate as ~/... when it lives under the user's
// home directory, so suggestions for home files stay short and match the form
// the model originally typed instead of a long absolute path.
func pathRelativeToHome(path string) (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	cleanedHome, homeErr := filepath.EvalSymlinks(home)
	if homeErr != nil {
		cleanedHome = home
	}
	cleanedPath, pathErr := filepath.EvalSymlinks(path)
	if pathErr != nil {
		cleanedPath = path
	}
	cleanedHome = filepath.Clean(cleanedHome)
	cleanedPath = filepath.Clean(cleanedPath)
	if cleanedHome == "" || !strings.HasPrefix(cleanedPath, cleanedHome+string(filepath.Separator)) {
		return "", false
	}
	return filepath.Join("~", strings.TrimPrefix(cleanedPath, cleanedHome+string(filepath.Separator))), true
}

func formatToolPathInCurrentDirectory(path, fallback string) string {
	if displayPath, ok := toolPathInCurrentDirectory(path); ok {
		return displayPath
	}
	return fallback
}

func toolPathInCurrentDirectory(path string) (string, bool) {
	resolved, err := resolveToolPath(path)
	if err != nil {
		return "", false
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", false
	}
	for _, pair := range [][2]string{{wd, resolved}, cleanSymlinkedPathPair(wd, resolved)} {
		rel, ok := relativePathIfWithin(pair[0], pair[1])
		if ok {
			return rel, true
		}
	}
	return "", false
}

func cleanSymlinkedPathPair(root, path string) [2]string {
	cleanedRoot, rootErr := filepath.EvalSymlinks(root)
	if rootErr != nil {
		cleanedRoot = root
	}
	cleanedPath, pathErr := filepath.EvalSymlinks(path)
	if pathErr != nil {
		cleanedPath = path
		if parent, parentErr := filepath.EvalSymlinks(filepath.Dir(path)); parentErr == nil {
			cleanedPath = filepath.Join(parent, filepath.Base(path))
		}
	}
	return [2]string{cleanedRoot, cleanedPath}
}

func relativePathIfWithin(root, path string) (string, bool) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

func scorePathSuggestion(target, candidate string) int {
	targetClean := filepath.Clean(target)
	candidateClean := filepath.Clean(candidate)
	targetBase := strings.ToLower(filepath.Base(targetClean))
	candidateBase := strings.ToLower(filepath.Base(candidateClean))
	if targetBase == "." || targetBase == string(filepath.Separator) || candidateBase == "." {
		return -1
	}

	score := 0
	targetStem := strings.TrimSuffix(targetBase, filepath.Ext(targetBase))
	candidateStem := strings.TrimSuffix(candidateBase, filepath.Ext(candidateBase))
	switch {
	case candidateBase == targetBase:
		score += 120
	case candidateStem != "" && candidateStem == targetStem:
		score += 95
	default:
		baseScore := fuzzyNameScore(targetBase, candidateBase)
		stemScore := fuzzyNameScore(targetStem, candidateStem)
		best := max(baseScore, stemScore)
		if best < 55 || !plausiblePathNameTypo(targetStem, candidateStem) {
			return -1
		}
		score += best
	}

	targetExt := strings.ToLower(filepath.Ext(targetBase))
	candidateExt := strings.ToLower(filepath.Ext(candidateBase))
	switch {
	case targetExt != "" && candidateExt == targetExt:
		score += 20
	case targetExt != "" && candidateExt != "":
		score -= 15
	}

	targetParts := pathSuggestionParts(targetClean)
	candidateParts := pathSuggestionParts(candidateClean)
	sharedSuffix := commonSuffixParts(targetParts, candidateParts)
	// When the parent directory chains share no trailing segment, a mere
	// basename similarity is not enough: home-wide walks would otherwise
	// surface unrelated same-stem files (e.g. a distant config.yml for a
	// missing config.yaml). Require an exact basename match in that case.
	if sharedSuffix == 0 && len(targetParts) > 1 && len(candidateParts) > 1 {
		targetParent := targetParts[:len(targetParts)-1]
		candidateParent := candidateParts[:len(candidateParts)-1]
		if commonSuffixParts(targetParent, candidateParent) == 0 && candidateBase != targetBase {
			return -1
		}
	}
	score += sharedSuffix * 15
	score -= absInt(len(candidateParts)-len(targetParts)) * 2
	return score
}

func plausiblePathNameTypo(targetStem, candidateStem string) bool {
	if targetStem == "" || candidateStem == "" {
		return false
	}
	targetLength := len([]rune(targetStem))
	if targetLength < 3 {
		return false
	}
	maxDistance := max(1, targetLength/3)
	return levenshteinDistance(targetStem, candidateStem) <= maxDistance
}

func fuzzyNameScore(a, b string) int {
	if a == "" || b == "" {
		return 0
	}
	if strings.Contains(b, a) || strings.Contains(a, b) {
		shorter := min(len([]rune(a)), len([]rune(b)))
		longer := max(len([]rune(a)), len([]rune(b)))
		return 70 + shorter*20/longer
	}
	dist := levenshteinDistance(a, b)
	longer := max(len([]rune(a)), len([]rune(b)))
	if longer == 0 {
		return 0
	}
	return max(0, 100-(dist*100/longer))
}

func levenshteinDistance(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i, ca := range ra {
		cur[0] = i + 1
		for j, cb := range rb {
			cost := 0
			if ca != cb {
				cost = 1
			}
			cur[j+1] = min(min(cur[j]+1, prev[j+1]+1), prev[j]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

func pathSuggestionParts(path string) []string {
	cleaned := filepath.Clean(path)
	parts := strings.FieldsFunc(cleaned, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	out := parts[:0]
	for _, part := range parts {
		if part != "" && part != "." {
			out = append(out, strings.ToLower(part))
		}
	}
	return out
}

func commonSuffixParts(a, b []string) int {
	count := 0
	for i, j := len(a)-1, len(b)-1; i >= 0 && j >= 0; i, j = i-1, j-1 {
		if a[i] != b[j] {
			break
		}
		count++
	}
	return count
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

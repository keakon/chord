package tui

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/keakon/lipgloss/v2"
	"github.com/mattn/go-runewidth"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/pathutil"
	"github.com/keakon/chord/internal/textclean"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

func (b *Block) toolArgsParsed() (keys []string, vals map[string]string) {
	if b == nil {
		return nil, nil
	}
	if b.toolArgsCacheToolName == b.ToolName && b.toolArgsCacheContent == b.Content {
		return b.toolArgsCacheKeys, b.toolArgsCacheVals
	}
	keys, vals = parseToolArgs(b.Content)
	b.toolArgsCacheToolName = b.ToolName
	b.toolArgsCacheContent = b.Content
	b.toolArgsCacheKeys = append(b.toolArgsCacheKeys[:0], keys...)
	if vals == nil {
		b.toolArgsCacheVals = nil
	} else {
		if b.toolArgsCacheVals == nil {
			b.toolArgsCacheVals = make(map[string]string, len(vals))
		} else {
			for k := range b.toolArgsCacheVals {
				delete(b.toolArgsCacheVals, k)
			}
		}
		maps.Copy(b.toolArgsCacheVals, vals)
		vals = b.toolArgsCacheVals
	}
	b.toolHeaderCacheToolName = ""
	b.toolHeaderCacheContent = ""
	b.toolHeaderCacheHeaderParams = ""
	b.toolHeaderCacheHeaderParamsOK = false
	b.toolHeaderCacheHeaderMain = ""
	b.toolHeaderCacheHeaderGray = ""
	b.toolHeaderCacheHeaderPartsOK = false
	b.toolHeaderCacheCollapsedMain = ""
	b.toolHeaderCacheCollapsedGray = ""
	b.toolHeaderCacheCollapsedOK = false
	b.toolHeaderCacheCollapsedReady = false
	b.toolHeaderCacheParamLines = nil
	b.toolHeaderCacheParamLinesOK = false
	keys = b.toolArgsCacheKeys
	return keys, vals
}

func (b *Block) toolHeaderMeta() (paramSummary, mainPart, grayPart, collapsedMain, collapsedGray string, collapsedOK bool, paramLines []string) {
	if b == nil {
		return "", "", "", "", "", false, nil
	}
	keys, vals := b.toolArgsParsed()
	if b.toolHeaderCacheToolName != b.ToolName || b.toolHeaderCacheContent != b.Content {
		b.toolHeaderCacheToolName = b.ToolName
		b.toolHeaderCacheContent = b.Content
		b.toolHeaderCacheHeaderParams = ""
		b.toolHeaderCacheHeaderParamsOK = false
		b.toolHeaderCacheHeaderMain = ""
		b.toolHeaderCacheHeaderGray = ""
		b.toolHeaderCacheHeaderPartsOK = false
		b.toolHeaderCacheCollapsedMain = ""
		b.toolHeaderCacheCollapsedGray = ""
		b.toolHeaderCacheCollapsedOK = false
		b.toolHeaderCacheCollapsedReady = false
		b.toolHeaderCacheParamLines = nil
		b.toolHeaderCacheParamLinesOK = false
	}
	if !b.toolHeaderCacheHeaderParamsOK {
		b.toolHeaderCacheHeaderParams = b.formatToolHeaderParamsWithParsed(keys, vals)
		b.toolHeaderCacheHeaderParamsOK = true
	}
	if !b.toolHeaderCacheHeaderPartsOK {
		b.toolHeaderCacheHeaderMain, b.toolHeaderCacheHeaderGray = b.formatToolHeaderPartsWithParsed(keys, vals)
		b.toolHeaderCacheHeaderPartsOK = true
	}
	if !b.toolHeaderCacheCollapsedReady {
		b.toolHeaderCacheCollapsedMain, b.toolHeaderCacheCollapsedGray, b.toolHeaderCacheCollapsedOK = formatCollapsedBashHeaderPartsWithParsed(keys, vals)
		if b.ToolName == tools.NameShell {
			if _, diagGray := b.bashDiagnosticHeaderParts(vals); diagGray != "" {
				b.toolHeaderCacheCollapsedGray = diagGray
			}
		}
		b.toolHeaderCacheCollapsedReady = true
	}
	if !b.toolHeaderCacheParamLinesOK {
		paramVals := vals
		switch b.ToolName {
		case tools.NameRead, tools.NameViewImage, tools.NameDelete, tools.NameGrep, tools.NameGlob, tools.NameShell:
			paramVals = cloneToolValsWithDisplayDirs(b, vals)
		}
		b.toolHeaderCacheParamLines = append(b.toolHeaderCacheParamLines[:0], extractToolParamsLinesWithParsed(b.ToolName, keys, paramVals)...)
		b.toolHeaderCacheParamLinesOK = true
	}
	return b.toolHeaderCacheHeaderParams,
		b.toolHeaderCacheHeaderMain,
		b.toolHeaderCacheHeaderGray,
		b.toolHeaderCacheCollapsedMain,
		b.toolHeaderCacheCollapsedGray,
		b.toolHeaderCacheCollapsedOK,
		b.toolHeaderCacheParamLines
}

// parseToolArgs parses the JSON args into an ordered list of key-value pairs.
func parseToolArgs(argsJSON string) (keys []string, vals map[string]string) {
	vals = map[string]string{}
	positions := map[string]int{}
	if argsJSON == "" {
		return
	}
	dec := json.NewDecoder(strings.NewReader(argsJSON))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return
	}
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			break
		}
		k, ok := kTok.(string)
		if !ok {
			break
		}
		var v any
		if err := dec.Decode(&v); err != nil {
			break
		}
		if pos, exists := positions[k]; exists {
			keys[pos] = ""
			delete(positions, k)
			delete(vals, k)
		}
		if s := formatParamValue(v); s != "" {
			positions[k] = len(keys)
			keys = append(keys, k)
			vals[k] = s
		}
	}
	if len(positions) == len(keys) {
		return
	}
	out := keys[:0]
	for _, k := range keys {
		if k != "" {
			out = append(out, k)
		}
	}
	keys = out
	return
}

// tolerantToolArgValue returns a single argument value from tolerantly parsed
// args, so display code can still recover a field when other fields in the
// same JSON fail schema validation.
func tolerantToolArgValue(argsJSON, key string) string {
	_, vals := parseToolArgs(argsJSON)
	return vals[key]
}

func streamedFileToolPath(argsJSON string) string {
	_, vals := parseToolArgs(argsJSON)
	path := strings.TrimSpace(vals["path"])
	if path == "." {
		return ""
	}
	return path
}

// formatParamValue renders an argument value for a tool card. An empty result
// means "do not display this key": values that carry no information for the
// reader (null, false, empty string, empty object/array) are deliberately
// omitted so headers and parameter lines stay readable, even when the args
// failed schema validation. See the argument-validation entry in CHANGELOG.md.
func formatParamValue(v any) string {
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return sanitizeToolDisplayText(val)
	case json.Number:
		return val.String()
	case bool:
		if !val {
			return ""
		}
		return "true"
	default:
		b, _ := jsonx.Marshal(v)
		s := string(b)
		if s == "null" || s == "{}" || s == "[]" {
			return ""
		}
		return s
	}
}

const toolParamValueMaxRunes = 120

func truncateToolParamValue(value string) string {
	cut := len(value)
	for runeCount, byteIndex := 0, 0; byteIndex < len(value); runeCount++ {
		_, size := utf8.DecodeRuneInString(value[byteIndex:])
		if runeCount == toolParamValueMaxRunes-3 {
			cut = byteIndex
		}
		if runeCount == toolParamValueMaxRunes {
			return value[:cut] + "..."
		}
		byteIndex += size
	}
	return value
}

func paramStringList(raw string) []string {
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil
		}
		return []string{raw}
	}
	out := values[:0]
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func nonCurrentDirToolPaths(raw string) []string {
	paths := paramStringList(raw)
	if len(paths) == 0 {
		return nil
	}
	out := paths[:0]
	for _, path := range paths {
		if path != "." {
			out = append(out, path)
		}
	}
	return out
}

func formatStringListParam(values []string) string {
	if len(values) == 0 {
		return ""
	}
	if len(values) == 1 {
		return values[0]
	}
	return strings.Join(values, ",")
}

func mapStringListParam(raw string, mapValue func(string) string) string {
	values := paramStringList(raw)
	if len(values) == 0 {
		return raw
	}
	for i, value := range values {
		values[i] = mapValue(value)
	}
	b, err := jsonx.Marshal(values)
	if err != nil {
		return raw
	}
	return string(b)
}

func displayToolPath(path, workingDir string) string {
	path = sanitizeToolDisplayText(strings.TrimSpace(path))
	if path == "" {
		return ""
	}
	workingDir = strings.TrimSpace(workingDir)
	if workingDir == "" {
		return path
	}
	rel, ok := displayRelPath(path, workingDir)
	if !ok || rel == "." {
		return path
	}
	return rel
}

func displayToolDir(path, workingDir string) string {
	path = sanitizeToolDisplayText(strings.TrimSpace(path))
	if path == "" {
		return ""
	}
	if path == "." {
		return path
	}
	workingDir = strings.TrimSpace(workingDir)
	if workingDir == "" {
		return path
	}
	if rel, ok := displayRelPath(path, workingDir); ok {
		return rel
	}
	return path
}

// displayRelPath returns path relative to workingDir when it names workingDir
// itself (".") or something inside it. A lexical check settles the common case;
// a path that lexically falls outside is re-checked through its symlinks,
// because the model may reach the working dir by another spelling than the
// session's (macOS /tmp is /private/tmp, a checkout behind a linked directory),
// and the tool itself resolves both to the same file.
func displayRelPath(path, workingDir string) (string, bool) {
	absPath, err := tools.ResolveToolPathAbsInDir(path, workingDir)
	if err != nil {
		return "", false
	}
	absWorkingDir, err := filepath.Abs(workingDir)
	if err != nil {
		return "", false
	}
	if rel, ok := pathutil.RelToBase(absPath, absWorkingDir); ok {
		return rel, true
	}
	return symlinkedRelPath(absPath, absWorkingDir)
}

// symlinkedRelPaths memoizes symlinkedRelPath. Resolving symlinks touches the
// filesystem, and cards re-render their paths on the UI loop, so each pair is
// resolved once. The bound keeps a long session from growing the memo without
// limit; dropping it only costs a re-resolution.
var symlinkedRelPaths struct {
	sync.Mutex
	entries map[[2]string]symlinkedRel
}

const symlinkedRelPathsLimit = 1024

type symlinkedRel struct {
	rel string
	ok  bool
}

func symlinkedRelPath(absPath, absWorkingDir string) (string, bool) {
	key := [2]string{absWorkingDir, absPath}
	symlinkedRelPaths.Lock()
	cached, hit := symlinkedRelPaths.entries[key]
	symlinkedRelPaths.Unlock()
	if hit {
		return cached.rel, cached.ok
	}
	var result symlinkedRel
	// The nearest existing ancestor is resolved, so a deleted or not yet
	// created file still resolves through its directory.
	if realPath, ok := pathutil.ResolveSymlinksBestEffort(absPath); ok {
		if realWorkingDir, ok := pathutil.ResolveSymlinksBestEffort(absWorkingDir); ok {
			result.rel, result.ok = pathutil.RelToBase(realPath, realWorkingDir)
		}
	}
	symlinkedRelPaths.Lock()
	if symlinkedRelPaths.entries == nil || len(symlinkedRelPaths.entries) >= symlinkedRelPathsLimit {
		symlinkedRelPaths.entries = make(map[[2]string]symlinkedRel)
	}
	symlinkedRelPaths.entries[key] = result
	symlinkedRelPaths.Unlock()
	return result.rel, result.ok
}

// displayBaseDir is the directory a card's paths are shown relative to: the
// session working dir, or the process one until the session publishes it.
func (b *Block) displayBaseDir() string {
	if dir := strings.TrimSpace(b.displayWorkingDir); dir != "" {
		return dir
	}
	return processWorkingDir()
}

func (b *Block) displayToolPath(path string) string {
	if b == nil {
		return strings.TrimSpace(path)
	}
	return displayToolPath(path, b.displayBaseDir())
}

func (b *Block) displayToolDir(path string) string {
	if b == nil {
		return strings.TrimSpace(path)
	}
	return displayToolDir(path, b.displayBaseDir())
}

func cloneToolValsWithDisplayDirs(b *Block, vals map[string]string) map[string]string {
	if b == nil || len(vals) == 0 {
		return vals
	}
	cloned := make(map[string]string, len(vals))
	maps.Copy(cloned, vals)
	if paths, ok := cloned["paths"]; ok && b.ToolName == tools.NameGrep {
		cloned["paths"] = mapStringListParam(paths, b.displayToolDir)
	}
	if path, ok := cloned["path"]; ok {
		switch b.ToolName {
		case tools.NameGrep, tools.NameGlob:
			cloned["path"] = b.displayToolDir(path)
		case tools.NameRead, tools.NameViewImage, tools.NameWrite, tools.NameEdit, tools.NameApplyPatch, tools.NameDelete:
			cloned["path"] = b.displayToolPath(path)
		}
	}
	if workdir, ok := cloned["workdir"]; ok {
		cloned["workdir"] = b.displayToolDir(workdir)
	}
	return cloned
}

func (b *Block) toolHeaderParamsWithDisplayDirs(vals map[string]string) string {
	return formatToolHeaderParamsWithParsed(b.ToolName, nil, cloneToolValsWithDisplayDirs(b, vals))
}

func formatToolHeaderPartsWithParsed(toolName string, keys []string, vals map[string]string) (mainPart, grayPart string) {
	if len(keys) == 0 {
		return "", ""
	}
	switch toolName {
	case tools.NameShell:
		mainPart, grayPart := bashSummaryParts(vals)
		if mainPart == "" {
			return "", ""
		}
		return mainPart, grayPart
	case tools.NameJobOutput, tools.NameJobKill:
		if id := vals["job_id"]; id != "" {
			return id, ""
		}
		return "", ""
	case tools.NameGrep:
		pattern := vals["pattern"]
		if pattern == "" {
			return "", ""
		}
		var opts []string
		if paths := nonCurrentDirToolPaths(vals["paths"]); len(paths) > 0 {
			opts = append(opts, "paths="+formatStringListParam(paths))
		}
		if includes := paramStringList(vals["includes"]); len(includes) > 0 {
			opts = append(opts, "includes="+formatStringListParam(includes))
		}
		if len(opts) == 0 {
			return pattern, ""
		}
		return pattern, "(" + strings.Join(opts, ", ") + ")"
	case tools.NameGlob:
		patterns := paramStringList(vals["patterns"])
		if len(patterns) == 0 {
			return "", ""
		}
		pattern := formatStringListParam(patterns)
		filePath := vals["path"]
		if filePath != "" && filePath != "." {
			return pattern, "(path=" + filePath + ")"
		}
		return pattern, ""
	case tools.NameWebFetch:
		url := vals["url"]
		if url == "" {
			return "", ""
		}
		var opts []string
		if vals["raw"] == "true" {
			opts = append(opts, "raw")
		}
		if raw := strings.TrimSpace(vals["timeout_ms"]); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms > 0 && ms != tools.WebFetchDefaultTimeoutMs {
				// web_fetch clamps an over-cap deadline instead of rejecting it,
				// so the header must not claim the requested value as effective.
				if ms > tools.WebFetchMaxTimeoutMs {
					opts = append(opts, "timeout="+formatToolMs(ms)+"→"+formatToolMs(tools.WebFetchMaxTimeoutMs))
				} else {
					opts = append(opts, "timeout="+formatToolMs(ms))
				}
			}
		}
		if len(opts) == 0 {
			return url, ""
		}
		return url, "(" + strings.Join(opts, ", ") + ")"
	case tools.NameDelete:
		filePaths := parseDeleteHeaderPaths(vals)
		if len(filePaths) == 0 {
			return "", ""
		}
		gray := deleteReasonHeaderGray(vals)
		if len(filePaths) == 1 {
			return filePaths[0], gray
		}
		return fmt.Sprintf("%d files", len(filePaths)), gray
	case tools.NameSkill:
		name := strings.TrimSpace(vals["name"])
		if name == "" {
			return "", ""
		}
		if label := strings.TrimSpace(skillToolSourceLabel(vals["result"])); label != "" {
			return name, "(from " + label + ")"
		}
		if path := strings.TrimSpace(skillToolDisplayPath(vals["result"])); path != "" {
			return name, "(" + path + ")"
		}
		return name, ""
	case tools.NameReadArtifact:
		subject, opts := readArtifactHeaderParts(vals)
		if subject == "" {
			return "", ""
		}
		if len(opts) == 0 {
			return subject, ""
		}
		return subject, "(" + strings.Join(opts, ", ") + ")"
	default:
		return "", ""
	}
}

// readArtifactHeaderParts returns the artifact a read_artifact call targets
// and its paging options. The artifact id or path is the subject and loses its
// key, the way a job card shows only the job id; every other argument joins
// the option group.
func readArtifactHeaderParts(vals map[string]string) (subject string, opts []string) {
	subject = strings.TrimSpace(vals["artifact_id"])
	if subject == "" {
		subject = strings.TrimSpace(vals["path"])
	}
	if subject == "" {
		subject = strings.TrimSpace(vals["rel_path"])
	}
	for _, key := range []string{"offset", "limit", "byte_offset", "byte_limit", "expected_sha256"} {
		value := vals[key]
		if value == "" || (key == "offset" && (value == "0" || value == "1")) {
			continue
		}
		opts = append(opts, key+"="+value)
	}
	return subject, opts
}

func (b *Block) formatToolHeaderPartsWithParsed(keys []string, vals map[string]string) (mainPart, grayPart string) {
	if b == nil {
		return formatToolHeaderPartsWithParsed("", keys, vals)
	}
	switch b.ToolName {
	case tools.NameDelete:
		mainPart, grayPart := b.deleteDiagnosticHeaderParts(vals)
		if mainPart != "" {
			return mainPart, grayPart
		}
		filePaths := parseDeleteHeaderPaths(vals)
		if len(filePaths) == 0 {
			return "", ""
		}
		gray := deleteReasonHeaderGray(vals)
		if len(filePaths) == 1 {
			return b.displayToolPath(filePaths[0]), gray
		}
		return fmt.Sprintf("%d files", len(filePaths)), gray
	case tools.NameGrep, tools.NameGlob, tools.NameShell, tools.NameWebFetch, tools.NameSkill:
		// Only grep and glob have a tolerated spelling today. The call is
		// narrowed here so the shared case does not read as though every tool
		// recovers aliases; searchHeaderValsWithToleratedAliases keeps its own
		// guard as well, so a future caller cannot recover by accident.
		if b.ToolName == tools.NameGrep || b.ToolName == tools.NameGlob {
			vals = b.searchHeaderValsWithToleratedAliases(vals)
		}
		mainPart, grayPart := formatToolHeaderPartsWithParsed(b.ToolName, keys, cloneToolValsWithDisplayDirs(b, vals))
		if b.ToolName == tools.NameGrep {
			// grepDiagnosticHeaderParts rebuilds the whole option group from the
			// effective arguments plus every ignored or invalid one, so it
			// replaces the generic group instead of merging into it.
			if diagMain, diagGray := b.grepDiagnosticHeaderParts(vals); diagMain != "" || diagGray != "" {
				if mainPart == "" {
					mainPart = diagMain
				}
				grayPart = diagGray
			}
		}
		if b.ToolName == tools.NameShell {
			if _, diagGray := b.bashDiagnosticHeaderParts(vals); diagGray != "" {
				grayPart = diagGray
			}
		}
		if b.ToolName != tools.NameGrep && b.ToolName != tools.NameShell {
			// Tools without a dedicated diagnostic builder fold every ignored
			// or invalid argument into their normal option group here.
			grayPart = mergeHeaderOptions(grayPart, b.diagnosticHeaderOptions())
		}
		if mainPart == "" {
			switch b.ToolName {
			case tools.NameGlob:
				mainPart, grayPart = b.globDiagnosticHeaderParts(vals)
			}
		}
		return mainPart, grayPart
	case tools.NameJobOutput, tools.NameJobKill, tools.NameJobList:
		// The job id is the subject; ignored or invalid arguments fold into
		// the option group so a schema-broken call keeps the same header shape
		// as a valid one.
		mainPart, _ = formatToolHeaderPartsWithParsed(b.ToolName, keys, vals)
		return mainPart, mergeHeaderOptions("", b.diagnosticHeaderOptions())
	default:
		return formatToolHeaderPartsWithParsed(b.ToolName, keys, vals)
	}
}

// searchHeaderValsWithToleratedAliases fills the canonical argument keys of a
// search tool from the tolerated aliases a model may write instead of the
// schema spelling (grep: patterns/path/glob, glob: pattern), so an aliased call
// renders the same header as its canonical spelling. The values come from the
// tool's own decoder — the single source of truth for what an alias means (a
// plural patterns list is the executor's alternation) — because deriving them
// again here would let the header drift from what actually ran.
//
// A key the argument audit already reports as discarded or missing is left
// absent: the diagnostic renderer owns that spelling ("ignored patterns=…",
// "<missing>"), while a consumed alias never produces such a diagnostic. An
// alias never survives beside the canonical key it renames to either: when the
// model wrote both spellings the header shows the canonical value the executor
// used, so the option group cannot name the same scope twice.
func (b *Block) searchHeaderValsWithToleratedAliases(vals map[string]string) map[string]string {
	if b == nil {
		return vals
	}
	name := tools.NormalizeName(b.ToolName)
	if name != tools.NameGrep && name != tools.NameGlob {
		return vals
	}
	// The display document is the one the executor saw (effective args when the
	// runtime rewrote them), so decoding it keeps the header on what ran rather
	// than on what the model first wrote.
	argsJSON := strings.TrimSpace(b.Content)
	if argsJSON == "" {
		argsJSON = strings.TrimSpace(b.RawArgs)
	}
	if argsJSON == "" {
		return vals
	}
	claimed := b.claimedHeaderAliasPaths()
	// Each recovered value also names the alias spelling it replaces: the
	// executor renamed that field, so the header must not show the same scope
	// twice (paths=… beside the raw path=… the diagnostic group would add).
	type headerArgFill struct {
		alias     string
		canonical string
		value     string
	}
	var fills []headerArgFill
	switch name {
	case tools.NameGrep:
		pattern, paths, includes, ok := tools.GrepEffectiveArgs(json.RawMessage(argsJSON))
		if !ok {
			return vals
		}
		if pattern != "" && !claimed["pattern"] && !claimed["patterns"] {
			fills = append(fills, headerArgFill{"patterns", "pattern", sanitizeToolDisplayText(pattern)})
		}
		if len(paths) > 0 && !claimed["paths"] && !claimed["path"] {
			fills = append(fills, headerArgFill{"path", "paths", marshalStringListArg(paths)})
		}
		if len(includes) > 0 && !claimed["includes"] && !claimed["glob"] {
			fills = append(fills, headerArgFill{"glob", "includes", marshalStringListArg(includes)})
		}
	case tools.NameGlob:
		patterns, ok := tools.GlobEffectiveArgs(json.RawMessage(argsJSON))
		if !ok {
			return vals
		}
		if len(patterns) > 0 && !claimed["patterns"] && !claimed["pattern"] {
			fills = append(fills, headerArgFill{"pattern", "patterns", marshalStringListArg(patterns)})
		}
	}
	// The copy is lazy: a canonical call has nothing to recover, so the common
	// path allocates nothing and returns the caller's map untouched. vals may
	// come from a different document than the one decoded here (the decoded
	// doc falls back to RawArgs when Content is empty), so recovery keys off
	// the canonical value, not on the alias being present in vals.
	out := vals
	copied := false
	for _, fill := range fills {
		_, aliasPresent := vals[fill.alias]
		canonicalSet := strings.TrimSpace(vals[fill.canonical]) != ""
		switch {
		case canonicalSet:
			// The value the model wrote under the canonical key keeps its own
			// spelling, but the redundant alias still goes: the executor renamed
			// that field away, so the option group must not name the same scope
			// twice (paths=... beside the raw path=...).
			if !aliasPresent {
				continue
			}
		case fill.value == "":
			// An empty recovered value would read as a missing one, so the
			// alias the model wrote stays.
			continue
		}
		if !copied {
			copied = true
			out = make(map[string]string, len(vals))
			maps.Copy(out, vals)
		}
		if !canonicalSet {
			out[fill.canonical] = fill.value
		}
		delete(out, fill.alias)
	}
	if !copied {
		return vals
	}
	return out
}

// claimedHeaderAliasPaths reports the argument paths the audit already accounts
// for, by canonical name. Such a value must not be recovered from a tolerated
// alias: it either never reached the tool (ignored) or is missing, and both
// spellings belong to the diagnostic renderer.
func (b *Block) claimedHeaderAliasPaths() map[string]bool {
	if b == nil || b.Audit == nil {
		return nil
	}
	claimed := make(map[string]bool, len(b.Audit.IgnoredArgs)+len(b.Audit.InvalidArgs))
	for _, item := range b.Audit.IgnoredArgs {
		if path := canonicalDiagnosticPath(item.Path); path != "" {
			claimed[path] = true
		}
	}
	for _, item := range b.Audit.InvalidArgs {
		if path := canonicalDiagnosticPath(item.Path); path != "" {
			claimed[path] = true
		}
	}
	return claimed
}

// marshalStringListArg renders decoded list arguments the way parseToolArgs
// stores model-written ones (JSON text), so the option group's list formatting
// and the display-directory rewrite treat recovered values like their
// canonical neighbors.
func marshalStringListArg(values []string) string {
	sanitized := make([]string, 0, len(values))
	for _, value := range values {
		if value = sanitizeToolDisplayText(value); value != "" {
			sanitized = append(sanitized, value)
		}
	}
	if len(sanitized) == 0 {
		return ""
	}
	encoded, err := jsonx.Marshal(sanitized)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// toolCallSummaryMainPart returns the primary argument to show next to the tool
// name in directory and spill summaries, or "" when the args carry nothing
// readable. It reuses the header main-part computation without paying for
// toolHeaderMeta's full params/collapsed pass. File-path tools (edit,
// apply_patch, write, read) derive their main part from the header renderers,
// so they fall back to the path here. The result is always sanitized: header
// rendering strips control characters at draw time, but summaries are terminal
// output too and the formatter values (glob patterns, edit hunks) can
// still carry raw escapes.
func (b *Block) toolCallSummaryMainPart() string {
	keys, vals := b.toolArgsParsed()
	mainPart, _ := b.formatToolHeaderPartsWithParsed(keys, vals)
	if mainPart != "" {
		return sanitizeToolDisplayText(mainPart)
	}
	switch b.ToolName {
	case tools.NameEdit:
		if path := strings.TrimSpace(b.diffToolFilePath()); path != "" {
			return sanitizeToolDisplayText(path)
		}
	case tools.NameApplyPatch:
		// The card header of a multi-file patch carries only counts because its
		// body lists the files; a one-line summary has no body, so it keeps the
		// first operation and the count of the rest.
		targets := b.applyPatchTargets()
		if len(targets) == 0 {
			targets = b.unparsedApplyPatchTargets()
		}
		if path := b.applyPatchSummaryPath(targets); path != "" {
			return sanitizeToolDisplayText(path)
		}
	case tools.NameWrite, tools.NameRead, tools.NameViewImage:
		if path := strings.TrimSpace(vals["path"]); path != "" && path != "." {
			return sanitizeToolDisplayText(b.displayToolPath(path))
		}
	}
	return ""
}

func (b *Block) formatToolHeaderParamsWithParsed(keys []string, vals map[string]string) string {
	if b == nil {
		return formatToolHeaderParamsWithParsed("", keys, vals)
	}
	if len(keys) == 0 {
		return ""
	}
	switch b.ToolName {
	case tools.NameRead, tools.NameViewImage:
		path := b.displayToolPath(vals["path"])
		if path == "" {
			return ""
		}
		var opts []string
		if v := vals["offset"]; v != "" && v != "0" && v != "1" {
			opts = append(opts, "offset="+v)
		}
		if v := vals["limit"]; v != "" && v != "0" {
			opts = append(opts, "limit="+v)
		}
		if len(opts) == 0 {
			return path
		}
		return path + " (" + strings.Join(opts, ", ") + ")"
	case tools.NameDelete:
		filePaths := parseDeleteHeaderPaths(vals)
		if len(filePaths) == 0 {
			return ""
		}
		gray := deleteReasonHeaderGray(vals)
		if len(filePaths) == 1 {
			path := b.displayToolPath(filePaths[0])
			if gray != "" {
				return path + " " + gray
			}
			return path
		}
		summary := fmt.Sprintf("%d files", len(filePaths))
		if gray != "" {
			return summary + " " + gray
		}
		return summary
	case tools.NameGrep, tools.NameGlob, tools.NameShell:
		return b.toolHeaderParamsWithDisplayDirs(vals)
	default:
		return formatToolHeaderParamsWithParsed(b.ToolName, b.headerParamSummaryKeys(keys, vals), vals)
	}
}

func deleteReasonHeaderGray(vals map[string]string) string {
	reason := firstDisplayLine(vals["reason"])
	if reason == "" {
		return ""
	}
	return "(" + reason + ")"
}

func formatToolHeaderParamsWithParsed(toolName string, keys []string, vals map[string]string) string {
	if len(keys) == 0 {
		return ""
	}
	switch toolName {
	case tools.NameRead, tools.NameViewImage:
		path := vals["path"]
		if path == "" {
			return ""
		}
		var opts []string
		if v := vals["offset"]; v != "" && v != "0" && v != "1" {
			opts = append(opts, "offset="+v)
		}
		if v := vals["limit"]; v != "" && v != "0" {
			opts = append(opts, "limit="+v)
		}
		if len(opts) == 0 {
			return path
		}
		return path + " (" + strings.Join(opts, ", ") + ")"
	case tools.NameDelete:
		filePaths := parseDeleteHeaderPaths(vals)
		if len(filePaths) == 0 {
			return ""
		}
		gray := deleteReasonHeaderGray(vals)
		if len(filePaths) == 1 {
			if gray != "" {
				return filePaths[0] + " " + gray
			}
			return filePaths[0]
		}
		summary := fmt.Sprintf("%d files", len(filePaths))
		if gray != "" {
			return summary + " " + gray
		}
		return summary
	case tools.NameGrep:
		pattern := vals["pattern"]
		if pattern == "" {
			return ""
		}
		var opts []string
		if paths := nonCurrentDirToolPaths(vals["paths"]); len(paths) > 0 {
			opts = append(opts, "paths="+formatStringListParam(paths))
		}
		if includes := paramStringList(vals["includes"]); len(includes) > 0 {
			opts = append(opts, "includes="+formatStringListParam(includes))
		}
		if len(opts) == 0 {
			return pattern
		}
		return pattern + " (" + strings.Join(opts, ", ") + ")"
	case tools.NameGlob:
		patterns := paramStringList(vals["patterns"])
		if len(patterns) == 0 {
			return ""
		}
		pattern := formatStringListParam(patterns)
		filePath := vals["path"]
		if filePath != "" && filePath != "." {
			return pattern + " (path=" + filePath + ")"
		}
		return pattern
	case tools.NameShell:
		cmd := firstDisplayLine(vals["command"])
		if cmd == "" {
			return ""
		}
		if runewidth.StringWidth(cmd) > 55 {
			cmd = runewidth.Truncate(cmd, 55, "…")
		}
		gray := strings.TrimPrefix(strings.TrimSuffix(bashHeaderGrayPart(vals), ")"), "(")
		if gray == "" {
			return cmd
		}
		return cmd + " (" + gray + ")"
	case tools.NameJobOutput, tools.NameJobKill:
		if id := vals["job_id"]; id != "" {
			return id
		}
		return ""
	case tools.NameSkill:
		name := strings.TrimSpace(vals["name"])
		if name == "" {
			return ""
		}
		return name
	case tools.NameReadArtifact:
		subject, opts := readArtifactHeaderParts(vals)
		if subject == "" {
			return ""
		}
		if len(opts) == 0 {
			return subject
		}
		return subject + " (" + strings.Join(opts, ", ") + ")"
	default:
		// Tools without an entry here - including MCP tools, whose names the
		// TUI never sees ahead of time - are shaped by genericToolHeaderParts
		// instead: a subject, an option group, and the rest in the body. The
		// flat "k=v · k=v" summary this used to build for them put whole
		// argument values, newlines and all, on the header line.
		return ""
	}
}

func genericToolParamSummary(keys []string, vals map[string]string) string {
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		if value := strings.TrimSpace(vals[key]); value != "" {
			displayKey := truncateToolParamValue(sanitizeToolDisplayText(strings.TrimSpace(key)))
			parts = append(parts, displayKey+"="+genericToolParamValue(value))
		}
	}
	return strings.Join(parts, " · ")
}

// genericToolHeaderOptionMaxRunes bounds what may join the header's option
// group. The subject itself is exempt: a card with no subject reads worse than
// one whose subject the header truncates.
const genericToolHeaderOptionMaxRunes = 48

// genericToolHeaderParts gives a tool with no dedicated header entry the same
// shape as the ones that have one: the first header-sized scalar becomes the
// subject, the remaining header-sized scalars become the "(k=v, …)" option
// group, and long or structured values are left for the body. When no
// conventional subject key matches at all, the first body-bound argument
// still leads the header with its opening line — the way a shell card shows
// the first line of a multi-line command — while its key stays in bodyKeys so
// the expanded card shows the value in full. New tools (and MCP tools, whose
// names the TUI never sees ahead of time) therefore get a readable card
// without a per-tool table entry.
func genericToolHeaderParts(keys []string, vals map[string]string) (mainPart, grayPart string, bodyKeys []string) {
	subjectKey := ""
	for _, k := range keys {
		if genericToolSubjectKeys[k] && isGenericToolHeaderScalar(strings.TrimSpace(vals[k])) && strings.TrimSpace(vals[k]) != "" {
			subjectKey = k
			break
		}
	}
	var opts []string
	for _, k := range keys {
		value := strings.TrimSpace(vals[k])
		if value == "" {
			continue
		}
		if !isGenericToolHeaderScalar(value) {
			bodyKeys = append(bodyKeys, k)
			continue
		}
		if k == subjectKey {
			// The subject drops its key and takes any length: the header
			// truncates it if it does not fit, and a card with no subject
			// reads worse than one with a shortened one.
			mainPart = sanitizeToolDisplayText(value)
			continue
		}
		if utf8.RuneCountInString(value) > genericToolHeaderOptionMaxRunes {
			bodyKeys = append(bodyKeys, k)
			continue
		}
		opts = append(opts, sanitizeToolDisplayText(k)+"="+sanitizeToolDisplayText(value))
	}
	if subjectKey == "" && mainPart == "" {
		// A card whose header carries only the tool name says nothing about
		// what the call did, so the first content-sized argument previews
		// itself: its opening line leads the header (a JSON value previews
		// whole, since the parser keeps it on one line), and the header
		// truncates whatever does not fit. The key keeps its body section,
		// so nothing the model sent is hidden from an expanded card.
		for _, k := range bodyKeys {
			preview := firstDisplayLine(strings.TrimSpace(vals[k]))
			if preview == "" {
				continue
			}
			mainPart = preview
			break
		}
	}
	if len(opts) > 0 {
		grayPart = "(" + strings.Join(opts, ", ") + ")"
	}
	return mainPart, grayPart, bodyKeys
}

// genericToolSubjectKeys are the conventional names for "the thing this call
// acts on". Only these lose their key on the header line: for an unknown tool
// a bare value under any other name is ambiguous, so it keeps its "k=v" label
// in the option group.
var genericToolSubjectKeys = map[string]bool{
	"path": true, "paths": true, "file": true, "file_path": true, "filename": true,
	"url": true, "uri": true, "name": true, "id": true, "key": true, "ref": true,
	"command": true, "cmd": true, "query": true, "pattern": true, "target": true,
	"title": true, "repo": true, "message": true, "text": true, "prompt": true,
	// summary is the conventional name for a one-line description of what a
	// call did, so a tool carrying one leads its header with it instead of
	// burying the text in the option group.
	"summary": true,
}

// isGenericToolHeaderScalar reports whether a value can sit on a header line at
// all: one line, and not a JSON array or object. "[Image #1]" is a string, not
// a list, so the check parses rather than sniffing the first byte.
func isGenericToolHeaderScalar(value string) bool {
	if strings.ContainsAny(value, "\n\r") {
		return false
	}
	_, isList := genericToolArgList(value)
	return !isList
}

// genericToolArgList reports whether a raw argument value is a JSON array or
// object, and returns its items rendered for display.
func genericToolArgList(value string) ([]string, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || (trimmed[0] != '[' && trimmed[0] != '{') {
		return nil, false
	}
	var parsed any
	if json.Unmarshal([]byte(trimmed), &parsed) != nil {
		return nil, false
	}
	switch parsed.(type) {
	case []any, map[string]any:
		return paramStringList(trimmed), true
	}
	return nil, false
}

// toolArgSectionLabel turns an argument key into the section header the body
// uses ("state_files" -> "State files"), matching the labels the dedicated
// cards write by hand.
func toolArgSectionLabel(key string) string {
	label := strings.TrimSpace(strings.ReplaceAll(key, "_", " "))
	if label == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(label)
	return string(unicode.ToUpper(r)) + label[size:]
}

func genericToolParamValue(value string) string {
	var parsed any
	if json.Unmarshal([]byte(value), &parsed) == nil {
		switch v := parsed.(type) {
		case string:
			// Header lines are single-line: fold a multi-line value to its
			// first line rather than letting the newline break the layout.
			return truncateToolParamValue(firstDisplayLine(sanitizeToolDisplayText(v)))
		case []any:
			return fmt.Sprintf("[%d items]", len(v))
		case map[string]any:
			return fmt.Sprintf("{%d fields}", len(v))
		}
	}
	return truncateToolParamValue(firstDisplayLine(sanitizeToolDisplayText(value)))
}

func formatToolHeaderParams(toolName, argsJSON string) string {
	keys, vals := parseToolArgs(argsJSON)
	return formatToolHeaderParamsWithParsed(toolName, keys, vals)
}

func extractToolParamsWithParsed(keys []string, vals map[string]string, maxWidth int) string {
	if len(keys) == 0 {
		return ""
	}
	if len(keys) == 1 {
		v := sanitizeToolDisplayText(vals[keys[0]])
		if maxWidth > 10 && runewidth.StringWidth(v) > maxWidth {
			v = runewidth.Truncate(v, maxWidth, "…")
		}
		return currentStyles.ParamValStyle.Render(v)
	}
	const sep = "  "
	const minValWidth = 20
	type entry struct{ key, val, prefix string }
	entries := make([]entry, len(keys))
	fixedWidth := 0
	for i, k := range keys {
		prefix := k + ": "
		entries[i] = entry{k, sanitizeToolDisplayText(vals[k]), prefix}
		fixedWidth += runewidth.StringWidth(prefix)
	}
	fixedWidth += runewidth.StringWidth(sep) * (len(keys) - 1)
	availForVals := max(maxWidth-fixedWidth, minValWidth*len(keys))
	perVal := max(availForVals/len(keys), minValWidth)
	type plainPart struct{ prefix, val string }
	plainParts := make([]plainPart, len(entries))
	for i, e := range entries {
		v := e.val
		if runewidth.StringWidth(v) > perVal {
			v = runewidth.Truncate(v, perVal, "…")
		}
		plainParts[i] = plainPart{e.prefix, v}
	}
	totalWidth := 0
	for i, p := range plainParts {
		if i > 0 {
			totalWidth += runewidth.StringWidth(sep)
		}
		totalWidth += runewidth.StringWidth(p.prefix) + runewidth.StringWidth(p.val)
	}
	if maxWidth > 10 && totalWidth > maxWidth {
		overage := totalWidth - maxWidth
		last := &plainParts[len(plainParts)-1]
		vw := runewidth.StringWidth(last.val)
		if vw > overage+1 {
			last.val = runewidth.Truncate(last.val, vw-overage, "…")
		} else {
			last.val = "…"
		}
	}
	var parts []string
	for _, p := range plainParts {
		parts = append(parts, currentStyles.ParamKeyStyle.Render(p.prefix)+currentStyles.ParamValStyle.Render(p.val))
	}
	return strings.Join(parts, sep)
}

func extractToolParams(argsJSON string, maxWidth int) string {
	keys, vals := parseToolArgs(argsJSON)
	return extractToolParamsWithParsed(keys, vals, maxWidth)
}

func extractToolParamsLinesWithParsed(toolName string, keys []string, vals map[string]string) []string {
	if toolName == tools.NameSkill {
		return nil
	}
	var lines []string
	for _, k := range keys {
		if toolName == tools.NameShell && k == "command" {
			cmd := vals[k]
			first := firstDisplayLine(cmd)
			if len(keys) == 1 {
				if first != "" {
					lines = append(lines, first)
				}
			} else if first != "" {
				lines = append(lines, fmt.Sprintf("%s: %s", k, first))
			}
			for _, extra := range continuationDisplayLines(cmd) {
				lines = append(lines, "  "+extra)
			}
			continue
		}
		if len(keys) == 1 {
			lines = append(lines, vals[k])
		} else {
			lines = append(lines, fmt.Sprintf("%s: %s", k, vals[k]))
		}
	}
	return lines
}

// appendTodoCallItemLines appends wrapped, styled lines for one todo row (status icon, id, body).
func appendTodoCallItemLines(result *[]string, item todoCallArgItem, contentWidth int) {
	const indent = "    "
	marker, iconSt := todoCallStatusMarker(item.Status)
	idDisp := strings.TrimSpace(sanitizeToolDisplayText(item.ID))
	if idDisp != "" && !strings.HasSuffix(idDisp, ".") {
		idDisp += "."
	}
	content := strings.TrimSpace(sanitizeToolDisplayText(item.Content))
	content = textclean.NormalizeNewlines(content)
	content = strings.ReplaceAll(content, "\n", " ")
	content = strings.TrimSpace(content)
	prefixCols := runewidth.StringWidth(indent) + runewidth.StringWidth(marker) + 1
	if idDisp != "" {
		prefixCols += runewidth.StringWidth(idDisp) + 1
	}
	wrapW := max(contentWidth-prefixCols, 8)
	wrapped := terminaltext.Wrap(content, wrapW)
	if len(wrapped) == 0 {
		wrapped = []string{""}
	}
	bodyStyle := currentStyles.ParamValStyle
	switch item.Status {
	case "in_progress":
		bodyStyle = currentStyles.ParamValStyle.Bold(true)
	case "cancelled":
		bodyStyle = currentStyles.DimStyle.Strikethrough(true)
	case "completed":
		bodyStyle = currentStyles.DiffAddStyle
	}
	idSeg := ""
	if idDisp != "" {
		idSeg = currentStyles.ParamKeyStyle.Render(idDisp) + " "
	}
	firstLine := indent + iconSt.Render(marker) + " " + idSeg
	firstBody := bodyStyle.Render(wrapped[0])
	firstLine += firstBody
	*result = append(*result, firstLine)
	pad := strings.Repeat(" ", prefixCols-runewidth.StringWidth(indent))
	for _, wline := range wrapped[1:] {
		*result = append(*result, indent+pad+bodyStyle.Render(wline))
	}
	if af := strings.TrimSpace(sanitizeToolDisplayText(item.ActiveForm)); af != "" && item.Status == "in_progress" {
		af = strings.ReplaceAll(strings.ReplaceAll(af, "\r\n", " "), "\n", " ")
		afPad := strings.Repeat(" ", prefixCols-runewidth.StringWidth(indent))
		for _, wl := range terminaltext.Wrap(af, wrapW) {
			*result = append(*result, indent+afPad+currentStyles.ToolFieldConnectorStyle.Render(toolFieldConnector)+currentStyles.DimStyle.Render(wl))
		}
	}
}

type todoCallArgItem struct {
	ID         string `json:"id"`
	Content    string `json:"content"`
	Status     string `json:"status"`
	ActiveForm string `json:"active_form,omitempty"`
}

func todoCallStatusMarker(status string) (marker string, st lipgloss.Style) {
	switch status {
	case "completed":
		return "✓", lipgloss.NewStyle().Foreground(lipgloss.Color(currentStyles.Palette.InfoPanelSuccessFg))
	case "in_progress":
		return "▶", lipgloss.NewStyle().Foreground(lipgloss.Color(currentStyles.Palette.InfoPanelWarningFg))
	case "cancelled":
		return "✗", currentStyles.DimStyle
	default:
		return "○", lipgloss.NewStyle().Foreground(lipgloss.Color(currentStyles.Palette.InfoPanelPendingFg))
	}
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

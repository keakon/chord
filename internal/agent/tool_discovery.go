package agent

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/toolname"
	"github.com/keakon/chord/internal/tools"
)

func hasDeferredTools(registry *tools.Registry) bool {
	if registry == nil {
		return false
	}
	return slices.ContainsFunc(registry.ToolsSnapshot(), tools.IsDeferredTool)
}

func (a *MainAgent) HasDeferredTools() bool { return a != nil && hasDeferredTools(a.tools) }
func (s *SubAgent) HasDeferredTools() bool  { return s != nil && hasDeferredTools(s.tools) }

// Filter only deferred candidates so availability checks cannot recurse through
// tool_search. Use the same permission and availability rules as declarations.
func hasDiscoverableTools(registry *tools.Registry, rules permission.Ruleset) bool {
	if registry == nil {
		return false
	}
	var candidates []tools.Tool
	for _, tool := range registry.ToolsSnapshot() {
		if tools.IsDeferredTool(tool) {
			candidates = append(candidates, tool)
		}
	}
	return len(filterLLMToolVisibility(candidates, rules, func(string) bool { return false }, toolPermissionContext{})) > 0
}

func (a *MainAgent) HasDiscoverableTools() bool {
	return a != nil && hasDiscoverableTools(a.tools, a.effectiveRuleset())
}
func (s *SubAgent) HasDiscoverableTools() bool {
	return s != nil && hasDiscoverableTools(s.tools, s.currentRuleset())
}

func toolSurfaceTokens(visible []tools.Tool) int {
	return llm.EstimateRequestInputTokens("", nil, llmToolDefinitionsFromVisibleTools(visible))
}

// projectDiscoveredTools keeps eager definitions and all successfully loaded
// definitions still present in this agent's canonical history. Context pressure
// is handled by compaction, never by evicting schemas from the request prefix.
func projectDiscoveredTools(visible []tools.Tool, names []string) []tools.Tool {
	byName := make(map[string]tools.Tool)
	out := make([]tools.Tool, 0, len(visible))
	for _, tool := range visible {
		if tools.IsDeferredTool(tool) {
			byName[tool.Name()] = tool
		} else {
			out = append(out, tool)
		}
	}
	for _, name := range names {
		if tool, ok := byName[name]; ok {
			delete(byName, name)
			out = append(out, tool)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

var discoveryQueryFramingTerms = map[string]struct{}{
	"about": {},
	"find":  {},
	"me":    {},
	"show":  {},
	"the":   {},
}

var discoveryConceptAliases = map[string]string{
	"message":  "chat",
	"messages": "chat",
	"issues":   "issue",
	"problem":  "issue",
	"problems": "issue",
}

type discoveryVocabularyTerm struct {
	runes   []rune
	concept string
}

var discoveryCJKVocabulary = []discoveryVocabularyTerm{
	{runes: []rune("查找")},
	{runes: []rune("超时"), concept: "timeout"},
	{runes: []rune("问题"), concept: "issue"},
}

const (
	discoveryScriptNone = iota
	discoveryScriptHan
	discoveryScriptOther
)

// discoveryTokens NFC-normalizes text before case folding, normalizes again
// afterwards, then splits it on delimiters and at Han/other script boundaries.
// The leading normalization keeps canonically equivalent sequences (İ and
// I\u0307) identical before folding, which can denormalize them. Mixed runs
// such as "获取JSON数据" keep the English term searchable, unknown Han phrases
// stay whole for exact-term matching, and combining marks stay on their rune.
func discoveryTokens(text string) []string {
	text = norm.NFC.String(text)
	text = norm.NFC.String(strings.ToLower(text))
	var tokens []string
	var token []rune
	script := discoveryScriptNone
	flush := func() {
		if len(token) == 0 {
			return
		}
		tokens = append(tokens, string(token))
		token = token[:0]
		script = discoveryScriptNone
	}
	for _, r := range text {
		if unicode.Is(unicode.M, r) {
			if len(token) > 0 {
				token = append(token, r)
			}
			continue
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		next := discoveryScriptOther
		if unicode.Is(unicode.Han, r) {
			next = discoveryScriptHan
		}
		if len(token) > 0 && script != next {
			flush()
		}
		token = append(token, r)
		script = next
	}
	flush()
	return tokens
}

// discoveryCamelSplit inserts token separators at lower→upper and
// letter↔digit boundaries. Registered MCP ids are lowercased, so the original
// remote name is the only discovery input that still carries them.
func discoveryCamelSplit(name string) string {
	var b strings.Builder
	b.Grow(len(name) + 4)
	var prev rune
	for i, r := range name {
		if i > 0 && !unicode.Is(unicode.M, r) {
			switch {
			case unicode.IsLower(prev) && unicode.IsUpper(r):
				b.WriteByte(' ')
			case unicode.IsLetter(prev) && unicode.IsDigit(r), unicode.IsDigit(prev) && unicode.IsLetter(r):
				b.WriteByte(' ')
			}
		}
		b.WriteRune(r)
		if !unicode.Is(unicode.M, r) {
			prev = r
		}
	}
	return b.String()
}

func expandDiscoveryToken(token string) []string {
	runes := []rune(token)
	var expanded []string
	var unknown []rune
	flush := func() {
		if len(unknown) == 0 {
			return
		}
		expanded = append(expanded, string(unknown))
		unknown = unknown[:0]
	}
	for i := 0; i < len(runes); {
		matched := false
		for _, entry := range discoveryCJKVocabulary {
			if i+len(entry.runes) > len(runes) || !slices.Equal(runes[i:i+len(entry.runes)], entry.runes) {
				continue
			}
			flush()
			if entry.concept != "" {
				expanded = append(expanded, entry.concept)
			}
			i += len(entry.runes)
			matched = true
			break
		}
		if matched {
			continue
		}
		unknown = append(unknown, runes[i])
		i++
	}
	flush()
	return expanded
}

// discoveryTerms NFC-normalizes, lowercases, and tokenizes text, drops query
// framing for queries, and dedupes normalized concepts. Unknown CJK runs
// stay intact so they only match the same complete term. Candidate indexing
// keeps phrase components so single-word queries still match a normalized
// multi-word phrase.
func discoveryTerms(text string, query bool) []string {
	var raw []string
	for _, token := range discoveryTokens(text) {
		raw = append(raw, expandDiscoveryToken(token)...)
	}
	terms := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	add := func(term string) {
		if term == "" {
			return
		}
		if _, ok := seen[term]; ok {
			return
		}
		seen[term] = struct{}{}
		terms = append(terms, term)
	}
	for i := 0; i < len(raw); i++ {
		term := raw[i]
		if query {
			if _, ok := discoveryQueryFramingTerms[term]; ok {
				continue
			}
		}
		if term == "pull" && i+1 < len(raw) && raw[i+1] == "request" {
			add("pr")
			if !query {
				add("pull")
				add("request")
			}
			i++
			continue
		}
		if alias, ok := discoveryConceptAliases[term]; ok {
			term = alias
		}
		add(term)
	}
	return terms
}

func discoveryTermSet(text string) map[string]struct{} {
	terms := discoveryTerms(text, false)
	set := make(map[string]struct{}, len(terms))
	for _, term := range terms {
		set[term] = struct{}{}
	}
	return set
}

// discoveryRemoteNamer exposes a tool's original remote name for lexical
// discovery only. The registered id remains the sole callable name.
type discoveryRemoteNamer interface {
	DiscoveryRemoteName() string
}

func discoveryNameTerms(tool tools.Tool) map[string]struct{} {
	name := strings.TrimPrefix(strings.ToLower(tool.Name()), toolname.MCPToolPrefix)
	terms := discoveryTermSet(name)
	if remote, ok := tool.(discoveryRemoteNamer); ok {
		for term := range discoveryTermSet(discoveryCamelSplit(remote.DiscoveryRemoteName())) {
			terms[term] = struct{}{}
		}
	}
	return terms
}

func (a *MainAgent) SearchTools(ctx context.Context, query string, names []string) (message.ToolDiscoveryResult, error) {
	return searchDeferredTools(ctx, a.tools, a.mainVisibleCatalogTools(), a.effectiveRuleset(), query, names)
}

func (s *SubAgent) SearchTools(ctx context.Context, query string, names []string) (message.ToolDiscoveryResult, error) {
	client, modelName := s.llmSnapshot()
	return searchDeferredTools(ctx, s.tools, s.visibleCatalogToolsForModel(modelName, client), s.currentRuleset(), query, names)
}

func searchDeferredTools(ctx context.Context, registry *tools.Registry, visible []tools.Tool, ruleset permission.Ruleset, query string, names []string) (message.ToolDiscoveryResult, error) {
	result := message.ToolDiscoveryResult{Tools: []message.ToolDiscoveryEntry{}}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if registry == nil {
		return result, fmt.Errorf("tool catalog is unavailable")
	}
	available := make(map[string]tools.Tool)
	for _, tool := range visible {
		if tools.IsDeferredTool(tool) {
			available[tool.Name()] = tool
		}
	}
	if len(names) == 0 {
		type match struct {
			name  string
			score int
		}
		concepts := discoveryTerms(query, true)
		var matches []match
		for name, tool := range available {
			nameTerms := discoveryNameTerms(tool)
			descriptionTerms := discoveryTermSet(tool.Description())
			score := 0
			for _, concept := range concepts {
				if _, ok := nameTerms[concept]; ok {
					score += 3
				}
				if _, ok := descriptionTerms[concept]; ok {
					score++
				}
			}
			if score > 0 {
				matches = append(matches, match{name, score})
			}
		}
		sort.Slice(matches, func(i, j int) bool {
			if matches[i].score != matches[j].score {
				return matches[i].score > matches[j].score
			}
			return matches[i].name < matches[j].name
		})
		for _, m := range matches[:min(len(matches), tools.DiscoveryMaxResults)] {
			names = append(names, m.name)
		}
		if len(names) == 0 {
			result.Tools = append(result.Tools, message.ToolDiscoveryEntry{Status: tools.DiscoveryNotFound})
			return result, nil
		}
	}
	remaining := tools.DiscoveryMaxResultTokens
	remainingBytes := tools.DiscoveryMaxResultBytes
	seen := make(map[string]bool)
	for _, name := range names {
		name = tools.NormalizeName(name)
		if seen[name] {
			continue
		}
		seen[name] = true
		entry := message.ToolDiscoveryEntry{Name: name, Status: tools.DiscoveryNotFound}
		tool, exists := registry.Get(name)
		switch {
		case ruleset.IsDisabled(name):
			entry.Status = tools.DiscoveryDenied
		case !exists || !tools.IsDeferredTool(tool):
		case available[name] == nil:
			entry.Status = tools.DiscoveryUnavailable
			if status, ok := tool.(interface{ DiscoveryStatus() string }); ok {
				entry.Status = status.DiscoveryStatus()
			}
			if entry.Status == message.ToolDiscoveryLoaded {
				entry.Status = tools.DiscoveryDenied
			}
		default:
			cost := toolSurfaceTokens([]tools.Tool{tool})
			def := llmToolDefinitionsFromVisibleTools([]tools.Tool{tool})[0]
			raw, err := jsonx.Marshal(def)
			if err != nil {
				entry.Status = tools.DiscoveryUnavailable
				break
			}
			if cost > remaining || len(raw) > remainingBytes {
				entry.Status = tools.DiscoveryBudgetExceeded
			} else {
				remaining -= cost
				remainingBytes -= len(raw)
				entry.Status, entry.Definition = message.ToolDiscoveryLoaded, &def
			}
		}
		result.Tools = append(result.Tools, entry)
	}
	return result, ctx.Err()
}

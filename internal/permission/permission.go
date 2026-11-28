// Package permission implements a rule-based permission system for tool access control.
//
// Permissions are defined as an ordered list of rules. Each rule maps a (tool pattern, argument pattern)
// pair to an action (allow, ask, deny). Rules are evaluated in reverse order (last match wins),
// allowing later declarations to override earlier ones.
package permission

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/keakon/chord/internal/toolname"

	"gopkg.in/yaml.v3"
)

// Action determines how a tool invocation is handled.
type Action string

const (
	ActionAllow Action = "allow" // auto-execute without confirmation
	ActionAsk   Action = "ask"   // requires user confirmation before execution
	ActionDeny  Action = "deny"  // tool is unavailable (not injected to LLM)
)

// Rule is a single permission entry: (tool pattern, argument pattern) → action.
type Rule struct {
	Permission string // tool name pattern (e.g., "Shell", "Skill", "*")
	Pattern    string // sub-command/argument pattern (e.g., "rm *", "go-expert", "*")
	Action     Action
	// MatchedTool is set on confirmation copies when one rule can govern
	// several capabilities and the picker needs the one actually evaluated.
	MatchedTool string `json:"-" yaml:"-"`
	// Set only on execution copies; never part of permission configuration.
	relaxScopedDeny bool
}

// Ruleset is an ordered list of permission rules.
type Ruleset []Rule

// RulePatterns projects rules onto their argument patterns for protocol
// surfaces (headless events, hooks) that expose matched rules as plain
// strings.
func RulePatterns(rules []Rule) []string {
	if len(rules) == 0 {
		return nil
	}
	patterns := make([]string, 0, len(rules))
	for _, rule := range rules {
		patterns = append(patterns, rule.Pattern)
	}
	return patterns
}

// ParsePermission parses a YAML permission node preserving key order.
// yaml.Node.Content for MappingNode is [key1, val1, key2, val2, ...] in document order.
//
// Supported formats:
//   - Scalar: "deny"         → [{Permission: "*", Pattern: "*", Action: deny}]
//   - Mapping with scalar:   "Read: allow" → {Permission: "Read", Pattern: "*", Action: allow}
//   - Mapping with sub-map:  "Shell: { rm *: deny }" → {Permission: "Shell", Pattern: "rm *", Action: deny}
func ParsePermission(node *yaml.Node) Ruleset {
	if node == nil {
		return nil
	}

	// Scalar: "deny" → [{Permission: "*", Pattern: "*", Action: deny}]
	if node.Kind == yaml.ScalarNode {
		return Ruleset{{Permission: "*", Pattern: "*", Action: Action(node.Value)}}
	}

	if node.Kind != yaml.MappingNode {
		return nil
	}

	var rules Ruleset
	for i := 0; i < len(node.Content); i += 2 {
		toolName := toolname.Normalize(node.Content[i].Value)
		valNode := node.Content[i+1]

		switch valNode.Kind {
		case yaml.ScalarNode:
			// "Read: allow" → {Permission: "Read", Pattern: "*", Action: allow}
			rules = append(rules, Rule{
				Permission: toolName,
				Pattern:    "*",
				Action:     Action(valNode.Value),
			})
		case yaml.MappingNode:
			// Shell: { "rm *": deny, "git *": allow }
			for j := 0; j < len(valNode.Content); j += 2 {
				rules = append(rules, Rule{
					Permission: toolName,
					Pattern:    valNode.Content[j].Value,
					Action:     Action(valNode.Content[j+1].Value),
				})
			}
		}
	}
	return rules
}

// Evaluate resolves the action for a tool call by scanning rules in reverse order.
// Both permission (tool name) and pattern (argument) support glob wildcards (* and ?).
// Returns ActionDeny if no rule matches.
func (rs Ruleset) Evaluate(permission, pattern string) Action {
	return rs.evaluateWithEditPatchFallback(permission, pattern)
}

// getEditPatchCounterpart returns the counterpart tool name for edit/patch,
// or empty string if the tool is not edit/patch.
func getEditPatchCounterpart(toolName string) string {
	switch toolName {
	case toolname.Edit:
		return toolname.ApplyPatch
	case toolname.ApplyPatch:
		return toolname.Edit
	default:
		return ""
	}
}

// evaluateWithEditPatchFallback checks the requested permission and falls back to
// its edit/patch counterpart. An explicit same-tool rule wins; otherwise the
// counterpart's edit-family rule is inherited before wildcard rules are used.
func (rs Ruleset) evaluateWithEditPatchFallback(permission, pattern string) Action {
	normPerm := toolname.Normalize(permission)
	counterpart := getEditPatchCounterpart(normPerm)

	if counterpart != "" {
		if match, ok := rs.lastSpecificEditApplyPatchToolMatch(normPerm, counterpart, pattern); ok {
			return rs.executionRule(normPerm, match).Action
		}
	}

	if match := rs.LastEvaluatedMatch(permission, pattern); match.Found {
		return match.Rule.Action
	}

	return ActionDeny
}

// IsDisabled returns true if the tool is completely unavailable (deny with wildcard pattern).
// Used to exclude tools from the LLM's tool list entirely.
// Scans in reverse to find the last rule matching the tool name.
func (rs Ruleset) IsDisabled(toolName string) bool {
	toolName = toolname.Normalize(toolName)
	counterpart := getEditPatchCounterpart(toolName)

	if counterpart != "" {
		if match, ok := rs.lastSpecificEditApplyPatchToolRule(toolName, counterpart); ok {
			return match.Pattern == "*" && match.Action == ActionDeny
		}
	}

	for _, r := range slices.Backward(rs) {

		if globMatch(toolName, toolname.Normalize(r.Permission)) {
			return r.Pattern == "*" && r.Action == ActionDeny
		}
	}
	return false
}

// DeniesAllWithPrefix reports whether the effective rules prove that every
// tool name under prefix is disabled. A later narrower allow/ask prevents that
// conclusion, which keeps undiscovered lazy tool namespaces reachable.
// Excluded prefixes represent nested namespaces owned by a more specific
// integration and are ignored when deciding whether this prefix has any
// reachable names of its own.
func (rs Ruleset) DeniesAllWithPrefix(prefix string, excludedPrefixes ...string) bool {
	prefix = toolname.Normalize(prefix)
	if prefix == "" {
		return false
	}
	excluded := normalizePermissionPrefixes(excludedPrefixes)
	for _, r := range slices.Backward(rs) {

		permissionPattern := toolname.Normalize(r.Permission)
		if permissionPatternCanMatchOwnedPrefix(permissionPattern, prefix, excluded) && r.Action != ActionDeny {
			return false
		}
		if r.Action == ActionDeny && r.Pattern == "*" && permissionPatternCoversPrefix(permissionPattern, prefix) {
			return true
		}
	}
	return false
}

func normalizePermissionPrefixes(prefixes []string) []string {
	normalized := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		if prefix = toolname.Normalize(prefix); prefix != "" {
			normalized = append(normalized, prefix)
		}
	}
	return normalized
}

func permissionPatternCanMatchOwnedPrefix(pattern, prefix string, excluded []string) bool {
	if !permissionPatternCanMatchPrefix(pattern, prefix) {
		return false
	}
	wildcard := strings.IndexAny(pattern, "*?")
	ownedPrefix := pattern
	if wildcard >= 0 {
		ownedPrefix = pattern[:wildcard]
	}
	for _, excludedPrefix := range excluded {
		if strings.HasPrefix(ownedPrefix, excludedPrefix) {
			return false
		}
	}
	return true
}

func permissionPatternCanMatchPrefix(pattern, prefix string) bool {
	if permissionPatternCoversPrefix(pattern, prefix) || (!strings.ContainsAny(pattern, "*?") && strings.HasPrefix(pattern, prefix)) {
		return true
	}
	wildcard := strings.IndexAny(pattern, "*?")
	if wildcard < 0 {
		return false
	}
	fixedPrefix := pattern[:wildcard]
	return strings.HasPrefix(prefix, fixedPrefix) || strings.HasPrefix(fixedPrefix, prefix)
}

func permissionPatternCoversPrefix(pattern, prefix string) bool {
	if strings.Contains(pattern, "?") {
		return false
	}
	fixed := strings.TrimRight(pattern, "*")
	if fixed == pattern || strings.Contains(fixed, "*") {
		return false
	}
	return strings.HasPrefix(prefix, fixed)
}

func (rs Ruleset) lastSpecificEditApplyPatchToolRule(toolName, counterpart string) (Rule, bool) {
	var counterpartMatch Rule
	counterpartFound := false

	for _, r := range slices.Backward(rs) {

		normRulePerm := toolname.Normalize(r.Permission)
		if normRulePerm == "*" {
			continue
		}
		if normRulePerm == toolName || globMatch(toolName, normRulePerm) {
			return r, true
		}
		if !counterpartFound && (normRulePerm == counterpart || globMatch(counterpart, normRulePerm)) {
			counterpartMatch = r
			counterpartFound = true
		}
	}
	return counterpartMatch, counterpartFound
}

func (rs Ruleset) lastSpecificEditApplyPatchToolMatch(toolName, counterpart, pattern string) (Rule, bool) {
	var counterpartMatch Rule
	counterpartFound := false

	for _, r := range slices.Backward(rs) {

		normRulePerm := toolname.Normalize(r.Permission)
		if normRulePerm == "*" {
			continue
		}
		if (normRulePerm == toolName || globMatch(toolName, normRulePerm)) && globMatch(pattern, r.Pattern) {
			return r, true
		}
		if !counterpartFound && (normRulePerm == counterpart || globMatch(counterpart, normRulePerm)) && globMatch(pattern, r.Pattern) {
			counterpartMatch = r
			counterpartFound = true
		}
	}
	return counterpartMatch, counterpartFound
}

// Merge concatenates rulesets. Later rulesets override earlier ones (findLast semantics).
func Merge(rulesets ...Ruleset) Ruleset {
	var merged Ruleset
	for _, rs := range rulesets {
		merged = append(merged, rs...)
	}
	return merged
}

// globCache caches compiled regex patterns for glob matching.
// This is a hot path (called on every tool invocation), so caching is important.
var globCache sync.Map // pattern string → *regexp.Regexp

func shellCompoundCommandNeedsReview(permission, command, rulePattern string) bool {
	if toolname.Normalize(permission) != toolname.Shell {
		return false
	}
	if strings.TrimSpace(rulePattern) == "*" {
		return false
	}
	return shellCommandNeedsReview(command)
}

// shellCommandNeedsReview reports whether a shell command carries work beyond
// its matched narrow allow rule: separators, command/process substitution, or
// broken quoting that defeats the quote-aware scan.
func shellCommandNeedsReview(command string) bool {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(command); i++ {
		c := command[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && !inSingle {
			escaped = true
			continue
		}
		switch c {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '\n', ';', '|', '&':
			if inSingle || inDouble {
				continue
			}
			return true
		case '`':
			// Legacy command substitution runs even inside double quotes;
			// only single quotes keep it literal.
			if !inSingle {
				return true
			}
		case '$':
			// $(...) command substitution (and $((...)) arithmetic, kept
			// conservative) runs outside single quotes, including inside
			// double quotes. ${...} parameter expansion alone is not a new
			// command and stays allowed.
			if !inSingle && i+1 < len(command) && command[i+1] == '(' {
				return true
			}
		case '<', '>':
			// Process substitution (<(...) / >(...)) spawns a subcommand just
			// like $(...), so it needs the same review. Plain redirection runs
			// no new command and stays part of the matched command. Inside
			// double quotes < and > are literal, like single quotes.
			if !inSingle && !inDouble && i+1 < len(command) && command[i+1] == '(' {
				return true
			}
		}
	}
	// Unbalanced quotes or a trailing escape mean the quote-aware scan above
	// may have misclassified separators, so treat the parse failure as
	// needing review rather than auto-allowing it.
	return escaped || inSingle || inDouble
}

// globMatch matches a string against a glob pattern.
// Supports: * (any character sequence), ? (single character).
// Special case: "ls *" also matches "ls" — a trailing " *" is treated as optional.
// Uses compiled regex cache for performance.
func globMatch(str, pattern string) bool {
	re, ok := globCache.Load(pattern)
	if !ok {
		escaped := regexp.QuoteMeta(pattern)
		escaped = strings.ReplaceAll(escaped, `\*`, ".*")
		escaped = strings.ReplaceAll(escaped, `\?`, ".")
		// "ls .*" (from "ls *") should also match "ls" without args
		if strings.HasSuffix(escaped, " .*") {
			escaped = escaped[:len(escaped)-3] + "( .*)?"
		}
		compiled := regexp.MustCompile("(?s)^" + escaped + "$")
		globCache.Store(pattern, compiled)
		re = compiled
	}
	return re.(*regexp.Regexp).MatchString(str)
}

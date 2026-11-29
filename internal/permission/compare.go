package permission

import (
	"slices"
	"strings"

	"github.com/keakon/chord/internal/toolname"
)

// GovernsTool reports whether r can decide calls of toolName, including the
// edit/apply_patch fallback where a rule for either tool decides the other.
func (r Rule) GovernsTool(toolName string) bool {
	if r.TargetsTool(toolName) {
		return true
	}
	counterpart := getEditPatchCounterpart(toolname.Normalize(toolName))
	return counterpart != "" && r.TargetsTool(counterpart)
}

// MayAllow reports whether some call of toolName can be allowed without
// confirmation. Rules are last-match-wins, so a later wildcard-pattern ask or
// deny hides earlier allows. The edit family resolves same-tool rules ahead of
// wildcard tool rules, so any allow that can govern it counts. The answer
// errs toward true.
func (rs Ruleset) MayAllow(toolName string) bool {
	edit := getEditPatchCounterpart(toolname.Normalize(toolName)) != ""
	for _, r := range slices.Backward(rs) {
		if !r.GovernsTool(toolName) {
			continue
		}
		if r.Action == ActionAllow {
			return true
		}
		if !edit && strings.TrimSpace(r.Pattern) == "*" {
			return false
		}
	}
	return false
}

// AllowsAll reports whether every call of toolName is allowed without
// confirmation: the last rule covering all of its calls allows and no later
// rule asks or denies. For the edit family any ask or deny that can govern it
// counts against. The answer errs toward false.
func (rs Ruleset) AllowsAll(toolName string) bool {
	edit := getEditPatchCounterpart(toolname.Normalize(toolName)) != ""
	for _, r := range slices.Backward(rs) {
		if !r.GovernsTool(toolName) {
			continue
		}
		if r.Action != ActionAllow {
			return false
		}
		if !edit && strings.TrimSpace(r.Pattern) == "*" {
			return true
		}
	}
	return edit && rs.Evaluate(toolName, "*") == ActionAllow
}

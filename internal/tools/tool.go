package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/notify"
	"github.com/keakon/chord/internal/permission"
)

// Tool is the interface that every tool must implement.
type Tool interface {
	// Name returns the unique identifier for this tool.
	Name() string
	// Description returns a human-readable description of what the tool does.
	Description() string
	// Parameters returns a JSON Schema object describing the tool's input.
	// Each provider adapts this to its own dialect: Gemini drops everything
	// outside its Schema proto subset and normalizes the rest, and strict
	// Anthropic endpoints reject top-level combinators, so a schema must stay
	// correct when its constraints disappear — restate required pairs and
	// forbidden combinations in descriptions and enforce them at execution
	// time, the way question.go does for its question/header pair. The wire
	// test in internal/llm asserts every built-in schema survives conversion.
	Parameters() map[string]any
	// Execute runs the tool with the given JSON arguments and returns output or an error.
	Execute(ctx context.Context, args json.RawMessage) (string, error)
	// IsReadOnly returns true if the tool does not modify any state (files, processes, etc.).
	IsReadOnly() bool
}

type ToolConcurrencyClass int

const (
	ToolConcurrencyClassUnknown ToolConcurrencyClass = iota
	ToolConcurrencyClassReadOnly
	ToolConcurrencyClassConcurrent
	ToolConcurrencyClassMutating
	ToolConcurrencyClassExclusive
)

// ConcurrencyClassForTool returns a conservative high-level batching class.
// This is shared by speculative and finalized orchestration so both layers
// preserve the same core rule: only consecutive concurrency-safe read-only or
// concurrently batchable tools may run together; everything else becomes a
// serialization boundary. ReadOnly additionally allows the speculative and
// started-journal-skip optimizations; Concurrent only allows batching.
func ConcurrencyClassForTool(registry *Registry, toolName string, args json.RawMessage) ToolConcurrencyClass {
	var tool Tool
	if registry != nil {
		tool, _ = registry.Get(strings.TrimSpace(toolName))
	}
	return ConcurrencyClassForInstance(tool, toolName, args)
}

// ConcurrencyClassForInstance classifies the instance bound to this call.
func ConcurrencyClassForInstance(tool Tool, toolName string, args json.RawMessage) ToolConcurrencyClass {
	name := strings.TrimSpace(toolName)
	if name == "" || tool == nil {
		return ToolConcurrencyClassExclusive
	}
	// A tool that declares this invocation safe to batch alongside other
	// read-only calls wins outright. This is stronger than IsReadOnly: a tool
	// can be read-only yet still require exclusive scheduling.
	if toolConcurrencySafeReadOnly(tool, args) {
		return ToolConcurrencyClassReadOnly
	}
	if toolConcurrencyBatchable(tool, args) {
		return ToolConcurrencyClassConcurrent
	}
	policy := PolicyForInstance(tool, name, args)
	if policy.Mode == ConcurrencyModeExclusive {
		return ToolConcurrencyClassExclusive
	}
	if !tool.IsReadOnly() {
		return ToolConcurrencyClassMutating
	}
	return ToolConcurrencyClassExclusive
}

// ConcurrencyClassBatchable reports whether calls in this class may share a
// finalized execution batch when their policies do not conflict. It is the
// single source of the batch builder's admission rule.
func ConcurrencyClassBatchable(class ToolConcurrencyClass) bool {
	return class == ToolConcurrencyClassReadOnly || class == ToolConcurrencyClassConcurrent
}

// toolConcurrencyBatchable reports whether the tool opts this invocation into
// concurrent batching. Tools that do not implement ConcurrencyBatchableTool are
// never admitted.
func toolConcurrencyBatchable(tool Tool, args json.RawMessage) bool {
	batchable, ok := tool.(ConcurrencyBatchableTool)
	return ok && batchable.ConcurrencyBatchable(args)
}

// toolConcurrencySafeReadOnly reports whether the tool opts into read-only
// batching for this specific invocation. Tools that do not implement
// ConcurrencySafeReadOnlyTool are never auto-batched.
func toolConcurrencySafeReadOnly(tool Tool, args json.RawMessage) bool {
	safe, ok := tool.(ConcurrencySafeReadOnlyTool)
	return ok && safe.ConcurrencySafeReadOnly(args)
}

func pathContainsResourcePath(basePath, targetPath string) bool {
	basePath = filepath.Clean(strings.TrimSpace(basePath))
	targetPath = filepath.Clean(strings.TrimSpace(targetPath))
	if basePath == "" || targetPath == "" {
		return false
	}
	if basePath == "." {
		return true
	}
	if basePath == targetPath {
		return true
	}
	rel, err := filepath.Rel(basePath, targetPath)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// ConcurrencyAwareTool can classify a finalized tool call for safe batching.
// Unknown tools are treated conservatively as exclusive by the agent runtime.
type ConcurrencyAwareTool interface {
	Tool
	ConcurrencyPolicy(args json.RawMessage) ConcurrencyPolicy
}

// ConcurrencySafeReadOnlyTool is implemented by tools whose invocation is safe
// to run in parallel within a batch of consecutive read-only calls. It is
// stronger than IsReadOnly (a tool can be read-only yet require exclusive
// scheduling) and lets each tool own this decision instead of a central
// allowlist. The arg-aware signature lets tools like Shell admit only specific
// read-only commands.
//
// Declaring this interface is not enough to merge calls: the batch builder also
// consults ConcurrencyAwareTool, so an implementor that leaves the policy at the
// exclusive default is still a serialization boundary. The started-journal skip
// is not automatic either: a read that consumes state (IsConsumingRead) is
// journaled so a crash cannot replay what it already took. Implement both, with
// the policy scoped to what the invocation touches.
type ConcurrencySafeReadOnlyTool interface {
	Tool
	ConcurrencySafeReadOnly(args json.RawMessage) bool
}

// ConcurrencyBatchableTool is implemented by tools whose invocation may share a
// finalized execution batch with other non-conflicting calls. It is weaker than
// ConcurrencySafeReadOnlyTool on purpose: the call may mutate state, so it keeps
// its started journal record, never runs speculatively, and is not safe to retry
// merely because it was batched. Declaring the interface only admits the call as
// a batching candidate; the batch builder still consults ConcurrencyAwareTool,
// so an implementor whose policy stays exclusive is still a serialization
// boundary.
type ConcurrencyBatchableTool interface {
	Tool
	ConcurrencyBatchable(args json.RawMessage) bool
}

// EarlyRenderableReadOnlyTool is implemented by local read-only tools whose
// fully-formed streamed arguments are safe to execute and show before the
// provider emits tool_use_end. This is intentionally narrower than
// ConcurrencySafeReadOnlyTool: network reads and other externally visible reads
// may be concurrency-safe but should still wait for provider confirmation.
type EarlyRenderableReadOnlyTool interface {
	Tool
	CanRenderBeforeToolUseEnd(args json.RawMessage) bool
}

// DescriptiveTool can tailor its model-facing description using the current
// registry surface. The registry passes the visible tool names that will be
// exposed to the model in the current session/role.
type DescriptiveTool interface {
	Tool
	DescriptionForTools(visible map[string]struct{}) string
}

// StrictArgumentsTool rejects omitted, unrecognized or duplicate argument values
// instead of silently sanitizing them before externally charged operations.
type StrictArgumentsTool interface {
	Tool
	StrictArguments() bool
}

// AvailableTool can opt out of registration in the LLM-visible tool list even if
// it is present in the registry. This is used for tools whose backing runtime
// provider is not yet configured.
type AvailableTool interface {
	Tool
	IsAvailable() bool
}

// RulesetAwareVisibilityTool can further refine whether a registered tool
// should be exposed to the model under the current ruleset. This is used for
// grouped capabilities where one tool's visibility depends on another tool's
// permission family.
type RulesetAwareVisibilityTool interface {
	Tool
	VisibleWithRuleset(ruleset permission.Ruleset) bool
}

// contextKey is an unexported type used for context value keys in this package.
type contextKey int

const (
	eventSenderKey contextKey = iota
	sessionDirKey
	projectSessionsDirKey
	toolBaseDirKey
	visibleToolNamesKey
	artifactIDsKey
	resultRefSinkKey
	artifactEditAccessEvaluatorKey
	taskIDKey
	taskAttemptKey
	imageSinkKey
	readObservationSinkKey
	deleteAuditSinkKey
	turnIDKey
	jobAccessKey
	webFetchAuthorizerKey
	notifyIssuerKey
	runtimeIDKey
	sessionEpochKey
)

// WithNotifyIssuer binds the runtime-local script notification capability
// issuer to a tool execution context. Shell jobs use it to mint a capability
// scoped to the job they start.
func WithNotifyIssuer(ctx context.Context, issuer notify.Issuer) context.Context {
	if issuer == nil {
		return ctx
	}
	return context.WithValue(ctx, notifyIssuerKey, issuer)
}

// NotifyIssuerFromContext extracts the script notification capability issuer.
func NotifyIssuerFromContext(ctx context.Context) notify.Issuer {
	if v, ok := ctx.Value(notifyIssuerKey).(notify.Issuer); ok {
		return v
	}
	return nil
}

// WithRuntimeID binds the Chord runtime identity to a tool execution context.
func WithRuntimeID(ctx context.Context, id string) context.Context {
	if strings.TrimSpace(id) == "" {
		return ctx
	}
	return context.WithValue(ctx, runtimeIDKey, strings.TrimSpace(id))
}

// RuntimeIDFromContext extracts the Chord runtime identity.
func RuntimeIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(runtimeIDKey).(string); ok {
		return v
	}
	return ""
}

// WithSessionEpoch binds the current session epoch to a tool execution
// context, allowing per-job capabilities to become stale after a switch.
func WithSessionEpoch(ctx context.Context, epoch uint64) context.Context {
	return context.WithValue(ctx, sessionEpochKey, epoch)
}

// SessionEpochFromContext extracts the bound session epoch. ok is false when
// none was bound, which is distinct from epoch 0.
func SessionEpochFromContext(ctx context.Context) (epoch uint64, ok bool) {
	epoch, ok = ctx.Value(sessionEpochKey).(uint64)
	return epoch, ok
}

// WithAgentID returns a new context that carries the given agent ID.
func WithAgentID(ctx context.Context, id string) context.Context {
	return identity.WithAgentID(ctx, id)
}

// AgentIDFromContext extracts the agent ID from the context, or returns "" if absent.
func AgentIDFromContext(ctx context.Context) string {
	return identity.AgentIDFromContext(ctx)
}

// JobAccess carries the extra job owners the calling agent behind a tool call
// may reach besides jobs it started itself: the main agent instance (which owns
// every job) and the caller's direct owner (so a worker can read a job its
// owner launched). The zero value grants nothing beyond the caller's own jobs.
type JobAccess struct {
	OwnerAgentID string
	MainAgentID  string
}

// WithJobAccess returns a new context carrying the caller's job access scope.
func WithJobAccess(ctx context.Context, access JobAccess) context.Context {
	return context.WithValue(ctx, jobAccessKey, access)
}

// JobAccessFromContext extracts the job access scope from the context, or the
// zero value if absent.
func JobAccessFromContext(ctx context.Context) JobAccess {
	if v, ok := ctx.Value(jobAccessKey).(JobAccess); ok {
		return v
	}
	return JobAccess{}
}

// WithTurnID returns a context carrying the logical turn that owns the work.
// Interaction callbacks use it to pin walltime metadata before a wait starts.
func WithTurnID(ctx context.Context, id uint64) context.Context {
	if id == 0 {
		return ctx
	}
	return context.WithValue(ctx, turnIDKey, id)
}

// TurnIDFromContext extracts the owning turn ID, or returns zero when absent.
func TurnIDFromContext(ctx context.Context) uint64 {
	if v, ok := ctx.Value(turnIDKey).(uint64); ok {
		return v
	}
	return 0
}

// WithSessionDir returns a new context that carries the session directory path.
func WithSessionDir(ctx context.Context, dir string) context.Context {
	if dir == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionDirKey, dir)
}

// SessionDirFromContext extracts the session directory from the context, or returns "" if absent.
func SessionDirFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(sessionDirKey).(string); ok {
		return v
	}
	return ""
}

// WithProjectSessionsDir returns a context carrying the configured parent
// directory that contains the current project's sessions.
func WithProjectSessionsDir(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, projectSessionsDirKey, dir)
}

// ProjectSessionsDirFromContext extracts the configured project sessions
// parent, or returns "" when the request was not bound to one.
func ProjectSessionsDirFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(projectSessionsDirKey).(string); ok {
		return v
	}
	return ""
}

// WithToolBaseDir returns a context carrying the directory this tool call
// resolves workspace-relative paths against.
func WithToolBaseDir(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, toolBaseDirKey, dir)
}

// ToolBaseDirFromContext extracts the workspace directory bound to the
// request, or "" when the request was not bound to one.
func ToolBaseDirFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(toolBaseDirKey).(string); ok {
		return v
	}
	return ""
}

// WithVisibleToolNames returns a context carrying the tool names visible to
// the audience whose request produced this invocation.
func WithVisibleToolNames(ctx context.Context, names map[string]struct{}) context.Context {
	return context.WithValue(ctx, visibleToolNamesKey, maps.Clone(names))
}

// VisibleToolNamesFromContext extracts the tool names visible to the request's audience.
func VisibleToolNamesFromContext(ctx context.Context) map[string]struct{} {
	if v, ok := ctx.Value(visibleToolNamesKey).(map[string]struct{}); ok {
		return maps.Clone(v)
	}
	return nil
}

// WithArtifactIDs returns a context carrying the request-bound artifact ids
// accepted by ReadArtifactTool.
func WithArtifactIDs(ctx context.Context, ids ArtifactIDMap) context.Context {
	return context.WithValue(ctx, artifactIDsKey, CloneArtifactIDMap(ids))
}

// ArtifactIDsFromContext extracts a copy of the request-bound artifact ids
// accepted by ReadArtifactTool.
func ArtifactIDsFromContext(ctx context.Context) ArtifactIDMap {
	if v, ok := ctx.Value(artifactIDsKey).(ArtifactIDMap); ok {
		return CloneArtifactIDMap(v)
	}
	return nil
}

// ArtifactEditAccess records the request-bound permission for each visible
// tool that can modify a read ArtifactRef.
type ArtifactEditAccess struct {
	EditVisible       bool
	Edit              permission.Action
	ApplyPatchVisible bool
	ApplyPatch        permission.Action
}

// ArtifactEditAccessEvaluator resolves edit permission for an already-opened
// artifact path under the request's captured rules and path scope.
type ArtifactEditAccessEvaluator func(resolvedPath string) ArtifactEditAccess

// WithArtifactEditAccessEvaluator binds the current request's per-path edit
// authorization to a tool execution context.
func WithArtifactEditAccessEvaluator(ctx context.Context, evaluator ArtifactEditAccessEvaluator) context.Context {
	if evaluator == nil {
		return ctx
	}
	return context.WithValue(ctx, artifactEditAccessEvaluatorKey, evaluator)
}

// ArtifactEditAccessEvaluatorFromContext extracts the current request's
// per-path edit authorization, if one was bound.
func ArtifactEditAccessEvaluatorFromContext(ctx context.Context) ArtifactEditAccessEvaluator {
	if evaluator, ok := ctx.Value(artifactEditAccessEvaluatorKey).(ArtifactEditAccessEvaluator); ok {
		return evaluator
	}
	return nil
}

// WebFetchAuthorizer re-checks a URL the WebFetch tool is about to follow
// beyond the one it was called with, such as each hop of a redirect chain.
// A non-nil error rejects the URL. The permission layer installs it so URLs
// reached at runtime are held to the same evaluation as the requested one.
type WebFetchAuthorizer func(rawURL string) error

// WithWebFetchAuthorizer returns a context carrying the authorizer the
// WebFetch tool consults for redirect hops. Without one, redirects are
// followed as before.
func WithWebFetchAuthorizer(ctx context.Context, authorize WebFetchAuthorizer) context.Context {
	if authorize == nil {
		return ctx
	}
	return context.WithValue(ctx, webFetchAuthorizerKey, authorize)
}

// WebFetchAuthorizerFromContext extracts the authorizer from the context, or
// returns nil when none is installed.
func WebFetchAuthorizerFromContext(ctx context.Context) WebFetchAuthorizer {
	if v, ok := ctx.Value(webFetchAuthorizerKey).(WebFetchAuthorizer); ok {
		return v
	}
	return nil
}

// WithTaskID returns a new context that carries the current task ID.
func WithTaskID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, taskIDKey, id)
}

// TaskIDFromContext extracts the task ID from the context, or returns "" if absent.
func TaskIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(taskIDKey).(string); ok {
		return v
	}
	return ""
}

// WithTaskAttempt returns a new context that carries the current durable task
// attempt. Zero means the caller has no task attempt (the main agent), which
// keeps main-owned jobs out of SubAgent job waits.
func WithTaskAttempt(ctx context.Context, attempt uint64) context.Context {
	if attempt == 0 {
		return ctx
	}
	return context.WithValue(ctx, taskAttemptKey, attempt)
}

// TaskAttemptFromContext extracts the durable task attempt from the context, or
// zero when absent.
func TaskAttemptFromContext(ctx context.Context) uint64 {
	if v, ok := ctx.Value(taskAttemptKey).(uint64); ok {
		return v
	}
	return 0
}

// WithEventSender returns a new context that carries the given event sender.
func WithEventSender(ctx context.Context, sender EventSender) context.Context {
	if sender == nil {
		return ctx
	}
	return context.WithValue(ctx, eventSenderKey, sender)
}

// EventSenderFromContext extracts the event sender from the context, or returns nil if absent.
func EventSenderFromContext(ctx context.Context) EventSender {
	if v, ok := ctx.Value(eventSenderKey).(EventSender); ok {
		return v
	}
	return nil
}

// Registry stores and manages a collection of tools.
// All methods are safe for concurrent use.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

// NewRegistry creates an empty tool registry.
func NewRegistry() *Registry {
	return &Registry{
		tools: make(map[string]Tool),
	}
}

// Register adds a tool to the registry. If a tool with the same name already exists
// it is silently replaced.
func (r *Registry) Register(tool Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[NormalizeName(tool.Name())] = tool
}

// Unregister removes a tool from the registry by name.
func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, NormalizeName(name))
}

// UnregisterPrefix removes every tool whose name has the given prefix.
// It returns the number of removed tools.
func (r *Registry) UnregisterPrefix(prefix string) int {
	if prefix == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	removed := 0
	for name := range r.tools {
		if strings.HasPrefix(name, prefix) {
			delete(r.tools, name)
			removed++
		}
	}
	return removed
}

// Get looks up a tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[NormalizeName(name)]
	return t, ok
}

// ListTools returns all registered tools sorted alphabetically by name.
func (r *Registry) ListTools() []Tool {
	out := r.ToolsSnapshot()
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name() < out[j].Name()
	})
	return out
}

// ToolsSnapshot returns all registered tools without imposing display order.
// Callers that only scan or group tools can avoid the sorting cost of ListTools.
func (r *Registry) ToolsSnapshot() []Tool {
	r.mu.RLock()
	out := make([]Tool, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	r.mu.RUnlock()
	return out
}

func toolNamesSet(tools []Tool) map[string]struct{} {
	visible := make(map[string]struct{}, len(tools))
	for _, t := range tools {
		visible[NormalizeName(t.Name())] = struct{}{}
	}
	return visible
}

func toolDescription(t Tool, visible map[string]struct{}) string {
	if descriptive, ok := t.(DescriptiveTool); ok {
		return descriptive.DescriptionForTools(visible)
	}
	return t.Description()
}

func visibleToolNamesIfNeeded(tools []Tool) map[string]struct{} {
	for _, t := range tools {
		if _, ok := t.(DescriptiveTool); ok {
			return toolNamesSet(tools)
		}
	}
	return nil
}

// ListDefinitions converts every registered tool into a message.ToolDefinition
// suitable for sending to an LLM API.
func (r *Registry) ListDefinitions() []message.ToolDefinition {
	tools := r.ListTools()
	visible := visibleToolNamesIfNeeded(tools)
	defs := make([]message.ToolDefinition, len(tools))
	for i, t := range tools {
		defs[i] = message.ToolDefinition{
			Name:        NormalizeName(t.Name()),
			Description: toolDescription(t, visible),
			InputSchema: t.Parameters(),
		}
	}
	return defs
}

// Clone returns a shallow copy of the registry. The new registry contains the
// same tool instances as the original; callers can Register additional tools
// on the clone without affecting the original.
func (r *Registry) Clone() *Registry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	clone := NewRegistry()
	maps.Copy(clone.tools, r.tools)
	return clone
}

// Execute looks up a tool by name and runs it. Returns an error if the tool is
// not found.
func (r *Registry) Execute(ctx context.Context, name string, args json.RawMessage) (string, error) {
	name = NormalizeName(name)
	r.mu.RLock()
	t, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("tool not found: %s", name)
	}
	return t.Execute(ctx, args)
}

type questionCallIDKey struct{}

func WithToolCallID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, questionCallIDKey{}, id)
}
func ToolCallIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(questionCallIDKey{}).(string)
	return id
}

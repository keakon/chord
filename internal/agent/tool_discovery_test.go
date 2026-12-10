package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

func TestToolDiscoveryPreservesLoadedToolsAcrossProviderFallback(t *testing.T) {
	for _, worker := range []bool{false, true} {
		for _, rejectPrimary := range []bool{false, true} {
			t.Run(fmt.Sprintf("worker=%t/fallback=%t", worker, rejectPrimary), func(t *testing.T) {
				var primaryCalls, fallbackCalls atomic.Int32
				var toolMu sync.Mutex
				var firstTools string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body struct {
						Model string            `json:"model"`
						Tools []json.RawMessage `json:"tools"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					rawTools, _ := json.Marshal(body.Tools)
					toolMu.Lock()
					if firstTools == "" {
						firstTools = string(rawTools)
					} else if firstTools != string(rawTools) {
						t.Error("fallback changed tool definitions")
					}
					toolMu.Unlock()
					found, foundDeferred := false, false
					for _, rawTool := range body.Tools {
						var tool struct {
							Function struct {
								Name string `json:"name"`
							} `json:"function"`
						}
						if err := json.Unmarshal(rawTool, &tool); err != nil {
							t.Error(err)
						}
						found = found || tool.Function.Name == "mcp_sample_eager"
						foundDeferred = foundDeferred || tool.Function.Name == "mcp_sample_deferred"
					}
					if !found || !foundDeferred {
						t.Error("eager or loaded deferred tool was removed")
					}
					switch body.Model {
					case "test-model":
						primaryCalls.Add(1)
						if rejectPrimary {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusBadRequest)
							_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"Input is too long"}}`)
							return
						}
					case "fallback-model":
						fallbackCalls.Add(1)
					default:
						t.Errorf("unexpected model %q", body.Model)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Complete\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				}))
				defer srv.Close()
				cfg := llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeChatCompletions, APIURL: srv.URL + "/v1/chat/completions", Models: map[string]config.ModelConfig{
					"test-model":     {Limit: config.ModelLimit{Context: 4000, Output: 512}},
					"fallback-model": {Limit: config.ModelLimit{Context: 32000, Output: 512}},
				}}, []string{"key"})
				impl, err := llm.NewOpenAIProvider(cfg, "")
				if err != nil {
					t.Fatal(err)
				}
				client := llm.NewClient(cfg, impl, "test-model", 512, "")
				t.Cleanup(client.Close)
				client.SetFallbackModels([]llm.FallbackModel{{ProviderConfig: cfg, ProviderImpl: impl, ModelID: "fallback-model", ContextLimit: 32000, MaxTokens: 512}})
				registry := tools.NewRegistry()
				registry.Register(anchoredManualMCPTool{name: "mcp_sample_eager", description: strings.Repeat("Schema documentation ", 600)})
				deferred := deferredTestTool{name: "mcp_sample_deferred", description: "Sample lookup"}
				registry.Register(deferred)
				def := llmToolDefinitionsFromVisibleTools([]tools.Tool{deferred})[0]
				loaded := discoveryHistory(t, "search-1", message.ToolDiscoveryResult{Tools: []message.ToolDiscoveryEntry{{Name: deferred.Name(), Status: message.ToolDiscoveryLoaded, Definition: &def}}})
				rules := permission.Ruleset{{Permission: "*", Pattern: "*", Action: permission.ActionAllow}}
				messages := append(append([]message.Message{{Role: message.RoleUser, Content: "Load sample tools"}}, loaded...), message.Message{Role: message.RoleUser, Content: "Inspect sample records"})
				if worker {
					_, sub := newMixedBatchTestSubAgent(t)
					sub.llmClient.Close()
					sub.llmClient = client
					sub.tools = registry
					sub.setRuleset(rules)
					prepareSubRequestDirectoryFixture(t, sub)
					for _, msg := range messages {
						sub.ctxMgr.Append(msg)
					}
					sub.asyncCallLLMWithFlightMarked(sub.turn)
					select {
					case result := <-sub.llmCh:
						err = result.err
					case <-time.After(5 * time.Second):
						t.Fatal("request did not settle")
					}
					sub.llmWG.Wait()
				} else {
					a := newReadyTestMainAgent(t)
					a.tools = registry
					a.ruleset = rules
					for _, msg := range messages {
						a.ctxMgr.Append(msg)
					}
					a.swapLLMClientWithRef(client, "test-model", 4000, "sample/test-model")
					_, err = a.callLLMForRequest(t.Context(), llmRequestInput{Messages: messages}, 0)
				}
				wantFallback := int32(0)
				if rejectPrimary {
					wantFallback = 1
				}
				if err != nil || primaryCalls.Load() != 1 || fallbackCalls.Load() != wantFallback {
					t.Fatalf("primary=%d fallback=%d err=%v", primaryCalls.Load(), fallbackCalls.Load(), err)
				}
			})
		}
	}
}

type deferredTestTool struct {
	anchoredManualMCPTool
	status string
}

func (deferredTestTool) IsDeferred() bool { return true }
func (t deferredTestTool) IsAvailable() bool {
	return t.status == "" || t.status == message.ToolDiscoveryLoaded
}
func (t deferredTestTool) DiscoveryStatus() string {
	if t.status == "" {
		return message.ToolDiscoveryLoaded
	}
	return t.status
}

func discoveryHistory(t testing.TB, id string, result message.ToolDiscoveryResult) []message.Message {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return []message.Message{
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: id, Name: tools.NameToolSearch, Args: json.RawMessage(`{"query":"sample"}`)}}},
		{Role: message.RoleTool, ToolCallID: id, Content: string(raw)},
	}
}

func TestToolDiscoveryLoadsOnlyAgentHistoryAndVisibleSchemas(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.tools = tools.NewRegistry()
	a.ruleset = permission.Ruleset{{Permission: "*", Pattern: "*", Action: permission.ActionAllow}}
	tool := deferredTestTool{name: "mcp_sample_lookup", description: "Search sample records"}
	a.tools.Register(tool)
	a.tools.Register(tools.NewToolSearchTool(a))
	if hasToolDefinition(llmToolDefinitionsFromVisibleTools(a.mainVisibleLLMTools()), tool.Name()) {
		t.Fatal("deferred schema exposed before discovery")
	}
	result, err := a.SearchTools(t.Context(), "records", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Tools) != 1 || result.Tools[0].Status != message.ToolDiscoveryLoaded {
		t.Fatalf("result=%+v", result)
	}
	history := discoveryHistory(t, "search-1", result)
	for _, msg := range history {
		a.ctxMgr.Append(msg)
	}
	if !hasToolDefinition(llmToolDefinitionsFromVisibleTools(a.mainVisibleLLMTools()), tool.Name()) {
		t.Fatal("successful discovery not mounted")
	}
	if got := projectDiscoveredTools([]tools.Tool{tool}, nil); len(got) != 0 {
		t.Fatal("load leaked to another agent/session")
	}
	projected := message.ProjectToolDiscoveryHistory(history)
	if strings.Contains(projected[1].Content, "input_schema") || !strings.Contains(history[1].Content, "input_schema") {
		t.Fatal("schema projection changed canonical history or retained duplicated schema")
	}
	tool.description = "Updated records schema"
	a.tools.Register(tool)
	defs := llmToolDefinitionsFromVisibleTools(a.mainVisibleLLMTools())
	if defs[0].Description != tool.description {
		t.Fatalf("schema update not reflected: %+v", defs)
	}
	tool.status = tools.DiscoveryDisabled
	a.tools.Register(tool)
	if hasToolDefinition(llmToolDefinitionsFromVisibleTools(a.mainVisibleLLMTools()), tool.Name()) {
		t.Fatal("disabled tool remains callable")
	}
	a.ctxMgr.RestoreMessages(history)
	tool.status = ""
	a.tools.Register(tool)
	if !hasToolDefinition(llmToolDefinitionsFromVisibleTools(a.mainVisibleLLMTools()), tool.Name()) {
		t.Fatal("restore lost load")
	}
	a.ctxMgr.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: "Continue"}})
	if hasToolDefinition(llmToolDefinitionsFromVisibleTools(a.mainVisibleLLMTools()), tool.Name()) {
		t.Fatal("compacted load remained without durable evidence")
	}
}

func TestToolDiscoveryPermissionsAvailabilityAndBudgets(t *testing.T) {
	registry := tools.NewRegistry()
	var visible []tools.Tool
	for _, tc := range []struct{ name, status string }{{"mcp_sample_lookup", ""}, {"mcp_sample_disabled", tools.DiscoveryDisabled}, {"mcp_sample_failed", tools.DiscoveryUnavailable}, {"mcp_sample_private", ""}} {
		tool := deferredTestTool{name: tc.name, description: "Find records", status: tc.status}
		registry.Register(tool)
		if tool.IsAvailable() && !strings.Contains(tc.name, "private") {
			visible = append(visible, tool)
		}
	}
	rules := permission.Ruleset{{Permission: "*", Pattern: "*", Action: permission.ActionAllow}, {Permission: "mcp_sample_private", Pattern: "*", Action: permission.ActionDeny}}
	names := []string{"mcp_sample_lookup", "mcp_sample_disabled", "mcp_sample_failed", "mcp_sample_private", "missing"}
	result, err := searchDeferredTools(t.Context(), registry, visible, rules, "", names)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{message.ToolDiscoveryLoaded, tools.DiscoveryDisabled, tools.DiscoveryUnavailable, tools.DiscoveryDenied, tools.DiscoveryNotFound}
	for i, entry := range result.Tools {
		if entry.Status != want[i] {
			t.Fatalf("entry=%+v want=%s", entry, want[i])
		}
	}
	oversized := deferredTestTool{name: names[0], description: strings.Repeat("Sample definition ", 1000)}
	registry.Register(oversized)
	visible[0] = oversized
	result, err = searchDeferredTools(t.Context(), registry, visible, rules, "", names[:1])
	if err != nil {
		t.Fatal(err)
	}
	if result.Tools[0].Status != tools.DiscoveryBudgetExceeded {
		t.Fatalf("result=%+v", result)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := searchDeferredTools(ctx, registry, visible, rules, "records", nil); err == nil {
		t.Fatal("cancelled discovery succeeded")
	}
}

func TestToolDiscoveryRetainsLoadedDefinitionsUntilCompaction(t *testing.T) {
	registry := tools.NewRegistry()
	eager := dummyTool{name: "eager"}
	registry.Register(eager)
	visible := []tools.Tool{eager}
	var history []message.Message
	for i := range 40 {
		tool := deferredTestTool{name: fmt.Sprintf("mcp_sample_%02d", i), description: strings.Repeat("sample ", 250)}
		registry.Register(tool)
		visible = append(visible, tool)
		result, err := searchDeferredTools(t.Context(), registry, visible, nil, "", []string{tool.Name()})
		if err != nil || len(result.Tools) != 1 || result.Tools[0].Status != message.ToolDiscoveryLoaded {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		history = append(history, discoveryHistory(t, fmt.Sprintf("search-%d", i), result)...)
		projected := projectDiscoveredTools(visible, message.ToolDiscoveryHistory(history))
		if len(projected) != len(visible) {
			t.Fatal("previously loaded schema was evicted")
		}
	}
	if toolSurfaceTokens(projectDiscoveredTools(visible, message.ToolDiscoveryHistory(history))) <= 16384 {
		t.Fatal("fixture must include a large loaded tool surface")
	}
	raw, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	var restored []message.Message
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if len(projectDiscoveredTools(visible, message.ToolDiscoveryHistory(restored))) != len(visible) {
		t.Fatal("restore dropped loaded definitions")
	}
	visible[1] = deferredTestTool{name: "mcp_sample_00", description: strings.Repeat("Updated schema details ", 1000)}
	if len(projectDiscoveredTools(visible, message.ToolDiscoveryHistory(restored))) != len(visible) {
		t.Fatal("schema growth evicted loaded definitions")
	}
	if got := projectDiscoveredTools(visible, nil); len(got) != 1 || got[0].Name() != eager.Name() {
		t.Fatal("compaction did not release loaded definitions")
	}
}

func TestToolDiscoveryFixedResultLimitIsIndependentOfEagerSize(t *testing.T) {
	eager := anchoredManualMCPTool{name: "eager", description: strings.Repeat("sample ", 10000)}
	deferred := deferredTestTool{name: "mcp_sample_lookup", description: "Sample records"}
	registry := tools.NewRegistry()
	registry.Register(eager)
	registry.Register(deferred)
	visible := []tools.Tool{eager, deferred}
	result, err := searchDeferredTools(t.Context(), registry, visible, nil, "", []string{deferred.Name()})
	if err != nil || len(result.Tools) != 1 || result.Tools[0].Status != message.ToolDiscoveryLoaded {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestToolDiscoveryNaturalLanguageRetrieval(t *testing.T) {
	notes := deferredTestTool{name: "mcp_sample_notes", description: "Sample records"}
	showNotes := deferredTestTool{name: "mcp_sample_show_notes", description: "Show sample records"}
	nameMatch := deferredTestTool{name: "mcp_sample_zulu_notes", description: "Sample records"}
	descriptionMatch := deferredTestTool{name: "mcp_sample_alpha", description: "Sample notes"}
	catalog := deferredTestTool{name: "mcp_sample_catalog", description: "Sample listing"}
	reader := deferredTestTool{name: "mcp_sample_reader", description: "Sample source"}
	prStatus := deferredTestTool{name: "mcp_sample_pull_request_status", description: "Sample merge state"}
	statusNotes := deferredTestTool{name: "mcp_sample_status_notes", description: "Sample records"}
	descriptionHits := deferredTestTool{name: "mcp_sample_description", description: "Alpha beta gamma records"}
	nameHit := deferredTestTool{name: "mcp_sample_zulu_alpha", description: "Sample records"}
	findRecords := deferredTestTool{name: "mcp_sample_find_records", description: "Find sample records"}
	messages := deferredTestTool{name: "mcp_sample_search_messages", description: "Sample records"}
	timeoutIssue := deferredTestTool{name: "mcp_sample_timeout_issue", description: "Sample timeout issue records"}
	inventory := deferredTestTool{name: "mcp_sample_inventory", description: "Sample 库存盘点 records"}
	alphaBeta := deferredTestTool{name: "mcp_sample_alpha_beta", description: "Sample beta"}

	tests := []struct {
		label string
		query string
		tools []deferredTestTool
		want  []string
	}{
		{
			label: "exact terms rank name above description",
			query: "notes",
			tools: []deferredTestTool{descriptionMatch, nameMatch},
			want:  []string{nameMatch.Name(), descriptionMatch.Name()},
		},
		{
			label: "partial catalog term rejected",
			query: "cat",
			tools: []deferredTestTool{catalog},
		},
		{
			label: "partial reader term rejected",
			query: "read",
			tools: []deferredTestTool{reader},
		},
		{
			label: "framing words alone are not a query",
			query: "show me the",
			tools: []deferredTestTool{showNotes},
		},
		{
			label: "punctuation alone is not a query",
			query: "?!...",
			tools: []deferredTestTool{notes},
		},
		{
			label: "unrelated content has no hits",
			query: "telemetry dashboard",
			tools: []deferredTestTool{notes},
		},
		{
			label: "mcp namespace prefix is not searchable",
			query: "mcp",
			tools: []deferredTestTool{notes},
		},
		{
			label: "pr expands to pull request",
			query: "show me the PR status",
			tools: []deferredTestTool{notes, statusNotes, prStatus},
			want:  []string{prStatus.Name(), statusNotes.Name()},
		},
		{
			label: "pull keeps pull request component",
			query: "pull",
			tools: []deferredTestTool{statusNotes, prStatus},
			want:  []string{prStatus.Name()},
		},
		{
			label: "request keeps pull request component",
			query: "request",
			tools: []deferredTestTool{statusNotes, prStatus},
			want:  []string{prStatus.Name()},
		},
		{
			label: "one name hit ties three description hits",
			query: "alpha beta gamma",
			tools: []deferredTestTool{nameHit, descriptionHits},
			want:  []string{descriptionHits.Name(), nameHit.Name()},
		},
		{
			label: "chat expands to messages",
			query: "find chat about release failure",
			tools: []deferredTestTool{notes, findRecords, messages},
			want:  []string{messages.Name()},
		},
		{
			label: "cjk intent and vocabulary",
			query: "查找超时问题",
			tools: []deferredTestTool{notes, timeoutIssue},
			want:  []string{timeoutIssue.Name()},
		},
		{
			label: "unknown cjk full term matches",
			query: "库存盘点",
			tools: []deferredTestTool{inventory},
			want:  []string{inventory.Name()},
		},
		{
			label: "unknown cjk substring rejected",
			query: "库存",
			tools: []deferredTestTool{inventory},
		},
		{
			label: "repeated concepts do not increase score",
			query: "chat chat chat chat chat chat beta",
			tools: []deferredTestTool{messages, alphaBeta},
			want:  []string{alphaBeta.Name(), messages.Name()},
		},
	}
	for _, tc := range tests {
		t.Run(tc.label, func(t *testing.T) {
			assertDiscoveryNames(t, naturalLanguageDiscovery(t, tc.query, tc.tools), tc.want)
		})
	}
}

func TestToolDiscoveryNaturalLanguageTieOrderIsRegistrationIndependent(t *testing.T) {
	alpha := deferredTestTool{name: "mcp_sample_alpha", description: "Sample marker"}
	beta := deferredTestTool{name: "mcp_sample_beta", description: "Sample marker"}
	want := []string{alpha.Name(), beta.Name()}
	for _, tc := range []struct {
		label string
		tools []deferredTestTool
	}{
		{label: "registration order alpha beta", tools: []deferredTestTool{alpha, beta}},
		{label: "registration order beta alpha", tools: []deferredTestTool{beta, alpha}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			assertDiscoveryNames(t, naturalLanguageDiscovery(t, "marker", tc.tools), want)
		})
	}
}

func naturalLanguageDiscovery(t *testing.T, query string, fixtures []deferredTestTool) []message.ToolDiscoveryEntry {
	t.Helper()
	registry := tools.NewRegistry()
	visible := make([]tools.Tool, 0, len(fixtures))
	for _, tool := range fixtures {
		registry.Register(tool)
		visible = append(visible, tool)
	}
	result, err := searchDeferredTools(t.Context(), registry, visible, nil, query, nil)
	if err != nil {
		t.Fatalf("searchDeferredTools(%q): %v", query, err)
	}
	return result.Tools
}

func assertDiscoveryNames(t *testing.T, entries []message.ToolDiscoveryEntry, want []string) {
	t.Helper()
	if len(want) == 0 {
		if len(entries) != 1 || entries[0].Status != tools.DiscoveryNotFound || entries[0].Name != "" {
			t.Fatalf("entries=%+v, want a single %s entry", entries, tools.DiscoveryNotFound)
		}
		return
	}
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Status != message.ToolDiscoveryLoaded {
			t.Fatalf("entry=%+v, want %s", entry, message.ToolDiscoveryLoaded)
		}
		got = append(got, entry.Name)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("names=%v, want %v", got, want)
	}
}

func TestToolDiscoveryDefinitionsStayStableWithoutNewLoads(t *testing.T) {
	eager := tools.ShellTool{}
	deferred := deferredTestTool{name: "mcp_sample_lookup", description: "Sample records"}
	visible := []tools.Tool{eager, deferred}
	def := llmToolDefinitionsFromVisibleTools([]tools.Tool{deferred})[0]
	history := discoveryHistory(t, "search-1", message.ToolDiscoveryResult{Tools: []message.ToolDiscoveryEntry{{Name: deferred.Name(), Status: message.ToolDiscoveryLoaded, Definition: &def}}})
	before, err := json.Marshal(llmToolDefinitionsFromVisibleTools(projectDiscoveredTools(visible, message.ToolDiscoveryHistory(history))))
	if err != nil {
		t.Fatal(err)
	}
	history = append(history, message.Message{Role: message.RoleUser, Content: "Continue inspecting records"})
	history = append(history, discoveryHistory(t, "search-2", message.ToolDiscoveryResult{Tools: []message.ToolDiscoveryEntry{{Name: "mcp_sample_other", Status: tools.DiscoveryBudgetExceeded}}})...)
	after, err := json.Marshal(llmToolDefinitionsFromVisibleTools(projectDiscoveredTools(visible, message.ToolDiscoveryHistory(history))))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("unchanged loaded set changed the tool prefix")
	}
}

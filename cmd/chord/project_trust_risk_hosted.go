package main

import (
	"bytes"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/tools"
)

type projectHostedTarget struct {
	ref    string
	family string
}

type projectHostedRequest struct {
	declaration config.HostedToolDeclarationConfig
	native      bool
}

// projectHostedRequestMaterial is the exact request content a hosted-tool
// hazard approves for one target.
type projectHostedRequestMaterial struct {
	Target      string                             `json:"target"`
	Family      string                             `json:"family"`
	Declaration config.HostedToolDeclarationConfig `json:"declaration"`
	Native      bool                               `json:"native,omitzero"`
}

func compareHostedToolHazards(base, applied *config.Config) []projectTrustHazard {
	// Provider changes are assessed separately; pool changes alone are model
	// selection and need no approval.
	if reflect.DeepEqual(base.HostedTools, applied.HostedTools) {
		return nil
	}
	before := tools.ResolveHostedToolCatalog(base.HostedTools)
	after := tools.ResolveHostedToolCatalog(applied.HostedTools)
	// Compare both specs over the applied providers, pools, and each tool's
	// applied pool, so only the hosted tool's own request content can differ.
	// Which configured models a tool reaches is model selection, and provider
	// changes are gated by the routing assessment.
	samePools := maps.Clone(before)
	for name, spec := range samePools {
		if next, ok := after[name]; ok {
			spec.ModelPool = next.ModelPool
			samePools[name] = spec
		}
	}
	oldRequests := projectHostedRequests(applied, samePools)
	newRequests := projectHostedRequests(applied, after)
	names := maps.Clone(oldRequests)
	maps.Copy(names, newRequests)

	var out []projectTrustHazard
	for _, name := range sortedMapKeys(names) {
		targets := maps.Clone(names[name])
		maps.Copy(targets, oldRequests[name])
		var details []string
		var requests []projectHostedRequestMaterial
		for target := range targets {
			oldReq := oldRequests[name][target]
			newReq := newRequests[name][target]
			changes := projectHostedChanges(before[name], after[name], oldReq, newReq)
			if len(changes) > 0 {
				details = append(details, fmt.Sprintf("%s for %q (%s)", strings.Join(changes, ", "), target.ref, target.family))
				requests = append(requests, projectHostedRequestMaterial{
					Target: target.ref, Family: target.family, Declaration: newReq.declaration, Native: newReq.native,
				})
			}
		}
		if len(details) > 0 {
			slices.Sort(details)
			slices.SortFunc(requests, func(a, b projectHostedRequestMaterial) int {
				return strings.Compare(a.Target+"\x00"+a.Family, b.Target+"\x00"+b.Family)
			})
			spec := after[name]
			out = append(out, projectTrustHazard{
				Text:   "changes enabled hosted tool request settings",
				Detail: fmt.Sprintf("hosted tool %q: %s", name, strings.Join(details, "; ")),
				Key: projectTrustHazardKey("hosted-tool", struct {
					Name            string                         `json:"name"`
					Requests        []projectHostedRequestMaterial `json:"requests"`
					ReadOnly        bool                           `json:"read_only,omitzero"`
					ConcurrencySafe bool                           `json:"concurrency_safe,omitzero"`
					RetrySafe       bool                           `json:"retry_safe,omitzero"`
					TimeoutNs       int64                          `json:"timeout_ns,omitzero"`
					ImagePaths      []string                       `json:"image_paths,omitempty"`
				}{name, requests, spec.ReadOnly, spec.ConcurrencySafe, spec.RetrySafe, int64(spec.Timeout()), spec.ImagePaths}),
			})
		}
	}
	return out
}

// With no dedicated pool a tool follows the caller's pool, which can change
// after startup. Compare every configured text target it could use.
func projectHostedRequests(cfg *config.Config, catalog map[string]tools.HostedToolSpec) map[string]map[projectHostedTarget]projectHostedRequest {
	pools := make(map[string]map[string]bool)
	for _, spec := range catalog {
		if spec.ModelPool == "" || pools[spec.ModelPool] != nil {
			continue
		}
		refs := make(map[string]bool)
		for _, ref := range cfg.ModelPools[spec.ModelPool] {
			base, _ := config.ParseModelRef(ref)
			provider, model := config.SplitProviderModelRef(base)
			refs[config.CanonicalModelRef(provider, model, "")] = true
		}
		pools[spec.ModelPool] = refs
	}

	out := make(map[string]map[projectHostedTarget]projectHostedRequest)
	set := func(name string, target projectHostedTarget, req projectHostedRequest) {
		if out[name] == nil {
			out[name] = make(map[projectHostedTarget]projectHostedRequest)
		}
		out[name][target] = req
	}
	for name, provider := range cfg.Providers {
		provider, err := normalizeProviderConfig(name, applyRuntimeAPIBaseOverride(provider), nil)
		if err != nil || (provider.Type != config.ProviderTypeMessages && provider.Type != config.ProviderTypeResponses) {
			continue
		}
		for modelID, model := range provider.Models {
			if model.ImageGeneration != nil {
				continue
			}
			target := projectHostedTarget{ref: config.CanonicalModelRef(name, modelID, ""), family: provider.Type}
			for _, tool := range config.ResolveHostedToolsCompat(provider.Compat, model.Compat) {
				spec := catalog[tool]
				decl := spec.Declarations[target.family]
				if len(decl.Tool) == 0 || (spec.ModelPool != "" && !pools[spec.ModelPool][target.ref]) {
					continue
				}
				if len(decl.Include) > 0 {
					if target.family != config.ProviderTypeResponses {
						decl.Include = nil
					} else if compat, _ := config.ResolveResponsesCompat(provider.Preset, modelID, model, provider.Compat); compat != nil &&
						compat.SendReasoningInclude != nil && !*compat.SendReasoningInclude {
						decl.Include = nil
					}
				}
				set(tool, target, projectHostedRequest{declaration: decl})
			}
			// A native search binding is independently opted in and still
			// requires the built-in hosted entry to be eligible for mapping.
			if search := model.NativeWebSearch; search != nil && search.Preauthorized &&
				tools.NewHostedTool(catalog[tools.NameWebSearch], nil).NativeEligible() {
				req := out[tools.NameWebSearch][target]
				req.native = true
				set(tools.NameWebSearch, target, req)
			}
		}
	}
	return out
}

// projectHostedChanges reports changes to what an enabled hosted tool sends
// or how it executes. Its prompt, description, and parameters are guidance
// for the model, and its model pool is model selection; neither needs
// approval. Disabling a request removes capability.
func projectHostedChanges(before, after tools.HostedToolSpec, oldReq, newReq projectHostedRequest) []string {
	var changes []string
	if oldReq.native != newReq.native {
		changes = append(changes, "native request mapping changed")
	}
	oldDecl, newDecl := oldReq.declaration, newReq.declaration
	if len(newDecl.Tool) == 0 {
		return changes
	}
	if len(oldDecl.Tool) == 0 {
		return append(changes, "request enabled")
	}
	if !equalHostedJSON(oldDecl.Tool, newDecl.Tool) || !equalHostedJSON(oldDecl.Force, newDecl.Force) {
		changes = append(changes, "declaration changed")
	}
	if !slices.Equal(oldDecl.Include, newDecl.Include) || !maps.Equal(oldDecl.Headers, newDecl.Headers) {
		changes = append(changes, "request options changed")
	}
	if before.ReadOnly != after.ReadOnly || (before.ReadOnly && before.ConcurrencySafe != after.ConcurrencySafe) ||
		before.RetrySafe != after.RetrySafe || before.Timeout() != after.Timeout() || !slices.Equal(before.ImagePaths, after.ImagePaths) {
		changes = append(changes, "execution settings changed")
	}
	return changes
}

func equalHostedJSON(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	// Built-ins can use typed slices and numbers that YAML decodes as
	// different Go types, even when they encode to the same wire value.
	left, leftErr := jsonx.Marshal(a)
	right, rightErr := jsonx.Marshal(b)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

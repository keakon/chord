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

func compareHostedToolHazards(base, applied *config.Config) []projectTrustHazard {
	// Provider and model-pool changes are already assessed separately.
	if reflect.DeepEqual(base.HostedTools, applied.HostedTools) {
		return nil
	}
	before := tools.ResolveHostedToolCatalog(base.HostedTools)
	after := tools.ResolveHostedToolCatalog(applied.HostedTools)
	oldRequests := projectHostedRequests(base, before)
	newRequests := projectHostedRequests(applied, after)
	names := maps.Clone(oldRequests)
	maps.Copy(names, newRequests)

	var out []projectTrustHazard
	for _, name := range sortedMapKeys(names) {
		targets := maps.Clone(names[name])
		maps.Copy(targets, oldRequests[name])
		var details []string
		for target := range targets {
			oldReq := oldRequests[name][target]
			newReq := newRequests[name][target]
			changes := projectHostedChanges(before[name], after[name], oldReq, newReq)
			if len(changes) > 0 {
				details = append(details, fmt.Sprintf("%s for %q (%s)", strings.Join(changes, ", "), target.ref, target.family))
			}
		}
		if len(details) > 0 {
			slices.Sort(details)
			out = append(out, projectTrustHazard{
				Text:   "changes enabled hosted tool request settings",
				Detail: fmt.Sprintf("hosted tool %q: %s", name, strings.Join(details, "; ")),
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

func projectHostedChanges(before, after tools.HostedToolSpec, oldReq, newReq projectHostedRequest) []string {
	var changes []string
	if oldReq.native != newReq.native {
		changes = append(changes, "native request mapping changed")
	}
	oldDecl, newDecl := oldReq.declaration, newReq.declaration
	if len(oldDecl.Tool) == 0 && len(newDecl.Tool) == 0 {
		return changes
	}
	if before.ModelPool != after.ModelPool {
		changes = append(changes, "model pool changed")
	}
	switch {
	case len(oldDecl.Tool) == 0:
		return append(changes, "request enabled")
	case len(newDecl.Tool) == 0:
		return append(changes, "request disabled")
	}
	if strings.TrimSpace(before.Prompt) != strings.TrimSpace(after.Prompt) {
		changes = append(changes, "prompt changed")
	}
	if !equalHostedJSON(oldDecl.Tool, newDecl.Tool) || !equalHostedJSON(oldDecl.Force, newDecl.Force) {
		changes = append(changes, "declaration changed")
	}
	if !slices.Equal(oldDecl.Include, newDecl.Include) || !maps.Equal(oldDecl.Headers, newDecl.Headers) {
		changes = append(changes, "request options changed")
	}
	if before.Description != after.Description || !equalHostedJSON(before.Parameters, after.Parameters) {
		changes = append(changes, "tool description or parameters changed")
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

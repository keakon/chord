package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestHostedCatalogRejectsNameCollisions(t *testing.T) {
	registry := NewRegistry()
	registry.Register(ReadTool{})
	for _, catalog := range []map[string]config.HostedToolConfig{
		{NameRead: {}}, {"shell": {}}, {"patch": {}}, {"mcp__sample__tool": {}}, {"sample": {}, " sample ": {}}, {"sample": {ImagePaths: []string{"result..image"}}},
	} {
		if err := ValidateHostedToolCatalog(catalog, registry); err == nil {
			t.Fatalf("catalog accepted: %+v", catalog)
		}
	}
	if tool, ok := registry.Get(NameRead); !ok {
		t.Fatal("read was removed")
	} else if _, ok := tool.(ReadTool); !ok {
		t.Fatalf("read replaced: %T", tool)
	}
	if err := ValidateHostedToolCatalog(map[string]config.HostedToolConfig{NameWebSearch: {}, "sample": {Declarations: map[string]config.HostedToolDeclarationConfig{config.ProviderTypeResponses: {Tool: map[string]any{"type": "sample_tool"}}}}}, registry); err != nil {
		t.Fatal(err)
	}
}

func TestHostedImageOutputAndArtifact(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	result, _ := json.Marshal(map[string]any{"output": map[string]string{"image": base64.StdEncoding.EncodeToString(encoded.Bytes())}, "text": strings.Repeat("a", 3000)})
	obs := &message.HostedObservation{Calls: []message.HostedCall{{Result: result}}, Items: []json.RawMessage{json.RawMessage(`{"type":"message","file_id":"file-1","filename":"sample.csv"}`)}}
	dir := t.TempDir()
	sink := &ImageCollector{}
	ctx := WithImageSink(artifactTestContext(context.Background(), dir), sink)
	output, err := (HostedTool{spec: HostedToolSpec{ImagePaths: []string{"output.image"}}}).renderResult(ctx, obs)
	if err != nil {
		t.Fatal(err)
	}
	if parts := sink.Drain(); len(parts) != 1 || parts[0].MimeType != "image/png" {
		t.Fatalf("parts = %+v", parts)
	}
	marker := hostedOutputArtifactPrefix
	start := strings.Index(output, marker)
	if start < 0 {
		t.Fatalf("missing artifact: %s", output)
	}
	notice := strings.TrimSpace(output[start+len(marker):])
	if strings.Contains(notice, "{") || strings.Contains(output, "size_bytes") {
		t.Fatal("artifact metadata leaked into the result")
	}
	fields := strings.Fields(notice)
	var artifactID, resultType string
	for _, field := range fields {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch key {
		case "artifact_id":
			artifactID = value
		case "result_type":
			resultType = value
		}
	}
	if artifactID == "" || resultType != "hosted_tool_output" {
		t.Fatalf("hosted notice = %q, want ResultRef ID and type", notice)
	}
	relPath, err := resultIDPath(artifactID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, relPath))
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]string{"artifact_id": artifactID, "result_type": resultType})
	if err != nil {
		t.Fatal(err)
	}
	readback, err := (ReadArtifactTool{}).Execute(ctx, args)
	if err != nil || !strings.Contains(readback, "sample.csv") {
		t.Fatalf("artifact reference cannot be read: %v, %s", err, readback)
	}
	var restored message.HostedObservation
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored.Calls[0].Result, result) || !strings.Contains(string(raw), "sample.csv") {
		t.Fatal("artifact lost full output")
	}
}

func TestHostedOutputCitationUsesVisibleArtifactReader(t *testing.T) {
	obs := &message.HostedObservation{
		Items: []json.RawMessage{json.RawMessage(`{"type":"message","content":"sample"}`)},
	}
	for _, tt := range []struct {
		name        string
		readerShown bool
	}{
		{name: "visible reader", readerShown: true},
		{name: "hidden reader"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			names := map[string]struct{}{}
			if tt.readerShown {
				names[NameReadArtifact] = struct{}{}
			}
			ctx := WithVisibleToolNames(WithSessionDir(context.Background(), dir), names)
			output, err := (HostedTool{}).renderResult(ctx, obs)
			if err != nil {
				t.Fatal(err)
			}
			start := strings.Index(output, hostedOutputArtifactPrefix)
			if start < 0 {
				t.Fatalf("missing artifact citation: %s", output)
			}
			citation := output[start+len(hostedOutputArtifactPrefix):]
			if tt.readerShown {
				if !strings.Contains(citation, "; read_artifact artifact_id=") || !strings.Contains(citation, "result_type=hosted_tool_output") || strings.Contains(citation, "artifacts/results/") || strings.Contains(citation, "expected_sha256") {
					t.Fatalf("visible reader citation omitted its ID/type or exposed a path: %s", citation)
				}
			} else if strings.Contains(citation, "read_artifact") {
				t.Fatalf("hidden reader citation named an unavailable tool: %s", citation)
			}
			if strings.Contains(citation, "artifacts/results/") {
				t.Fatalf("hosted citation exposed a ResultRef storage path: %q", citation)
			}
		})
	}
}

func TestHostedCitationsMapToSources(t *testing.T) {
	obs := &message.HostedObservation{Summary: "Sample fact", Calls: []message.HostedCall{{Result: json.RawMessage(`[{"url":"https://example.invalid/a","title":"A"}]`)}}, Items: []json.RawMessage{json.RawMessage(`{"type":"message","content":[{"type":"output_text","text":"Sample fact","annotations":[{"type":"url_citation","url":"https://example.invalid/a","title":"A","start_index":0,"end_index":6},{"type":"url_citation","url":"https://example.invalid/b","title":"B","start_index":7,"end_index":11}]}]}`)}}
	output := formatWebSearchObservation(obs)
	if !strings.Contains(output, "[1] Sample") || !strings.Contains(output, "[2] fact") || !strings.Contains(output, "[2] B") {
		t.Fatalf("output = %s", output)
	}
}

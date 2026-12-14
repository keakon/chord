package llm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/keakon/chord/internal/jsonx"
)

const (
	responsesWebsocketsBeta       = "responses_websockets=2026-02-06"
	responsesSteerCreateEventType = "response.create"
	responsesSteerEventType       = "response.steer"
)

func responsesSteerCredentialID(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

type responsesSteerCreateRequestShape responsesRequest

type responsesSteerCreateEvent struct {
	Type string `json:"type"`
	responsesSteerCreateRequestShape
	Stream     *bool `json:"stream,omitzero"`
	Background *bool `json:"background,omitzero"`
}

type responsesSteerEvent struct {
	Type               string `json:"type"`
	PreviousResponseID string `json:"previous_response_id"`
	Input              string `json:"input"`
}

func marshalResponsesSteerCreate(req *responsesRequest) ([]byte, error) {
	if req == nil {
		return nil, fmt.Errorf("responses steer create request is nil")
	}
	body := *req
	body.Type = ""
	body.Stream = false
	body.Generate = nil
	payload, err := jsonx.Marshal(responsesSteerCreateEvent{
		Type:                             responsesSteerCreateEventType,
		responsesSteerCreateRequestShape: responsesSteerCreateRequestShape(body),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal responses steer create event: %w", err)
	}
	return payload, nil
}

func marshalResponsesSteer(parentResponseID, input string) ([]byte, error) {
	if parentResponseID == "" {
		return nil, fmt.Errorf("responses steer parent response id is empty")
	}
	if input == "" {
		return nil, fmt.Errorf("responses steer input is empty")
	}
	payload, err := jsonx.Marshal(responsesSteerEvent{
		Type:               responsesSteerEventType,
		PreviousResponseID: parentResponseID,
		Input:              input,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal responses steer event: %w", err)
	}
	return payload, nil
}

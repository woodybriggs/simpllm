package formats

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseOpenAIStreamThinking(t *testing.T) {
	cases := map[string]string{
		"reasoning_content":           `{"choices":[{"index":0,"delta":{"content":null,"reasoning_content":"hmm"}}]}`,
		"reasoning":                   `{"choices":[{"index":0,"delta":{"reasoning":"hmm"}}]}`,
		"empty content with thinking": `{"choices":[{"index":0,"delta":{"content":"","reasoning_content":"hmm"}}]}`,
	}
	for name, data := range cases {
		ev, err := ParseOpenAIStreamChunk(json.RawMessage(data))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if ev.Type != StreamEventThinkingDelta || ev.Thinking != "hmm" {
			t.Errorf("%s: got type %q thinking %q", name, ev.Type, ev.Thinking)
		}
	}
}

func TestParseAnthropicStreamThinking(t *testing.T) {
	data := `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`
	ev, err := ParseAnthropicStreamEvent("content_block_delta", json.RawMessage(data))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != StreamEventThinkingDelta || ev.Thinking != "hmm" {
		t.Errorf("got type %q thinking %q", ev.Type, ev.Thinking)
	}
}

func TestParseGeminiStreamThinking(t *testing.T) {
	data := `{"candidates":[{"content":{"role":"model","parts":[{"text":"hmm","thought":true}]}}]}`
	ev, err := ParseGeminiStreamEvent(json.RawMessage(data))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != StreamEventThinkingDelta || ev.Thinking != "hmm" {
		t.Errorf("got type %q thinking %q", ev.Type, ev.Thinking)
	}
}

func TestFormatThinkingRoundTrips(t *testing.T) {
	ev := &StreamEvent{Type: StreamEventThinkingDelta, Thinking: "hmm"}

	oa := strings.TrimSpace(strings.TrimPrefix(FormatOpenAIStreamEvent(ev), "data: "))
	got, err := ParseOpenAIStreamChunk(json.RawMessage(oa))
	if err != nil || got.Type != StreamEventThinkingDelta || got.Thinking != "hmm" {
		t.Errorf("openai: %s → %+v, %v", oa, got, err)
	}

	an := FormatAnthropicStreamEvent(ev)
	_, data, _ := strings.Cut(strings.TrimSpace(an), "data: ")
	got, err = ParseAnthropicStreamEvent("content_block_delta", json.RawMessage(data))
	if err != nil || got.Type != StreamEventThinkingDelta || got.Thinking != "hmm" {
		t.Errorf("anthropic: %s → %+v, %v", an, got, err)
	}

	gm := strings.TrimSpace(strings.TrimPrefix(FormatGeminiStreamEvent(ev), "data: "))
	got, err = ParseGeminiStreamEvent(json.RawMessage(gm))
	if err != nil || got.Type != StreamEventThinkingDelta || got.Thinking != "hmm" {
		t.Errorf("gemini: %s → %+v, %v", gm, got, err)
	}
}

func TestOpenAIReasoningEffortRoundTrips(t *testing.T) {
	req, err := ParseOpenAIChat([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.ReasoningEffort != "high" {
		t.Fatalf("parsed effort %q", req.ReasoningEffort)
	}
	if out := string(FormatOpenAIChatRequest(req)); !strings.Contains(out, `"reasoning_effort":"high"`) {
		t.Errorf("formatted request lost reasoning_effort: %s", out)
	}
}

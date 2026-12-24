package quick

import (
	"testing"

	"quick2api/internal/chat"
)

// A client that names its MCP tools with dots (mcp_seats.aero_get_flights)
// is accepted now that the wire name is hashed into toolAlias; the model still
// sees a Quick-safe alias and a call decodes back to the caller's exact name.
func TestToolNameWithDotIsAccepted(t *testing.T) {
	registry, err := newToolRegistry([]chat.Tool{{Name: "mcp_seats.aero_get_flights"}})
	if err != nil {
		t.Fatalf("dot-qualified tool name was rejected: %v", err)
	}
	if len(registry.tools) != 1 || registry.tools[0].Name != "mcp_seats.aero_get_flights" {
		t.Fatalf("tool kept its caller name: %+v", registry.tools)
	}
	alias := toolAlias("mcp_seats.aero_get_flights")
	if !validToolName(alias) {
		t.Fatalf("alias %q is not a valid wire name", alias)
	}
	if _, ok := registry.aliases[alias]; !ok {
		t.Fatalf("alias %q was not registered", alias)
	}
	call, err := registry.decodeToolCall(alias, []byte(`{"q":"SFO"}`))
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if call.Name != "mcp_seats.aero_get_flights" {
		t.Fatalf("decoded tool name = %q, want the caller's dot name", call.Name)
	}
}

// A transcript replayed by a client may begin with an assistant turn (a
// resumed chat, a dropped preamble). Quick cannot store an assistant turn
// without a user turn before it, so the leading turn is skipped instead of
// refusing the import.
func TestHistorySkipsLeadingNonUserTurn(t *testing.T) {
	text := func(value string) chat.Block { return chat.Block{Type: "text", Text: value} }
	messages := []chat.Message{
		{Role: "assistant", Blocks: []chat.Block{text("welcome")}},
		{Role: "user", Blocks: []chat.Block{text("hello")}},
		{Role: "assistant", Blocks: []chat.Block{text("hi")}},
		{Role: "user", Blocks: []chat.Block{text("what next")}},
	}
	events, err := historyEvents(messages, "thread-1", "device-1")
	if err != nil {
		t.Fatalf("leading assistant turn blocked import: %v", err)
	}
	if got := eventKinds(events); got != "message_user,message_assistant_start,message_assistant_complete,message_user" {
		t.Fatalf("event kinds = %q", got)
	}
}

// A transcript that is only an assistant turn loses its leading turn, leaving
// an empty history: the caller's own current message still follows in the
// import, so the result is no events, not an error.
func TestHistoryOnlyAssistantTurnImportsNothing(t *testing.T) {
	text := chat.Block{Type: "text", Text: "orphan"}
	messages := []chat.Message{{Role: "assistant", Blocks: []chat.Block{text}}}
	events, err := historyEvents(messages, "thread-1", "device-1")
	if err != nil {
		t.Fatalf("only-assistant history was rejected: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("imported events = %s, want none", eventKinds(events))
	}
}

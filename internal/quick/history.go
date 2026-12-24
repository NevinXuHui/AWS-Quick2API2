package quick

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"quick2api/internal/chat"
	"quick2api/internal/prompts"
)

// historyEvents converts a completed conversation prefix into Quick's native
// session events.
//
// Quick's stored history is narrower than the client protocols: an assistant
// turn is text followed by tool calls, every call is answered by the next user
// turn, and that turn's tool results precede its text. A history outside that
// shape fails with an InvalidRequestError instead of being reordered or
// trimmed, because a reshaped transcript changes what the model believes
// happened. Two omissions are safe and kept: reasoning, whose signatures
// Quick cannot use, including reasoning a client replays as a leading
// <thinking> text block (see withoutReplayedThinking), and image bytes, which
// exist only for the current turn (tool-result images become "[image]";
// runTurn attaches the latest results' images to the continuation message).
// The model knows a tool call by the name of the device it ran on.
func historyEvents(messages []chat.Message, thread, device string) ([]map[string]any, error) {
	if thread == "" {
		return nil, fmt.Errorf("history import requires a session id")
	}
	return convertHistory(messages, thread, device)
}

// validateHistory applies historyEvents' checks without building events, so a
// caller can reject an unimportable history before it costs a connection.
func validateHistory(messages []chat.Message) error {
	_, err := convertHistory(messages, "", "")
	return err
}

// convertHistory builds the events for thread, naming tool calls after
// device; an empty thread only validates.
func convertHistory(messages []chat.Message, thread, device string) ([]map[string]any, error) {
	// A client may replay a transcript that opens with an assistant turn
	// (a resumed chat, a preamble the client dropped). Quick keeps no
	// assistant turn without a preceding user prompt, so such a leading
	// turn cannot be imported; skip it instead of refusing the whole
	// request, then let the remaining checks decide the rest.
	for len(messages) > 0 && messages[0].Role != "user" {
		messages = messages[1:]
	}
	build := thread != ""
	type call struct {
		messageID string
		wireName  string
	}
	pending := make(map[string]call)
	// order lists the current turn's calls in request order for error messages.
	var order []string
	unanswered := func() string {
		ids := make([]string, 0, len(pending))
		for _, id := range order {
			if _, ok := pending[id]; ok {
				ids = append(ids, fmt.Sprintf("%q", id))
			}
		}
		return strings.Join(ids, ", ")
	}
	var events []map[string]any
	if build {
		events = make([]map[string]any, 0, len(messages)*2)
	}
	push := func(kind, messageID string, data map[string]any) {
		if !build {
			return
		}
		seed := fmt.Sprintf("%d:%s:%s:%v", len(events), kind, messageID, data)
		events = append(events, map[string]any{
			"id":                     identity("evt", thread, seed),
			"type":                   kind,
			"session_id":             thread,
			"message_id":             messageID,
			"thread_id":              nil,
			"root_group_id":          nil,
			"server_sequence_number": nil,
			"data":                   data,
		})
	}

	for index, message := range messages {
		messageID := ""
		if build {
			messageID = historyMessageID(thread, index, message)
		}
		switch message.Role {
		case "user":
			text := ""
			results := 0
			images := 0
			for _, block := range message.Blocks {
				switch block.Type {
				case "text":
					if block.Text == "" {
						continue
					}
					if text != "" {
						text += "\n"
					}
					text += block.Text
				case "image":
					images++
				case "tool_result":
					if text != "" {
						return nil, invalidRequest(fmt.Sprintf("cannot import history: user text precedes tool_result %q in the same turn; Quick history places tool results before user text", block.ToolUseID))
					}
					previous, ok := pending[block.ToolUseID]
					if !ok {
						return nil, invalidRequest(fmt.Sprintf("cannot import history: tool_result %q does not answer a tool_use from the preceding assistant turn", block.ToolUseID))
					}
					delete(pending, block.ToolUseID)
					content := make([]map[string]any, 0, len(block.Content))
					fallback := ""
					for _, part := range block.Content {
						var text string
						switch part.Type {
						case "text":
							text = part.Text
						case "image":
							text = prompts.ToolResultImage
						default:
							return nil, invalidRequest(fmt.Sprintf("cannot import history: tool_result %q contains a %q block; Quick history holds only text and image tool output", block.ToolUseID, part.Type))
						}
						content = append(content, map[string]any{"text": text})
						fallback += text
					}
					if len(content) == 0 {
						content = []map[string]any{{"text": ""}}
					}
					status := "success"
					if block.IsError {
						status = "error"
					}
					push("tool_result", previous.messageID, map[string]any{
						"tool_use_id": block.ToolUseID,
						"tool_name":   previous.wireName,
						"result":      fallback,
						"status":      status,
					})
					push("tool_result_projection", previous.messageID, map[string]any{
						"tool_use_id": block.ToolUseID,
						"tool_name":   previous.wireName,
						"result":      fallback,
						"content":     content,
						"status":      status,
					})
					results++
				default:
					return nil, invalidRequest(fmt.Sprintf("cannot import history: unsupported user block %q", block.Type))
				}
			}
			if len(pending) > 0 {
				return nil, invalidRequest(fmt.Sprintf("cannot import history: tool_use %s has no tool_result in the following user turn", unanswered()))
			}
			if text == "" && results == 0 && images > 0 {
				text = prompts.ImageEarlier
			}
			if text != "" {
				push("message_user", messageID, map[string]any{"content": text, "attachments": []any{}})
			} else if results == 0 {
				return nil, invalidRequest("cannot import history: a user message has no text or tool results")
			}
		case "assistant":
			blocks := make([]chat.Block, 0, len(message.Blocks))
			for _, block := range message.Blocks {
				switch block.Type {
				case "thinking", "redacted_thinking", "image":
					// Reasoning signatures mean nothing to Quick, and an
					// assistant image cannot be replayed.
				case "text":
					if text := withoutReplayedThinking(block.Text); text != "" {
						block.Text = text
						blocks = append(blocks, block)
					}
				case "tool_use":
					blocks = append(blocks, block)
				default:
					return nil, invalidRequest(fmt.Sprintf("cannot import history: unsupported assistant block %q", block.Type))
				}
			}
			if len(blocks) == 0 {
				// Only reasoning: the turn told the model nothing to replay.
				continue
			}
			if len(pending) > 0 {
				return nil, invalidRequest(fmt.Sprintf("cannot import history: tool_use %s is followed by another assistant turn before its tool_result; Quick history places assistant text before tool calls", unanswered()))
			}
			order = order[:0]
			text := ""
			toolsStarted := false
			push("message_assistant_start", messageID, map[string]any{})
			for _, block := range blocks {
				if block.Type == "text" {
					if toolsStarted {
						return nil, invalidRequest("cannot import history: assistant text follows a tool_use in the same turn; Quick history places assistant text before tool calls")
					}
					text += block.Text
					continue
				}
				toolsStarted = true
				if block.ID == "" || block.Name == "" {
					return nil, invalidRequest("cannot import history: a tool_use is missing its id or name")
				}
				// Two calls sharing an id in one turn would collapse into one
				// pending call, pairing a single result with both. Reuse
				// across turns is unambiguous: each pair keeps its message.
				if _, ok := pending[block.ID]; ok {
					return nil, invalidRequest(fmt.Sprintf("cannot import history: tool_use id %q appears more than once in one assistant turn", block.ID))
				}
				arguments := map[string]any{}
				if len(block.Input) > 0 && string(block.Input) != "null" {
					if err := json.Unmarshal(block.Input, &arguments); err != nil {
						return nil, invalidRequest(fmt.Sprintf("cannot import history: tool_use %q input is not a JSON object", block.ID))
					}
				}
				wire := modelToolName(device, block.Name)
				push("tool_start", messageID, map[string]any{"tool_use_id": block.ID, "tool_name": wire})
				push("tool_arguments", messageID, map[string]any{"tool_use_id": block.ID, "arguments": arguments})
				pending[block.ID] = call{messageID: messageID, wireName: wire}
				order = append(order, block.ID)
			}
			if build {
				// A client may hold Quick markup it got before the filter knew
				// it; replayed, a leaked marker teaches the model to repeat it.
				text = filterClientText(text)
			}
			push("message_assistant_complete", messageID, map[string]any{"full_content": text})
		default:
			return nil, invalidRequest(fmt.Sprintf("cannot import history: unsupported role %q; only user and assistant turns can be imported", message.Role))
		}
	}
	if len(pending) > 0 {
		return nil, invalidRequest(fmt.Sprintf("cannot import history: tool_use %s has no tool_result; a fresh Quick session cannot resume another session's pending tool calls", unanswered()))
	}
	return events, nil
}

// withoutReplayedThinking drops a <thinking>…</thinking> block that opens an
// assistant text: the form some clients (omp 19.2) give reasoning they cannot
// send back as a reasoning item. With it in an imported assistant turn,
// Quick's content filter stops the reply; replays of filtered sessions pass
// once it is removed. Thinking tags anywhere else are the reply's own text.
func withoutReplayedThinking(text string) string {
	rest := strings.TrimLeft(text, " \t\r\n")
	if !strings.HasPrefix(rest, "<thinking>") {
		return text
	}
	end := strings.Index(rest, "</thinking>")
	if end < 0 {
		return text
	}
	return strings.TrimLeft(rest[end+len("</thinking>"):], " \t\r\n")
}

func identity(prefix, thread, value string) string {
	sum := sha256.Sum256([]byte(thread + "\x00" + value))
	return prefix + "-" + hex.EncodeToString(sum[:])[:32]
}

// historyMessageID is the message_id an imported message gets in Quick: an
// imported user message can be edited, which branches the session there.
func historyMessageID(thread string, index int, message chat.Message) string {
	encoded, _ := json.Marshal(message)
	return identity("msg", thread, fmt.Sprintf("%d:%s", index, encoded))
}

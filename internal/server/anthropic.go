package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"quick2api/internal/chat"
	"quick2api/internal/config"
	"quick2api/internal/models"
	"quick2api/internal/prompts"
	"quick2api/internal/quick"
)

// anthropicRequest is the tolerant view of an Anthropic Messages request.
// Sampling options Quick cannot honour are accepted and ignored.
type anthropicRequest struct {
	Model         string             `json:"model"`
	MaxTokens     int                `json:"max_tokens"`
	Messages      []anthropicMessage `json:"messages"`
	System        json.RawMessage    `json:"system"`
	Tools         []anthropicTool    `json:"tools"`
	ToolChoice    json.RawMessage    `json:"tool_choice"`
	Stream        bool               `json:"stream"`
	StopSequences []string           `json:"stop_sequences"`
	Thinking      json.RawMessage    `json:"thinking"`
	OutputConfig  json.RawMessage    `json:"output_config"`
	Temperature   json.RawMessage    `json:"temperature"`
	TopP          json.RawMessage    `json:"top_p"`
	TopK          json.RawMessage    `json:"top_k"`
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	// ClearAt on a system turn limits it to the turns before the next user
	// message (Claude Code's "next_user_message").
	ClearAt string `json:"clear_at"`
}

type anthropicTool struct {
	Type         string                 `json:"type"`
	Name         string                 `json:"name"`
	Description  string                 `json:"description"`
	InputSchema  json.RawMessage        `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control"`
}

// anthropicCacheControl is a block's cache_control: a prompt-cache
// breakpoint, cached for TTL ("5m" when it names none, or "1h").
type anthropicCacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl"`
}

// ttl is the breakpoint as chat.Block.Cache holds it, "" without one.
func (c *anthropicCacheControl) ttl() string {
	switch {
	case c == nil:
		return ""
	case c.TTL == "1h":
		return "1h"
	}
	return "5m"
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "Only POST is allowed.")
		return
	}
	var request anthropicRequest
	if err := decodeJSONBody(w, r, s.maxBody, &request); err != nil {
		writeAnthropicBodyError(w, err)
		return
	}
	converted, err := parseAnthropicRequest(request)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	target, ok := models.Resolve(request.Model, anthropicEffort(request))
	if !ok {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", fmt.Sprintf("Unsupported model %q.", request.Model))
		return
	}
	if !s.keyAllowsTarget(r, request.Model, target) {
		writeAnthropicError(w, http.StatusForbidden, "permission_error", modelNotAllowed(request.Model))
		return
	}
	modelEcho := target.RequestedModel
	if modelEcho == "" {
		modelEcho = request.Model
	}
	thinking := anthropicThinkingEnabled(request.Thinking)
	s.serveCompletion(w, r, completionOptions{
		protocol:  "anthropic",
		idPrefix:  "msg_",
		modelEcho: modelEcho,
		stream:    request.Stream,
		target:    target,
		request:   converted,
		stops:     request.StopSequences,
		newSink: func(out *sseWriter, id string, created int64, model string) turnSink {
			if request.Stream {
				return newMessagesStreamSink(out, id, model, thinking)
			}
			return newMessagesJSONSink(out.w, id, model, thinking)
		},
	})
}

// handleCountTokens estimates Anthropic's CountTokens operation. Quick's
// inspected proxy has no CountTokens endpoint, so the estimate prices the
// content the model will read and is flagged in a header. A key billed by the
// gateway's own count gets that count (internal/tokens), the one its requests
// are billed with; any other key, and a request /v1/messages would refuse,
// gets the byte estimate (tokencount.go).
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "Only POST is allowed.")
		return
	}
	body, err := readBody(w, r, s.maxBody)
	if err != nil {
		writeAnthropicBodyError(w, err)
		return
	}
	tokens := estimateInputTokens(body)
	if s.billingMode(requestKey(r.Context())) == config.BillingLocal {
		var request anthropicRequest
		if json.Unmarshal(body, &request) == nil {
			if converted, err := parseAnthropicRequest(request); err == nil {
				tokens = s.counter.Request(converted).Total()
			}
		}
	}
	w.Header().Set("x-quick2api-token-count", "estimated")
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": tokens})
}

func parseAnthropicRequest(request anthropicRequest) (chat.Request, error) {
	if len(request.Messages) == 0 {
		return chat.Request{}, fmt.Errorf("messages must be a non-empty array")
	}
	var parse anthropicParse
	messages, addedTools, images, err := anthropicMessages(request.Messages, &parse)
	if err != nil {
		return chat.Request{}, err
	}
	systemCache, systemMarks := anthropicSystemCache(request.System)
	out := chat.Request{
		Model:             strings.TrimSpace(request.Model),
		MaxTokens:         request.MaxTokens,
		System:            anthropicSystem(request.System),
		SystemCache:       systemCache,
		CacheMarks:        parse.cacheMarks + systemMarks,
		Choice:            anthropicToolChoice(request.ToolChoice),
		NoParallelTools:   anthropicNoParallel(request.ToolChoice),
		Images:            images,
		Directive:         anthropicFormatDirective(request.OutputConfig),
		ThinkingRequested: anthropicThinkingRequested(request),
	}
	seenTools := make(map[string]bool)
	for _, tools := range [][]anthropicTool{request.Tools, addedTools} {
		for _, tool := range tools {
			if tool.CacheControl != nil {
				out.CacheMarks++
			}
			if tool.Name == "" || seenTools[tool.Name] {
				continue
			}
			if tool.Type != "" && tool.Type != "custom" {
				// Quick's server-side tools (web search and friends) cannot be
				// executed by this client; leave them out.
				continue
			}
			seenTools[tool.Name] = true
			schema := tool.InputSchema
			if len(schema) == 0 || !json.Valid(schema) {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out.Tools = append(out.Tools, chat.Tool{Name: tool.Name, Description: tool.Description, Schema: schema, Cache: tool.CacheControl.ttl()})
		}
	}
	if len(out.Tools) == 0 && (out.Choice.Mode == chat.ChoiceRequired || out.Choice.Mode == chat.ChoiceNamed) {
		out.Choice = chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	if out.Choice.Mode == chat.ChoiceNone {
		out.Tools = nil
	}
	out.Messages = chat.Normalize(messages)
	if len(out.Messages) == 0 {
		return chat.Request{}, fmt.Errorf("messages must contain text, images or tool results")
	}
	return out, nil
}

// anthropicMessages converts the conversation and returns the images of the
// latest user turn plus tools announced inside it.
//
// Claude Code sends mid-conversation `system` turns. They become
// <system-reminder> text in the adjacent user turn, the form Claude Code used
// before system turns existed (folding follows QuickWay, MIT). Folding them
// into the system prompt instead would change it every turn and defeat
// session reuse.
func anthropicMessages(source []anthropicMessage, p *anthropicParse) ([]chat.Message, []anthropicTool, []chat.Image, error) {
	// laterUser[i]: a user turn follows message i.
	laterUser := make([]bool, len(source))
	seenUser := false
	for i := len(source) - 1; i >= 0; i-- {
		laterUser[i] = seenUser
		seenUser = seenUser || strings.EqualFold(strings.TrimSpace(source[i].Role), "user")
	}
	messages := make([]chat.Message, 0, len(source))
	var addedTools []anthropicTool
	var images []chat.Image
	// pending holds reminders from system turns that followed an assistant
	// turn; they open the next user turn, after its tool results.
	var pending []chat.Block
	for i, message := range source {
		role := strings.ToLower(strings.TrimSpace(message.Role))
		switch role {
		case "system":
			// Parsed even when dropped, to count its breakpoints.
			blocks, tools := anthropicSystemTurn(message.Content, p)
			if message.ClearAt == "next_user_message" && laterUser[i] {
				continue
			}
			addedTools = append(addedTools, tools...)
			if len(blocks) == 0 {
				continue
			}
			if n := len(messages); n > 0 && messages[n-1].Role == "user" {
				messages = append(messages, chat.Message{Role: "user", Blocks: blocks})
			} else {
				pending = append(pending, blocks...)
			}
			continue
		case "user", "assistant":
		default:
			return nil, nil, nil, fmt.Errorf("invalid message role %q", message.Role)
		}
		blocks, turnImages, thinking, err := anthropicBlocks(role, message.Content, p)
		if err != nil {
			return nil, nil, nil, err
		}
		if role == "assistant" {
			images = nil
			if len(blocks) > 0 {
				messages = append(messages, chat.Message{Role: role, Blocks: blocks, Thinking: thinking})
			}
			continue
		}
		images = turnImages
		if len(pending) > 0 {
			// tool_result blocks must stay first in a user turn; the split
			// parts merge back into one turn during normalization.
			at := 0
			for at < len(blocks) && blocks[at].Type == "tool_result" {
				at++
			}
			if at > 0 {
				messages = append(messages, chat.Message{Role: role, Blocks: blocks[:at]})
			}
			messages = append(messages, chat.Message{Role: role, Blocks: pending})
			blocks = blocks[at:]
			pending = nil
		}
		if len(blocks) > 0 {
			messages = append(messages, chat.Message{Role: role, Blocks: blocks})
		}
	}
	if len(pending) > 0 {
		messages = append(messages, chat.Message{Role: "user", Blocks: pending})
	}
	return messages, addedTools, images, nil
}

// anthropicParse is what converting a request's messages counts across
// them: the images and files so far, which name each by its position, and
// the cache_control breakpoints on their blocks (chat.Request.CacheMarks).
type anthropicParse struct {
	images     int
	cacheMarks int
}

// anthropicSystemTurn converts a mid-conversation system turn into reminder
// text and the tool definitions its tool_addition blocks announce. Tool
// removals and other first-party system blocks have no equivalent here; tools
// stay declared for the conversation.
func anthropicSystemTurn(raw json.RawMessage, p *anthropicParse) ([]chat.Block, []anthropicTool) {
	var blocks []json.RawMessage
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		encoded, _ := json.Marshal(map[string]string{"type": "text", "text": text})
		blocks = []json.RawMessage{encoded}
	} else if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, nil
	}
	var out []chat.Block
	var tools []anthropicTool
	for _, rawBlock := range blocks {
		var block struct {
			Type         string                 `json:"type"`
			Text         string                 `json:"text"`
			CacheControl *anthropicCacheControl `json:"cache_control"`
			Tool         struct {
				Definition anthropicTool `json:"definition"`
			} `json:"tool"`
		}
		if err := json.Unmarshal(rawBlock, &block); err != nil {
			continue
		}
		if block.CacheControl != nil {
			p.cacheMarks++
		}
		switch block.Type {
		case "text":
			// The run budget Claude Code appends after tool results is client
			// bookkeeping Quick cannot enforce, and it would change every turn.
			if strings.TrimSpace(block.Text) == "" || isClientTokenCounter(block.Text) {
				continue
			}
			out = append(out, chat.Block{Type: "text", Text: prompts.Reminder(block.Text)})
		case "tool_addition":
			if block.Tool.Definition.Name != "" {
				tools = append(tools, block.Tool.Definition)
			}
		}
	}
	return out, tools
}

func isClientTokenCounter(text string) bool {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "<total_tokens>") || !strings.HasSuffix(text, " tokens left</total_tokens>") {
		return false
	}
	count := strings.TrimSuffix(strings.TrimPrefix(text, "<total_tokens>"), " tokens left</total_tokens>")
	return count != "" && strings.Trim(count, "0123456789") == ""
}

// anthropicBillingHeader opens the system block Claude Code adds for
// Anthropic's billing. It means nothing to Quick, and when a long system
// prompt is staged into user-role parts Quick's prompt-attack check blocks
// the part that carries it (5 of 18 replays; 0 of 16 without it).
const anthropicBillingHeader = "x-anthropic-billing-header:"

func anthropicSystem(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" && !strings.HasPrefix(block.Text, anthropicBillingHeader) {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// anthropicSystemCache is the system prompt's breakpoint, the one on its
// last block that has one, and how many of its blocks have one. A system
// prompt given as a string has none.
func anthropicSystemCache(raw json.RawMessage) (ttl string, marks int) {
	var blocks []struct {
		CacheControl *anthropicCacheControl `json:"cache_control"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return "", 0
	}
	for _, block := range blocks {
		if block.CacheControl != nil {
			ttl = block.CacheControl.ttl()
			marks++
		}
	}
	return ttl, marks
}

// anthropicBlocks converts a message's content, and returns apart the text of
// the thinking blocks an assistant turn carries.
func anthropicBlocks(role string, raw json.RawMessage, p *anthropicParse) ([]chat.Block, []chat.Image, string, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if strings.TrimSpace(text) == "" {
			return nil, nil, "", nil
		}
		return []chat.Block{{Type: "text", Text: text}}, nil, "", nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, nil, "", fmt.Errorf("message content must be text or a block array")
	}
	var thinking strings.Builder
	out := make([]chat.Block, 0, len(blocks))
	var images []chat.Image
	for _, rawBlock := range blocks {
		var kind struct {
			Type         string                 `json:"type"`
			CacheControl *anthropicCacheControl `json:"cache_control"`
		}
		if err := json.Unmarshal(rawBlock, &kind); err != nil {
			continue
		}
		if kind.CacheControl != nil {
			p.cacheMarks++
		}
		appended := len(out)
		switch kind.Type {
		case "text":
			var block struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(rawBlock, &block); err != nil {
				continue
			}
			if block.Text != "" {
				out = append(out, chat.Block{Type: "text", Text: block.Text})
			}
		case "image":
			image, ok := anthropicImage(rawBlock, &p.images)
			if !ok {
				return nil, nil, "", chat.ErrUnreadableImage
			}
			images = append(images, image)
			out = append(out, chat.Block{Type: "image", Digest: chat.ImageDigest(image)})
		case "tool_use":
			if role != "assistant" {
				continue
			}
			var block struct {
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(rawBlock, &block); err != nil || block.ID == "" || block.Name == "" {
				continue
			}
			input := block.Input
			if len(input) == 0 || !json.Valid(input) {
				input = json.RawMessage("{}")
			}
			out = append(out, chat.Block{Type: "tool_use", ID: block.ID, Name: block.Name, Input: input})
		case "tool_result":
			if role != "user" {
				continue
			}
			var block struct {
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
				IsError   bool            `json:"is_error"`
			}
			if err := json.Unmarshal(rawBlock, &block); err != nil || block.ToolUseID == "" {
				continue
			}
			content := anthropicResultContent(block.Content, p)
			out = append(out, chat.Block{
				Type: "tool_result", ToolUseID: block.ToolUseID,
				IsError: block.IsError, Content: content,
			})
		case "thinking":
			// Reasoning is not replayable through Quick's transport, and the
			// signatures this gateway emits carry no upstream state. Only
			// billing counts it (chat.Message.Thinking).
			var block struct {
				Thinking string `json:"thinking"`
			}
			if role == "assistant" && json.Unmarshal(rawBlock, &block) == nil && block.Thinking != "" {
				if thinking.Len() > 0 {
					thinking.WriteByte('\n')
				}
				thinking.WriteString(block.Thinking)
			}
		case "redacted_thinking":
			// Encrypted reasoning: not replayable, but Claude still counts
			// it in the prompt whenever it is replayed back, the same as
			// any other thinking block. The plaintext is unknowable, so the
			// ciphertext stands in for it rather than counting nothing.
			var block struct {
				Data string `json:"data"`
			}
			if role == "assistant" && json.Unmarshal(rawBlock, &block) == nil && block.Data != "" {
				if thinking.Len() > 0 {
					thinking.WriteByte('\n')
				}
				thinking.WriteString(block.Data)
			}
		case "document":
			file, isFile, ok := anthropicFile(rawBlock, &p.images)
			switch {
			case !isFile:
				out = append(out, chat.Block{Type: "text", Text: anthropicDocumentText(rawBlock)})
			case !ok:
				return nil, nil, "", chat.ErrUnreadableFile
			default:
				images = append(images, file)
				out = append(out, chat.Block{Type: "image", Digest: chat.ImageDigest(file)})
			}
		case "search_result":
			if text := anthropicSearchResultText(rawBlock); text != "" {
				out = append(out, chat.Block{Type: "text", Text: text})
			}
		case "compaction":
			// The summary that replaces the turns before it; without it the
			// model would never see what was compacted.
			var block struct {
				Content string `json:"content"`
			}
			if err := json.Unmarshal(rawBlock, &block); err == nil && strings.TrimSpace(block.Content) != "" {
				out = append(out, chat.Block{Type: "text", Text: prompts.CompactionSummary(block.Content)})
			}
		case "server_tool_use", "mcp_tool_use":
			// Claude's own server-side tools (web search, code execution, an
			// MCP connector): no equivalent call this transport can replay.
			// Quick's history requires an assistant turn's text to precede
			// its tool calls (quick/history.go), so this cannot become a
			// trailing text block the way an unreadable image or document
			// does above — it would land after the turn's own tool_use
			// block and be rejected. Counted the same way reasoning is
			// (chat.Message.Thinking): outside the block order, billing-only.
			if role != "assistant" {
				continue
			}
			var block struct {
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			}
			if json.Unmarshal(rawBlock, &block) != nil || block.Name == "" {
				continue
			}
			input := block.Input
			if len(input) == 0 || !json.Valid(input) {
				input = json.RawMessage("{}")
			}
			if thinking.Len() > 0 {
				thinking.WriteByte('\n')
			}
			thinking.WriteString(prompts.ServerToolUse(block.Name, string(input)))
		case "container_upload":
			// Only references a file by id already known to Quick; no
			// billable content of its own to carry.
		default:
			// web_search_tool_result, code_execution_tool_result and its
			// bash and text_editor variants, mcp_tool_result, and any later
			// first-party extension this gateway does not parse by name yet.
			// Bill whatever plain text the block carries rather than
			// nothing, falling back to a placeholder when it carries none
			// this gateway can read (e.g. only encrypted_content). These
			// results ride along with their server_tool_use call in the same
			// assistant turn, so they are counted the same way, not as a
			// block (see the comment on server_tool_use above).
			if role != "assistant" {
				continue
			}
			text := anthropicServerToolResultText(rawBlock)
			if text == "" {
				text = prompts.ServerToolResultOmitted
			}
			if thinking.Len() > 0 {
				thinking.WriteByte('\n')
			}
			thinking.WriteString(text)
		}
		if len(out) > appended {
			out[len(out)-1].Cache = kind.CacheControl.ttl()
		}
	}
	return out, images, thinking.String(), nil
}

func anthropicImage(raw json.RawMessage, index *int) (chat.Image, bool) {
	var block struct {
		Source struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
			URL       string `json:"url"`
		} `json:"source"`
	}
	if err := json.Unmarshal(raw, &block); err != nil {
		return chat.Image{}, false
	}
	*index++
	switch block.Source.Type {
	case "base64":
		if block.Source.Data == "" {
			return chat.Image{}, false
		}
		data, err := base64.StdEncoding.DecodeString(block.Source.Data)
		if err != nil {
			return chat.Image{}, false
		}
		mimeType := block.Source.MediaType
		if mimeType == "" {
			mimeType = "image/png"
		}
		return chat.Image{Name: fmt.Sprintf("image-%d.png", *index), MimeType: mimeType, Data: data}, true
	case "url":
		if block.Source.URL == "" {
			return chat.Image{}, false
		}
		return chat.Image{Name: fmt.Sprintf("image-%d.png", *index), URL: block.Source.URL}, true
	default:
		return chat.Image{}, false
	}
}

// anthropicResultContent converts a tool_result's content. Images keep their
// source so the transport can upload them; other non-text blocks become a
// placeholder.
func anthropicResultContent(raw json.RawMessage, p *anthropicParse) []chat.Block {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []chat.Block{{Type: "text", Text: text}}
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	out := make([]chat.Block, 0, len(blocks))
	for _, rawBlock := range blocks {
		var block struct {
			Type         string                 `json:"type"`
			Text         string                 `json:"text"`
			CacheControl *anthropicCacheControl `json:"cache_control"`
		}
		if err := json.Unmarshal(rawBlock, &block); err != nil {
			continue
		}
		if block.CacheControl != nil {
			p.cacheMarks++
		}
		switch block.Type {
		case "text":
			out = append(out, chat.Block{Type: "text", Text: block.Text})
		case "image":
			if image, ok := anthropicImage(rawBlock, &p.images); ok {
				out = append(out, chat.Block{Type: "image", Digest: chat.ImageDigest(image), Image: &image})
				continue
			}
			out = append(out, chat.Block{Type: "text", Text: prompts.UnreadableImage})
		case "document":
			file, isFile, ok := anthropicFile(rawBlock, &p.images)
			switch {
			case !isFile:
				out = append(out, chat.Block{Type: "text", Text: anthropicDocumentText(rawBlock)})
			case !ok:
				out = append(out, chat.Block{Type: "text", Text: prompts.UnreadableDocument})
			default:
				out = append(out, chat.Block{Type: "image", Digest: chat.ImageDigest(file), Image: &file})
			}
		case "search_result":
			if text := anthropicSearchResultText(rawBlock); text != "" {
				out = append(out, chat.Block{Type: "text", Text: text})
			}
		default:
			out = append(out, chat.Block{Type: "text", Text: prompts.NonTextToolOutput})
		}
	}
	return out
}

// anthropicSearchResultText renders a search_result block (source, title and
// text content) as text, "" when it carries none.
func anthropicSearchResultText(raw json.RawMessage) string {
	var block struct {
		Source  string `json:"source"`
		Title   string `json:"title"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &block) != nil {
		return ""
	}
	var body []string
	for _, part := range block.Content {
		if part.Type == "text" && part.Text != "" {
			body = append(body, part.Text)
		}
	}
	if len(body) == 0 {
		return ""
	}
	// Adjacent text blocks are merged without a separator, and the rendering
	// ends on a line break so whatever follows stays apart from it.
	return prompts.SearchResult(block.Title, block.Source, strings.Join(body, "\n"))
}

// anthropicFile reads a document block whose source is base64 data or a URL
// into a file to upload. isFile is false for the other sources (plain text and
// text blocks), which anthropicDocumentText inlines.
func anthropicFile(raw json.RawMessage, index *int) (file chat.Image, isFile, ok bool) {
	var block struct {
		Title  string `json:"title"`
		Source struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
			URL       string `json:"url"`
		} `json:"source"`
	}
	if json.Unmarshal(raw, &block) != nil {
		return chat.Image{}, false, false
	}
	switch block.Source.Type {
	case "base64":
		*index++
		file, ok = chat.FileFromData(*index, block.Title, "data:"+block.Source.MediaType+";base64,"+block.Source.Data)
		return file, true, ok
	case "url":
		*index++
		file, ok = chat.FileFromURL(*index, block.Title, block.Source.URL)
		return file, true, ok
	}
	return chat.Image{}, false, false
}

// anthropicServerToolResultText renders a first-party server-tool result
// block (web_search_tool_result, code_execution_tool_result and its bash and
// text_editor variants, mcp_tool_result) as text, using only the plaintext
// fields Anthropic's own schema documents for these blocks: content items'
// "text", a web search result's "title" and "url", and a code-execution
// result's "stdout"/"stderr". Fields outside this list (e.g. a search
// result's encrypted_content, which is not plaintext) are never read, so
// nothing beyond what these known shapes carry can reach the prompt this way.
// "" when the block carries none of these fields this gateway recognizes.
func anthropicServerToolResultText(raw json.RawMessage) string {
	var block struct {
		Content json.RawMessage `json:"content"`
		Stdout  string          `json:"stdout"`
		Stderr  string          `json:"stderr"`
		Text    string          `json:"text"`
	}
	if json.Unmarshal(raw, &block) != nil {
		return ""
	}
	var parts []string
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	add(block.Text)
	add(block.Stdout)
	add(block.Stderr)
	if len(block.Content) > 0 {
		var asText string
		if json.Unmarshal(block.Content, &asText) == nil {
			add(asText)
		} else {
			var items []struct {
				Text   string `json:"text"`
				Title  string `json:"title"`
				URL    string `json:"url"`
				Stdout string `json:"stdout"`
				Stderr string `json:"stderr"`
			}
			if json.Unmarshal(block.Content, &items) == nil {
				for _, item := range items {
					add(item.Text)
					add(item.Stdout)
					add(item.Stderr)
					switch {
					case item.Title != "" && item.URL != "":
						parts = append(parts, item.Title+" ("+item.URL+")")
					case item.Title != "":
						add(item.Title)
					case item.URL != "":
						add(item.URL)
					}
				}
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n")
}

// anthropicDocumentText renders a document whose source is plain text or text
// blocks; any other source is a placeholder, as is a document the
// caller's request leaves without readable text.
func anthropicDocumentText(raw json.RawMessage) string {
	var block struct {
		Title  string `json:"title"`
		Source struct {
			Type    string          `json:"type"`
			Data    string          `json:"data"`
			Content json.RawMessage `json:"content"`
		} `json:"source"`
	}
	var text string
	if json.Unmarshal(raw, &block) == nil {
		switch block.Source.Type {
		case "text":
			text = block.Source.Data
		case "content":
			text = anthropicSystem(block.Source.Content)
		}
	}
	if strings.TrimSpace(text) == "" {
		return prompts.DocumentOmitted
	}
	if block.Title != "" {
		return prompts.DocumentTitled(block.Title, text)
	}
	return text
}

func anthropicToolChoice(raw json.RawMessage) chat.ToolChoice {
	if len(raw) == 0 || string(raw) == "null" {
		return chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	var choice struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &choice); err != nil {
		return chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	switch choice.Type {
	case "none":
		return chat.ToolChoice{Mode: chat.ChoiceNone}
	case "any":
		return chat.ToolChoice{Mode: chat.ChoiceRequired}
	case "tool":
		if choice.Name != "" {
			return chat.ToolChoice{Mode: chat.ChoiceNamed, Name: choice.Name}
		}
	}
	return chat.ToolChoice{Mode: chat.ChoiceAuto}
}

// anthropicNoParallel reads tool_choice.disable_parallel_tool_use, which any
// tool_choice type may carry.
func anthropicNoParallel(raw json.RawMessage) bool {
	var choice struct {
		DisableParallelToolUse bool `json:"disable_parallel_tool_use"`
	}
	return len(raw) > 0 && json.Unmarshal(raw, &choice) == nil && choice.DisableParallelToolUse
}

// anthropicFormatDirective turns output_config.format (structured outputs)
// into the prompt instruction the OpenAI and Responses routes use. Anthropic's
// format object has the Responses shape: {"type":"json_schema","schema":{...}}.
func anthropicFormatDirective(outputConfig json.RawMessage) string {
	var config struct {
		Format json.RawMessage `json:"format"`
	}
	if len(outputConfig) == 0 || json.Unmarshal(outputConfig, &config) != nil {
		return ""
	}
	return responsesFormatDirective(config.Format)
}

// anthropicThinkingRequested reports whether the client explicitly asked for
// thinking/reasoning, even when no valid budget made it into an effort value.
// The classifier uses it conservatively (e.g. adaptive/enabled without a
// legacy budget still counts as a reasoning request).
func anthropicThinkingRequested(request anthropicRequest) bool {
	if len(request.Thinking) > 0 {
		var thinking struct {
			Type         string `json:"type"`
			BudgetTokens int    `json:"budget_tokens"`
		}
		if err := json.Unmarshal(request.Thinking, &thinking); err != nil {
			return true
		}
		if thinking.BudgetTokens > 0 {
			return true
		}
		switch strings.ToLower(strings.TrimSpace(thinking.Type)) {
		case "", "disabled", "none", "off":
		default:
			return true
		}
	}
	if len(request.OutputConfig) > 0 {
		var cfg struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(request.OutputConfig, &cfg) == nil {
			if effort := strings.TrimSpace(cfg.Effort); effort != "" {
				norm, ok := models.NormalizeReasoningEffort(effort)
				if !ok || norm != "off" {
					return true
				}
			}
		}
	}
	return false
}

func anthropicEffort(request anthropicRequest) string {
	if len(request.OutputConfig) > 0 {
		var config struct {
			Effort string `json:"effort"`
		}
		if err := json.Unmarshal(request.OutputConfig, &config); err == nil && config.Effort != "" {
			if normalized, ok := models.NormalizeReasoningEffort(config.Effort); ok {
				return normalized
			}
		}
	}
	if len(request.Thinking) > 0 {
		var thinking struct {
			BudgetTokens int `json:"budget_tokens"`
		}
		if err := json.Unmarshal(request.Thinking, &thinking); err == nil && thinking.BudgetTokens > 0 {
			return models.BudgetToEffort(thinking.BudgetTokens)
		}
	}
	return ""
}

// unsignedReasoningMarker stands in for the thinking signature (Anthropic) and
// encrypted_content (Responses) that Quick never provides. Clients store and
// replay it verbatim; it is opaque base64 so their format checks pass, and
// replayed reasoning is dropped on input either way.
const unsignedReasoningMarker = "cXVpY2syYXBpOnVuc2lnbmVkLXJlYXNvbmluZzp2MQ=="

// anthropicThinkingEnabled reports whether the request asked to see thinking;
// clients that did not ask must not receive thinking blocks they cannot parse.
func anthropicThinkingEnabled(raw json.RawMessage) bool {
	var thinking struct {
		Type string `json:"type"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &thinking) != nil {
		return false
	}
	return thinking.Type == "enabled" || thinking.Type == "adaptive"
}

// messagesStreamSink renders Anthropic Messages SSE events.
type messagesStreamSink struct {
	out          *sseWriter
	id           string
	model        string
	thinking     bool
	message      bool
	textOpen     bool
	thinkingOpen bool
	index        int
	usage        *quick.TurnUsage
	stopSequence string
}

func newMessagesStreamSink(out *sseWriter, id, model string, thinking bool) *messagesStreamSink {
	return &messagesStreamSink{out: out, id: id, model: model, thinking: thinking}
}

func (m *messagesStreamSink) Emitted() bool { return m.out.emitted }

func (m *messagesStreamSink) startMessage() {
	if m.message {
		return
	}
	m.message = true
	m.out.event("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": m.id, "type": "message", "role": "assistant", "model": m.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})
}

func (m *messagesStreamSink) Text(delta string) {
	m.startMessage()
	m.closeThinking()
	if !m.textOpen {
		m.textOpen = true
		m.out.event("content_block_start", map[string]any{
			"type": "content_block_start", "index": m.index,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
	}
	m.out.event("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": m.index,
		"delta": map[string]any{"type": "text_delta", "text": delta},
	})
}

func (m *messagesStreamSink) Thinking(delta string) {
	if !m.thinking {
		return
	}
	m.startMessage()
	m.closeText()
	if !m.thinkingOpen {
		m.thinkingOpen = true
		m.out.event("content_block_start", map[string]any{
			"type": "content_block_start", "index": m.index,
			"content_block": map[string]any{"type": "thinking", "thinking": ""},
		})
	}
	m.out.event("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": m.index,
		"delta": map[string]any{"type": "thinking_delta", "thinking": delta},
	})
}

// closeThinking ends the open thinking block. Anthropic delivers a block's
// signature as its last delta, so it precedes the stop.
func (m *messagesStreamSink) closeThinking() {
	if !m.thinkingOpen {
		return
	}
	m.thinkingOpen = false
	m.out.event("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": m.index,
		"delta": map[string]any{"type": "signature_delta", "signature": unsignedReasoningMarker},
	})
	m.out.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": m.index})
	m.index++
}

func (m *messagesStreamSink) Tool(tool *quick.ToolUse) {
	if tool == nil {
		return
	}
	m.startMessage()
	m.closeThinking()
	m.closeText()
	index := m.index
	m.out.event("content_block_start", map[string]any{
		"type": "content_block_start", "index": index,
		"content_block": map[string]any{
			"type": "tool_use", "id": tool.ID, "name": tool.Name, "input": map[string]any{},
		},
	})
	m.out.event("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": index,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": string(tool.Input)},
	})
	m.out.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
	m.index++
}

func (m *messagesStreamSink) closeText() {
	if !m.textOpen {
		return
	}
	m.textOpen = false
	m.out.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": m.index})
	m.index++
}

func (m *messagesStreamSink) Usage(usage *quick.TurnUsage) { m.usage = usage }

func (m *messagesStreamSink) StopSequence(sequence string) { m.stopSequence = sequence }

func (m *messagesStreamSink) KeepAlive() { m.out.comment("keep-alive") }

func (m *messagesStreamSink) Finish(reason string) {
	m.startMessage()
	m.closeThinking()
	m.closeText()
	m.out.event("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": anthropicStopReason(reason), "stop_sequence": stopSequenceField(m.stopSequence)},
		"usage": anthropicUsage(m.usage),
	})
	m.out.event("message_stop", map[string]any{"type": "message_stop"})
}

func (m *messagesStreamSink) Fail(status int, code, message string) {
	if !m.out.started {
		writeAnthropicError(m.out.w, status, anthropicErrorType(status), message)
		return
	}
	m.out.event("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": anthropicErrorType(status), "message": message},
	})
}

// messagesJSONSink assembles one complete Messages response.
type messagesJSONSink struct {
	w        http.ResponseWriter
	id       string
	model    string
	thinking bool
	parts    replyParts
	usage    *quick.TurnUsage
	// stopSequence is the stop sequence that ended the reply, "" if none.
	stopSequence string
}

func newMessagesJSONSink(w http.ResponseWriter, id, model string, thinking bool) *messagesJSONSink {
	return &messagesJSONSink{w: w, id: id, model: model, thinking: thinking}
}

func (m *messagesJSONSink) Emitted() bool     { return false }
func (m *messagesJSONSink) Text(delta string) { m.parts.text("text", delta) }
func (m *messagesJSONSink) KeepAlive()        {}
func (m *messagesJSONSink) Usage(usage *quick.TurnUsage) {
	m.usage = usage
	if served := servedModel(usage); served != "" {
		m.model = served
	}
}

func (m *messagesJSONSink) StopSequence(sequence string) { m.stopSequence = sequence }

func (m *messagesJSONSink) Thinking(delta string) {
	if m.thinking {
		m.parts.text("thinking", delta)
	}
}

func (m *messagesJSONSink) Tool(tool *quick.ToolUse) {
	if tool != nil {
		m.parts.tool(*tool)
	}
}

func (m *messagesJSONSink) Finish(reason string) {
	content := make([]any, 0, len(m.parts))
	for _, part := range m.parts {
		switch part.kind {
		case "thinking":
			content = append(content, map[string]any{
				"type": "thinking", "thinking": part.buffer.String(), "signature": unsignedReasoningMarker,
			})
		case "text":
			content = append(content, map[string]any{"type": "text", "text": part.buffer.String()})
		case "tool":
			input := part.call.Input
			if len(input) == 0 {
				input = json.RawMessage("{}")
			}
			content = append(content, map[string]any{
				"type": "tool_use", "id": part.call.ID, "name": part.call.Name, "input": input,
			})
		}
	}
	writeJSON(m.w, http.StatusOK, map[string]any{
		"id": m.id, "type": "message", "role": "assistant", "model": m.model,
		"content":       content,
		"stop_reason":   anthropicStopReason(reason),
		"stop_sequence": stopSequenceField(m.stopSequence),
		"usage":         anthropicUsage(m.usage),
	})
}

func (m *messagesJSONSink) Fail(status int, code, message string) {
	writeAnthropicError(m.w, status, anthropicErrorType(status), message)
}

// replyParts keeps a non-streamed reply's text, thinking and tool calls in the
// order they arrived, so a JSON body matches what the stream would have shown.
type replyParts []*replyPart

type replyPart struct {
	kind   string // "text", "thinking" or "tool"
	buffer strings.Builder
	call   quick.ToolUse
}

// text appends a delta, extending the last part when it is of the same kind.
func (p *replyParts) text(kind, delta string) {
	if n := len(*p); n > 0 && (*p)[n-1].kind == kind {
		(*p)[n-1].buffer.WriteString(delta)
		return
	}
	part := &replyPart{kind: kind}
	part.buffer.WriteString(delta)
	*p = append(*p, part)
}

func (p *replyParts) tool(call quick.ToolUse) {
	*p = append(*p, &replyPart{kind: "tool", call: call})
}

// stopSequenceField is the stop_sequence value of a reply: the matched
// sequence, or null when the reply did not end on one.
func stopSequenceField(sequence string) any {
	if sequence == "" {
		return nil
	}
	return sequence
}

func anthropicStopReason(reason string) string {
	switch reason {
	case "tool_calls":
		return "tool_use"
	case "stop_sequence":
		return "stop_sequence"
	case "length":
		return "max_tokens"
	case "content_filter":
		return "refusal"
	default:
		return "end_turn"
	}
}

func anthropicUsage(usage *quick.TurnUsage) map[string]any {
	if usage == nil {
		return map[string]any{"input_tokens": 0, "output_tokens": 0}
	}
	// Anthropic's input_tokens excludes cached tokens; clients add the two
	// cache fields to it for the prompt total.
	report := map[string]any{
		"input_tokens":  usage.InputTokens,
		"output_tokens": usage.OutputTokens,
	}
	if usage.CacheReadTokens > 0 {
		report["cache_read_input_tokens"] = usage.CacheReadTokens
	}
	if usage.CacheWriteTokens > 0 {
		report["cache_creation_input_tokens"] = usage.CacheWriteTokens
	}
	if usage.CacheWrite1hTokens > 0 {
		// Anthropic's split of the write by time to live; an hour's write
		// costs more than five minutes'.
		report["cache_creation"] = map[string]any{
			"ephemeral_5m_input_tokens": usage.CacheWriteTokens - usage.CacheWrite1hTokens,
			"ephemeral_1h_input_tokens": usage.CacheWrite1hTokens,
		}
	}
	return report
}

func anthropicErrorType(status int) string {
	switch {
	case status == http.StatusBadRequest:
		return "invalid_request_error"
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large"
	default:
		return "api_error"
	}
}

func writeAnthropicError(w http.ResponseWriter, status int, kind, message string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": kind, "message": message},
	})
}

// writeAnthropicBodyError answers an unreadable or oversized request body in
// Anthropic's error shape; an oversized one is a 413 request_too_large.
func writeAnthropicBodyError(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeAnthropicError(w, http.StatusRequestEntityTooLarge, "request_too_large", err.Error())
		return
	}
	writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
}

package quick

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"quick2api/internal/chat"
	"quick2api/internal/prompts"
)

// maxToolDescription is Quick's hard limit on putOutpost descriptions. Longer
// documentation moves into the system prompt so nothing is silently lost.
const maxToolDescription = 8192

// connectorName is the MCP connector this client registers on each virtual
// device; permission requests for any other connector are denied.
const connectorName = "mcp__client_tools"

// legacyConnectorName is the connector earlier versions registered. Device
// records that still carry it are recognized as the gateway's own so the
// cleanup can remove them.
const legacyConnectorName = "mcp__quick2api"

// deviceDisplayName is the neutral prefix for a conversation's virtual
// device. Each conversation adds a hash of its thread: Quick keeps device
// records after sessions end, and records that share one display name (and
// therefore identical model tool names) make the client-tool skill preload
// fail far more often on a busy account.
const deviceDisplayName = "device"

// preloadedSkills names the skill Quick groups this connector's tools under:
// the connector name without its "mcp__" prefix. Until the skill is loaded
// the model's first call to a device tool fails with "Unknown tool" and it
// must call load_skill; in a fresh or imported session it often gives up
// instead and replies with text (docs/internal/preload-skills-experiment.md).
var preloadedSkills = []string{strings.TrimPrefix(connectorName, "mcp__")}

const (
	// preloadRetries is how many times one request is retried after a first
	// turn that started without the client tools; its next miss fails the
	// request for good (a retry costs a full history import).
	preloadRetries = 3
	// requestMissTTL is how long a request's miss count is kept.
	requestMissTTL = 15 * time.Minute
)

// requestMisses is the count of misses of one request.
type requestMisses struct {
	n  int
	at time.Time
}

// noteRequestMiss counts a miss against the request and returns its total.
func (m *Manager) noteRequestMiss(id string) int {
	m.preloadReqMu.Lock()
	defer m.preloadReqMu.Unlock()
	now := time.Now()
	if m.preloadByReq == nil {
		m.preloadByReq = make(map[string]*requestMisses)
	}
	for key, entry := range m.preloadByReq {
		if now.Sub(entry.at) > requestMissTTL {
			delete(m.preloadByReq, key)
		}
	}
	entry := m.preloadByReq[id]
	if entry == nil {
		entry = &requestMisses{}
		m.preloadByReq[id] = entry
	}
	entry.n++
	entry.at = now
	return entry.n
}

// startPreloadWatch arms the preload check for a session's first turn, the
// one whose preload_skills Quick acts on: a fresh or imported session that
// has client tools. Quick confirms with aqe_preload_complete before the model
// starts and sends no confirmation for a session whose preload failed
// (docs/internal/preload-miss-investigation.md), so a model reply that starts first is
// a miss. The check never stands down: a reply let through without the tools
// is a text-only "tools unavailable" answer that clients take as final. On
// 2026-12-02 the old global stand-down (20 misses in a row, counted per
// attempt) let 72 of them through as 200s within half an hour.
func (c *conversation) startPreloadWatch() {
	c.preloadPending = c.turns == 0 && (c.origin == "new" || c.origin == "import") &&
		c.registry != nil && !c.registry.empty()
}

// checkPreload follows a watched first turn's frames. It fails the turn when
// the model starts before Quick confirmed the skill or Quick reports the
// preload failed: the model would see no client tools, call them as unknown
// tools and answer in text that it cannot reach them.
func (c *conversation) checkPreload(event inbound) error {
	if !c.preloadPending {
		return nil
	}
	switch event.kind {
	case "aqe_preload_complete":
		if name, _ := event.payload["skill_name"].(string); name != "" && name != preloadedSkills[0] {
			return nil
		}
		c.preloadPending = false
		if ok, _ := event.payload["success"].(bool); ok {
			c.mgr.store.NotePreload(c.acct.ID, true)
			return nil
		}
		return c.preloadMissed("Quick could not load the client tools for this session", event)
	case "text_delta", "thinking_delta", "tool_start", "tool_call", "text_complete", "message_complete":
		c.preloadPending = false
		return c.preloadMissed("Quick started the reply before loading the client tools for this session", event)
	}
	return nil
}

// preloadMissed fails a first turn without confirmed client tools: retryably
// for the first preloadRetries misses of a request, then for good. The
// session is not pooled (a failed turn closes it). The log line names the
// frames the turn saw and, for a failed confirmation, Quick's own payload
// (the reply's text is not logged).
func (c *conversation) preloadMissed(message string, event inbound) error {
	id, _ := c.req.Load().(string)
	misses := c.mgr.noteRequestMiss(id)
	c.mgr.store.NotePreload(c.acct.ID, false)
	detail := event.kind
	if event.kind == "aqe_preload_complete" {
		if raw, err := json.Marshal(event.payload); err == nil {
			detail += " " + truncate(string(raw), 400)
		}
	}
	log.Printf("[quick-ws] client tools not confirmed %s miss=%d frame=%s trail=%s",
		c.logTag(), misses, detail, strings.Join(c.trailText(), ","))
	if misses > preloadRetries {
		return skillPreloadGaveUp(message, preloadRetries)
	}
	return skillPreloadMissing(message)
}

// toolAlias is the stable wire name Quick registers for a caller tool. The
// original name is restored on every tool_call, so clients keep their own
// naming even when it is not a valid Quick identifier.
func toolAlias(name string) string {
	digest := sha256.Sum256([]byte(name))
	slug := make([]byte, 0, 24)
	for _, r := range name {
		if len(slug) == 24 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			slug = append(slug, byte(r))
		default:
			slug = append(slug, '_')
		}
	}
	return fmt.Sprintf("tool__%s_%s", hex.EncodeToString(digest[:])[:16], slug)
}

// outpostName is the display name of a conversation's virtual device. It is
// derived from the thread so an imported history and the live session agree,
// and stays unique among the account's recent device records.
func outpostName(thread string) string {
	digest := sha256.Sum256([]byte(thread))
	return deviceDisplayName + " " + hex.EncodeToString(digest[:])[:16]
}

// modelToolName is the name the model sees: device prefix plus wire alias,
// capped at Bedrock's 64-character tool-name limit.
func modelToolName(device, name string) string {
	prefix := strings.ReplaceAll(device, " ", "_")
	raw := prefix + "_" + toolAlias(name)
	if len(raw) <= 64 {
		return raw
	}
	digest := sha256.Sum256([]byte(raw))
	return "t_" + hex.EncodeToString(digest[:])[:8] + "_" + raw[len(raw)-53:]
}

type toolRegistry struct {
	tools   []chat.Tool
	aliases map[string]chat.Tool // wire alias -> tool
}

func newToolRegistry(tools []chat.Tool) (*toolRegistry, error) {
	registry := &toolRegistry{aliases: make(map[string]chat.Tool, len(tools))}
	seenAlias := make(map[string]bool, len(tools))
	seenName := make(map[string]bool, len(tools))
	for _, tool := range tools {
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			continue
		}
		if len(name) > 128 || !validToolName(name) {
			return nil, invalidRequest(fmt.Sprintf("invalid tool name %q; use letters, digits, underscore, hyphen or dot", name))
		}
		if seenName[name] {
			return nil, invalidRequest(fmt.Sprintf("duplicate tool name %q", name))
		}
		seenName[name] = true
		alias := toolAlias(name)
		if seenAlias[alias] {
			return nil, invalidRequest(fmt.Sprintf("tool alias collision for %q", name))
		}
		seenAlias[alias] = true
		schema := tool.Schema
		if len(schema) == 0 || string(schema) == "null" || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		entry := chat.Tool{Name: name, Description: tool.Description, Schema: schema}
		registry.tools = append(registry.tools, entry)
		registry.aliases[alias] = entry
	}
	return registry, nil
}

func validToolName(name string) bool {
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}

func (r *toolRegistry) empty() bool { return len(r.tools) == 0 }

// fingerprint identifies the registered capability; empty for no tools so an
// unregistered toolless conversation never calls putOutpost.
func (r *toolRegistry) fingerprint() string {
	if r.empty() {
		return ""
	}
	encoded, err := json.Marshal(r.capability())
	if err != nil {
		// Schemas are validated JSON, so this is unreachable; never skip a
		// registration on an unknown toolset.
		return NewUUID()
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

// capability is the putOutpost capability describing the caller's tools.
func (r *toolRegistry) capability() map[string]any {
	tools := make([]map[string]any, 0, len(r.tools))
	for _, tool := range r.tools {
		description, _ := toolDescription(tool)
		tools = append(tools, map[string]any{
			"name":        toolAlias(tool.Name),
			"description": description,
			"inputSchema": json.RawMessage(tool.Schema),
			"isReadTool":  false,
		})
	}
	return map[string]any{
		"name":        connectorName,
		"description": "Tools provided by the connected client",
		"tools":       tools,
	}
}

// toolDescription splits a tool's description at maxToolDescription: what
// its tool definition carries, ending in a pointer to the rest when it was
// cut, and the rest, which the tool routing prompt carries.
func toolDescription(tool chat.Tool) (definition, rest string) {
	description := "Client tool: " + tool.Name
	if tool.Description != "" {
		description += "\n" + tool.Description
	}
	if len(description) <= maxToolDescription {
		return description, ""
	}
	head := truncateBytes(description, maxToolDescription-len(prompts.ToolDescriptionCut))
	return head + prompts.ToolDescriptionCut, description[len(head):]
}

// routingInstructions tell the cloud agent that this conversation's tools are
// executed by the API client, not by Quick's own workspace tools, and carry
// the descriptions too long for their tool definitions.
func (r *toolRegistry) routingInstructions(outpostID, device string) string {
	if r.empty() {
		return ""
	}
	var b strings.Builder
	b.WriteString(prompts.ToolRouting(outpostID, device))
	for _, tool := range r.tools {
		b.WriteString(prompts.ToolRoutingEntry(tool.Name, modelToolName(device, tool.Name), toolAlias(tool.Name)))
	}
	for _, tool := range r.tools {
		if _, rest := toolDescription(tool); rest != "" {
			b.WriteString(prompts.ToolDescriptionRest(tool.Name, modelToolName(device, tool.Name), rest))
		}
	}
	return b.String()
}

func truncateBytes(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !isRuneBoundary(value, cut) {
		cut--
	}
	return value[:cut]
}

func isRuneBoundary(value string, index int) bool {
	return index >= len(value) || value[index]&0xC0 != 0x80
}

// decodeToolCall maps a cloud tool_call back to the caller's tool name and
// arguments. Quick wraps MCP dispatch in a `params` envelope that may itself
// carry a protocol envelope; only the caller's arguments survive.
func (r *toolRegistry) decodeToolCall(cloudName string, arguments json.RawMessage) (chat.Block, error) {
	name := cloudName
	if tool, ok := r.aliases[cloudName]; ok {
		name = tool.Name
	} else {
		// The model may echo the device-prefixed name instead of the alias.
		for alias, tool := range r.aliases {
			if strings.HasSuffix(cloudName, "_"+alias) {
				name = tool.Name
				break
			}
		}
	}
	if name == cloudName && !r.hasName(cloudName) {
		return chat.Block{}, fmt.Errorf("Quick cloud requested an unregistered tool %q", cloudName)
	}
	input, err := unwrapArguments(name, cloudName, arguments)
	if err != nil {
		return chat.Block{}, err
	}
	return chat.Block{Type: "tool_use", Name: name, Input: input}, nil
}

func (r *toolRegistry) hasName(name string) bool {
	for _, tool := range r.tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func (r *toolRegistry) hasAlias(alias string) bool {
	_, ok := r.aliases[alias]
	return ok
}

func unwrapArguments(name, cloudName string, raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage("{}"), nil
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, fmt.Errorf("Quick cloud tool arguments are not a JSON object")
	}
	params, ok := object["params"]
	if !ok {
		encoded, err := json.Marshal(object)
		if err != nil {
			return nil, err
		}
		return encoded, nil
	}
	if len(object) != 1 {
		return nil, fmt.Errorf("Quick params wrapper contains unexpected fields")
	}
	inner, ok := params.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Quick params wrapper is not an object")
	}
	_, hasName := inner["name"]
	_, hasArguments := inner["arguments"]
	_, hasMeta := inner["_quickwork"]
	if hasName && hasArguments || hasMeta {
		for key := range inner {
			if key != "name" && key != "arguments" && key != "_quickwork" {
				return nil, fmt.Errorf("Quick MCP dispatch envelope contains unexpected field %q", key)
			}
		}
		if got, _ := inner["name"].(string); got != cloudName && got != name {
			return nil, fmt.Errorf("Quick MCP dispatch envelope does not match the registered tool")
		}
		if meta, ok := inner["_quickwork"].(map[string]any); ok {
			if version, ok := meta["result_transport_version"]; ok {
				number, _ := version.(float64)
				if number != 1 {
					return nil, fmt.Errorf("unsupported Quick MCP result transport version")
				}
			}
		}
		actual, ok := inner["arguments"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("Quick MCP tool arguments are not an object")
		}
		encoded, err := json.Marshal(actual)
		if err != nil {
			return nil, err
		}
		return encoded, nil
	}
	encoded, err := json.Marshal(inner)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

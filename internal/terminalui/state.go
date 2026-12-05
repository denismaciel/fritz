package terminalui

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"fritz/internal/agent"
	"fritz/internal/tool"
)

type ItemKind string

const (
	ItemUser      ItemKind = "user"
	ItemAssistant ItemKind = "assistant"
	ItemReasoning ItemKind = "reasoning"
	ItemTool      ItemKind = "tool"
	ItemStatus    ItemKind = "status"
)

type Item struct {
	ID            string
	Kind          ItemKind
	Title         string
	Text          string
	Preview       string
	PreviewIsDiff bool
	Error         string
	Done          bool
}

type State struct {
	Items []Item
	index map[string]int
}

func NewState() State {
	return State{index: map[string]int{}}
}

func (s State) AddUserPrompt(text string) State {
	return s.AddUserPromptWithImages(text, nil)
}

func (s State) AddUserPromptWithImages(text string, images []tool.ContentPart) State {
	next := s.clone()
	if len(images) > 0 {
		labels := make([]string, 0, len(images))
		for i, image := range images {
			labels = append(labels, fmt.Sprintf("[Image #%d] %s", i+1, image.MIMEType))
		}
		if text != "" {
			text += "\n"
		}
		text += strings.Join(labels, "\n")
	}
	next.append(Item{
		ID:   fmt.Sprintf("user-%03d", len(next.Items)+1),
		Kind: ItemUser,
		Text: text,
		Done: true,
	})
	return next
}

func (s State) Apply(event agent.Event) State {
	next := s.clone()
	switch event.Kind {
	case agent.EventReasoningStarted:
		next.startOrAppendBlock(event.MessageID, ItemReasoning, "reasoning")
	case agent.EventReasoningDelta:
		next.appendBlockDelta(event.MessageID, ItemReasoning, "reasoning", event.TextDelta)
	case agent.EventReasoningCompleted:
		next.completeBlock(event.MessageID, ItemReasoning, "")
	case agent.EventTextDelta:
		next.appendBlockDelta(event.MessageID, ItemAssistant, "", event.TextDelta)
	case agent.EventMessageCompleted:
		text := ""
		if event.Message != nil {
			text = event.Message.Text()
		}
		next.completeBlock(event.MessageID, ItemAssistant, text)
	case agent.EventToolCallStarted:
		next.closeOpenTailBlock()
		callID := toolCallID(event, len(next.Items)+1)
		item := next.item(callID, ItemTool)
		item.Title = renderToolTitle(event.ToolCall)
		next.upsert(item)
	case agent.EventToolCallCompleted:
		next.closeOpenTailBlock()
		callID := toolCallID(event, len(next.Items)+1)
		item := next.item(callID, ItemTool)
		item.Title = renderToolTitle(event.ToolCall)
		if event.ToolResult != nil {
			item.Text = event.ToolResult.Text()
			item.Preview, item.PreviewIsDiff = previewToolResult(*event.ToolResult)
			if event.ToolResult.IsError {
				item.Error = event.ToolResult.Text()
			}
		}
		item.Done = true
		next.upsert(item)
	case agent.EventRunFailed, agent.EventRunCanceled:
		next.closeOpenTailBlock()
		statusID := event.ID
		if statusID == "" {
			statusID = fmt.Sprintf("status-%03d", len(next.Items)+1)
		}
		text := event.Error
		if text == "" && event.Kind == agent.EventRunCanceled {
			text = "canceled"
		}
		next.append(Item{
			ID:    statusID,
			Kind:  ItemStatus,
			Title: "error",
			Text:  text,
			Done:  true,
			Error: text,
		})
	}
	return next
}

func (s State) Lines() []string {
	lines := make([]string, 0, len(s.Items)*2)
	for _, item := range s.Items {
		switch item.Kind {
		case ItemUser:
			lines = append(lines, "> "+item.Text)
		case ItemAssistant:
			lines = append(lines, item.Text)
		case ItemReasoning:
			lines = append(lines, "[reasoning] "+item.Text)
		case ItemTool:
			line := "[tool] " + item.Title
			if item.Preview != "" {
				line += " => " + item.Preview
			}
			lines = append(lines, line)
		case ItemStatus:
			lines = append(lines, "[error] "+item.Text)
		}
	}
	return lines
}

func (s State) clone() State {
	next := State{
		Items: append([]Item(nil), s.Items...),
		index: map[string]int{},
	}
	for key, value := range s.index {
		next.index[key] = value
	}
	return next
}

func (s *State) append(item Item) {
	s.index[item.ID] = len(s.Items)
	s.Items = append(s.Items, item)
}

func (s *State) upsert(item Item) {
	if idx, ok := s.index[item.ID]; ok {
		s.Items[idx] = item
		return
	}
	s.append(item)
}

func (s *State) item(id string, kind ItemKind) Item {
	if idx, ok := s.index[id]; ok {
		return s.Items[idx]
	}
	return Item{ID: id, Kind: kind}
}

func blockKey(kind ItemKind, messageID string) string {
	return string(kind) + ":" + messageID
}

func (s *State) newBlockID(kind ItemKind, messageID string) string {
	base := messageID
	if base == "" {
		base = fmt.Sprintf("%s-%03d", kind, len(s.Items)+1)
	}
	if _, exists := s.index[base]; !exists {
		return base
	}
	return fmt.Sprintf("%s#%d", base, len(s.Items)+1)
}

func (s *State) activeTailBlock(messageID string, kind ItemKind) (int, bool) {
	if len(s.Items) == 0 {
		return -1, false
	}
	tail := len(s.Items) - 1
	item := s.Items[tail]
	if item.Kind != kind || item.Done {
		return -1, false
	}
	if messageID == "" {
		return tail, true
	}
	if idx, ok := s.index[blockKey(kind, messageID)]; ok && idx == tail {
		return tail, true
	}
	return -1, false
}

func (s *State) startOrAppendBlock(messageID string, kind ItemKind, title string) {
	if _, ok := s.activeTailBlock(messageID, kind); ok {
		return
	}
	item := Item{
		ID:    s.newBlockID(kind, messageID),
		Kind:  kind,
		Title: title,
	}
	s.append(item)
	if messageID != "" {
		s.index[blockKey(kind, messageID)] = len(s.Items) - 1
	}
}

func (s *State) appendBlockDelta(messageID string, kind ItemKind, title string, delta string) {
	if idx, ok := s.activeTailBlock(messageID, kind); ok {
		s.Items[idx].Text += delta
		return
	}
	item := Item{
		ID:    s.newBlockID(kind, messageID),
		Kind:  kind,
		Title: title,
		Text:  delta,
	}
	s.append(item)
	if messageID != "" {
		s.index[blockKey(kind, messageID)] = len(s.Items) - 1
	}
}

func (s *State) completeBlock(messageID string, kind ItemKind, fallbackText string) {
	if idx, ok := s.activeTailBlock(messageID, kind); ok {
		if s.Items[idx].Text == "" && fallbackText != "" {
			s.Items[idx].Text = fallbackText
		}
		s.Items[idx].Done = true
		return
	}
	if fallbackText != "" {
		item := Item{
			ID:   s.newBlockID(kind, messageID),
			Kind: kind,
			Text: fallbackText,
			Done: true,
		}
		s.append(item)
		if messageID != "" {
			s.index[blockKey(kind, messageID)] = len(s.Items) - 1
		}
		return
	}
	if messageID != "" {
		if idx, ok := s.index[blockKey(kind, messageID)]; ok && idx < len(s.Items) && s.Items[idx].Kind == kind {
			s.Items[idx].Done = true
		}
	}
}

func (s *State) closeOpenTailBlock() {
	if len(s.Items) == 0 {
		return
	}
	tail := &s.Items[len(s.Items)-1]
	if (tail.Kind == ItemAssistant || tail.Kind == ItemReasoning) && !tail.Done {
		tail.Done = true
	}
}

func toolCallID(event agent.Event, seq int) string {
	if event.ToolCall != nil && event.ToolCall.ID != "" {
		return event.ToolCall.ID
	}
	if event.MessageID != "" {
		return event.MessageID
	}
	if event.ID != "" {
		return event.ID
	}
	return fmt.Sprintf("tool-%03d", seq)
}

func renderToolTitle(call *tool.Call) string {
	if call == nil {
		return "tool"
	}
	if len(call.Args) == 0 {
		return call.Name
	}
	keys := make([]string, 0, len(call.Args))
	for key := range call.Args {
		if shouldHideToolArg(call.Name, key) {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return call.Name
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		value, _ := json.Marshal(call.Args[key])
		parts = append(parts, fmt.Sprintf("%s=%s", key, string(value)))
	}
	return fmt.Sprintf("%s %s", call.Name, strings.Join(parts, " "))
}

func shouldHideToolArg(toolName string, argName string) bool {
	switch toolName {
	case "edit":
		return argName == "edits"
	case "write":
		return argName == "content"
	default:
		return false
	}
}

func previewToolResult(result tool.Result) (string, bool) {
	if diff := toolDiffPreview(result); diff != "" {
		return diff, true
	}
	text := strings.TrimSpace(result.Text())
	if text == "" {
		if len(result.Parts) > 0 {
			return fmt.Sprintf("%d part(s)", len(result.Parts)), false
		}
		return "", false
	}
	const maxPreview = 160
	runes := []rune(text)
	if len(runes) <= maxPreview {
		return text, false
	}
	return string(runes[:maxPreview]) + "...", false
}

func toolDiffPreview(result tool.Result) string {
	switch result.Name {
	case "edit":
		return extractDiff(result.Details)
	case "write":
		return extractDiff(result.Details)
	default:
		return ""
	}
}

func extractDiff(details any) string {
	switch details := details.(type) {
	case tool.EditResultDetails:
		return strings.TrimSpace(details.Diff)
	case *tool.EditResultDetails:
		if details == nil {
			return ""
		}
		return strings.TrimSpace(details.Diff)
	case tool.WriteResultDetails:
		return strings.TrimSpace(details.Diff)
	case *tool.WriteResultDetails:
		if details == nil {
			return ""
		}
		return strings.TrimSpace(details.Diff)
	case map[string]any:
		diff, _ := details["diff"].(string)
		return strings.TrimSpace(diff)
	default:
		return ""
	}
}

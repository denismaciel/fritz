package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"fritz/internal/chat"
	"fritz/internal/config"
	"fritz/internal/model"
	"fritz/internal/prompt"
	"fritz/internal/redact"
	"fritz/internal/tool"
)

type CompactionPreparation struct {
	FirstKeptEntryID string
	DroppedTurns     chat.Transcript
	KeptTurns        chat.Transcript
	MessagesBefore   int
}

type compactionPlanDetail struct {
	prep           CompactionPreparation
	cutMsgIdx      int
	priorSummaries []string
}

type compactOptions struct {
	keepTurns          int
	targetTokens       int
	customInstructions string
}

const compactionSystemPrompt = "You are a precise context compaction assistant. Summarize prior conversation turns for another model so it can continue the same task without losing important decisions, constraints, tool results, file paths, or unresolved work. Return only the compacted summary."

func PrepareCompaction(manager *Manager, keepTurns int) (CompactionPreparation, bool) {
	if manager == nil {
		return CompactionPreparation{}, false
	}
	detail, ok := prepareCompactionFromActive(manager.buildActiveContext(), keepTurns)
	if !ok {
		return CompactionPreparation{}, false
	}
	return detail.prep, true
}

func prepareCompactionFromActive(active activeContext, keepTurns int) (compactionPlanDetail, bool) {
	totalTurns := len(active.turns)
	if keepTurns < 0 || totalTurns == 0 || totalTurns <= keepTurns {
		return compactionPlanDetail{}, false
	}
	startIndex := totalTurns - keepTurns
	var (
		cutMsgIdx        int
		firstKeptEntryID string
	)
	if keepTurns > 0 {
		firstKeptTurn := active.turns[startIndex]
		cutMsgIdx = firstKeptTurn.startMsgIdx
		firstKeptEntryID = firstKeptTurn.startEntryID
	} else {
		cutMsgIdx = active.turns[totalTurns-1].endMsgIdx + 1
		if cutMsgIdx < len(active.messages) {
			firstKeptEntryID = active.messages[cutMsgIdx].entryID
		}
	}

	var priorSummaries []string
	for _, am := range active.messages[:cutMsgIdx] {
		if text := strings.TrimSpace(am.summaryText); text != "" {
			priorSummaries = append(priorSummaries, text)
		}
	}

	return compactionPlanDetail{
		prep: CompactionPreparation{
			FirstKeptEntryID: firstKeptEntryID,
			DroppedTurns:     append(chat.Transcript(nil), active.transcript[:startIndex]...),
			KeptTurns:        append(chat.Transcript(nil), active.transcript[startIndex:]...),
			MessagesBefore:   cutMsgIdx,
		},
		cutMsgIdx:      cutMsgIdx,
		priorSummaries: priorSummaries,
	}, true
}

func Compact(ctx context.Context, manager *Manager, gateway model.Client, modelID string, keepTurns int, customInstructions string) (CompactionPreparation, string, error) {
	return compactWithOptions(ctx, manager, gateway, modelID, compactOptions{
		keepTurns:          keepTurns,
		customInstructions: customInstructions,
	})
}

func compactWithOptions(ctx context.Context, manager *Manager, gateway model.Client, modelID string, opts compactOptions) (CompactionPreparation, string, error) {
	active := manager.buildActiveContext()
	detail, ok := prepareCompactionFromActive(active, opts.keepTurns)
	if !ok {
		return CompactionPreparation{}, "", errors.New("nothing to compact")
	}
	summary, err := summarizeTurns(ctx, gateway, modelID, detail.prep.DroppedTurns, detail.priorSummaries, opts.customInstructions)
	if err != nil {
		return CompactionPreparation{}, "", err
	}
	summary = redact.String(summary)
	rawMessages := buildRawReplacementMessages(active, detail.cutMsgIdx, summary)
	replacementMessages := scrubMessages(fitCompactedMessages(rawMessages, opts.targetTokens))
	if _, err := manager.AppendCompaction(summary, detail.prep.FirstKeptEntryID, detail.prep.MessagesBefore, replacementMessages); err != nil {
		return CompactionPreparation{}, "", err
	}
	return detail.prep, summary, nil
}

func MaybeAutoCompact(ctx context.Context, manager *Manager, cfg config.SessionConfig, gateway model.Client, modelID string) (bool, error) {
	active := manager.buildActiveContext()
	activeMsgs := activeMessagesToModel(active.messages)
	plan := PlanCompaction(cfg, active.transcript, model.EstimateMessagesTokens(activeMsgs))
	targetTokens := effectiveCompactionTarget(cfg)
	if !plan.ShouldCompact {
		if cfg.Enabled && cfg.AutoCompact && plan.Reason == "token_threshold" && len(active.turns) == 0 {
			return compactInFlightIfNeeded(ctx, manager, active, gateway, modelID, targetTokens, "", false)
		}
		return false, nil
	}
	keepTurns := plan.KeepTurns
	if targetTokens > 0 {
		keepTurns = chooseKeepTurnsForTarget(manager, targetTokens, keepTurns)
	}
	_, _, err := compactWithOptions(ctx, manager, gateway, modelID, compactOptions{
		keepTurns:    keepTurns,
		targetTokens: targetTokens,
	})
	if err != nil {
		return false, err
	}
	return true, nil
}

func MaybeCompactRequest(
	ctx context.Context,
	manager *Manager,
	cfg config.SessionConfig,
	gateway model.Client,
	req model.Request,
) (model.Request, bool, error) {
	active := manager.buildActiveContext()
	plan := PlanCompaction(cfg, active.transcript, model.EstimateRequestTokens(req))
	targetTokens := effectiveCompactionTarget(cfg)
	if !plan.ShouldCompact {
		if cfg.Enabled && cfg.AutoCompact && plan.Reason == "token_threshold" && len(active.turns) == 0 {
			compacted, err := compactInFlightIfNeeded(
				ctx,
				manager,
				active,
				gateway,
				req.ModelID,
				targetTokens,
				"Preserve enough recent context for the next model step.",
				false,
			)
			if err != nil || !compacted {
				return req, false, err
			}
			req.Messages = manager.BuildContext().Messages
			return req, true, nil
		}
		return req, false, nil
	}
	keepTurns := plan.KeepTurns
	if targetTokens > 0 {
		keepTurns = chooseKeepTurnsForTarget(manager, targetTokens, keepTurns)
	}
	if _, _, err := compactWithOptions(ctx, manager, gateway, req.ModelID, compactOptions{
		keepTurns:          keepTurns,
		targetTokens:       targetTokens,
		customInstructions: "Preserve enough recent context for the next model step.",
	}); err != nil {
		return req, false, err
	}
	context := manager.BuildContext()
	req.Messages = context.Messages
	return req, true, nil
}

func ShouldRetryAfterContextOverflow(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "context_length_exceeded") ||
		strings.Contains(text, "maximum context length") ||
		strings.Contains(text, "exceeds the context window") ||
		strings.Contains(text, "exceed the context window") ||
		strings.Contains(text, "exceeds the maximum number of tokens") ||
		strings.Contains(text, "exceed the maximum number of tokens") ||
		strings.Contains(text, "maximum number of tokens allowed") ||
		strings.Contains(text, "too many tokens") ||
		strings.Contains(text, "prompt is too long") ||
		strings.Contains(text, "input is too long") {
		return true
	}
	if strings.Contains(text, "context") &&
		(strings.Contains(text, "overflow") ||
			strings.Contains(text, "window exceeded") ||
			strings.Contains(text, "length exceeded")) {
		return true
	}
	if strings.Contains(text, "input token") &&
		(strings.Contains(text, "exceed") ||
			strings.Contains(text, "maximum") ||
			strings.Contains(text, "limit")) {
		return true
	}
	return false
}

func RetryAfterOverflow(
	ctx context.Context,
	manager *Manager,
	cfg config.SessionConfig,
	gateway model.Client,
	req model.Request,
	retry func(model.Request) (model.Response, error),
) (model.Response, bool, error) {
	if !cfg.Enabled || !cfg.AutoCompact {
		return model.Response{}, false, errors.New("auto-compaction disabled")
	}
	active := manager.buildActiveContext()
	targetTokens := effectiveCompactionTarget(cfg)
	if len(active.turns) == 0 {
		compacted, err := compactInFlightIfNeeded(
			ctx,
			manager,
			active,
			gateway,
			req.ModelID,
			targetTokens,
			"The previous model call overflowed context. Preserve enough detail to retry the next model step.",
			true,
		)
		if err != nil {
			return model.Response{}, false, err
		}
		if !compacted {
			return model.Response{}, false, errors.New("nothing to compact")
		}
	} else {
		keepTurns := cfg.CompactKeepTurns
		if targetTokens > 0 {
			keepTurns = chooseKeepTurnsForTarget(manager, targetTokens, keepTurns)
		} else if keepTurns >= len(active.turns) {
			keepTurns = len(active.turns) - 1
		}
		_, _, err := compactWithOptions(ctx, manager, gateway, req.ModelID, compactOptions{
			keepTurns:          keepTurns,
			targetTokens:       targetTokens,
			customInstructions: "The previous model call overflowed context. Preserve enough detail to retry the next model step.",
		})
		if err != nil {
			return model.Response{}, false, err
		}
	}
	context := manager.BuildContext()
	req.Messages = context.Messages
	response, err := retry(req)
	if err != nil {
		return model.Response{}, false, err
	}
	return response, true, nil
}

func compactInFlightIfNeeded(
	ctx context.Context,
	manager *Manager,
	active activeContext,
	gateway model.Client,
	modelID string,
	targetTokens int,
	customInstructions string,
	force bool,
) (bool, error) {
	if len(active.messages) <= 1 {
		return false, nil
	}
	cutMsgIdx := 0
	var priorSummaries []string
	for cutMsgIdx < len(active.messages) && strings.TrimSpace(active.messages[cutMsgIdx].summaryText) != "" {
		priorSummaries = append(priorSummaries, strings.TrimSpace(active.messages[cutMsgIdx].summaryText))
		cutMsgIdx++
	}
	inFlight := active.messages[cutMsgIdx:]
	if len(inFlight) == 0 {
		return false, nil
	}
	beforeMsgs := activeMessagesToModel(active.messages)
	beforeTokens := model.EstimateMessagesTokens(beforeMsgs)
	if !force {
		if targetTokens <= 0 || beforeTokens <= targetTokens {
			return false, nil
		}
		if !hasCompactableInFlightContent(inFlight) {
			return false, nil
		}
	}

	notes := buildInFlightSummaryNotes(inFlight)
	summary, err := summarizeTurns(ctx, gateway, modelID, nil, priorSummaries, combineInstructions(notes, customInstructions))
	if err != nil {
		return false, err
	}
	summary = redact.String(summary)
	rawMessages := buildRawReplacementMessages(active, cutMsgIdx, summary)
	replacementMessages := scrubMessages(fitCompactedMessages(rawMessages, targetTokens))
	if !force && model.EstimateMessagesTokens(replacementMessages) >= beforeTokens {
		return false, nil
	}
	firstKeptID := ""
	if cutMsgIdx < len(active.messages) {
		firstKeptID = active.messages[cutMsgIdx].entryID
	}
	if _, err := manager.AppendCompaction(summary, firstKeptID, cutMsgIdx, replacementMessages); err != nil {
		return false, err
	}
	return true, nil
}

func hasCompactableInFlightContent(inFlight []activeMessage) bool {
	if len(inFlight) > 1 {
		return true
	}
	for _, am := range inFlight {
		if messageHasToolResult(am.msg) || messageHasImage(am.msg) {
			return true
		}
	}
	return false
}

func buildInFlightSummaryNotes(inFlight []activeMessage) string {
	var b strings.Builder
	b.WriteString("In-flight turn activity to summarize before trimming oversized payloads:\n")
	for _, am := range inFlight {
		if text := strings.TrimSpace(redact.String(am.msg.Text())); text != "" {
			b.WriteString(string(am.msg.Role))
			b.WriteString(": ")
			b.WriteString(truncateUTF8Bytes(text, 2000))
			b.WriteByte('\n')
		}
		for _, part := range am.msg.Parts {
			if part.ToolCall != nil {
				args, _ := json.Marshal(redact.ToolArgs(part.ToolCall.Name, part.ToolCall.Args))
				b.WriteString("tool_call ")
				b.WriteString(part.ToolCall.Name)
				b.WriteString("(")
				b.WriteString(truncateUTF8Bytes(string(args), 512))
				b.WriteString(")\n")
			}
			if part.ToolResult != nil {
				b.WriteString("tool_result ")
				b.WriteString(part.ToolResult.Name)
				b.WriteString(": ")
				b.WriteString(truncateUTF8Bytes(strings.TrimSpace(redact.String(part.ToolResult.Text())), 2000))
				b.WriteByte('\n')
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func combineInstructions(a string, b string) string {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n\n" + b
	}
}

func GenerateBranchSummary(
	ctx context.Context,
	manager *Manager,
	oldLeafID string,
	targetID string,
	gateway model.Client,
	modelID string,
) (string, error) {
	abandoned := collectAbandonedLines(manager, oldLeafID, targetID)
	if len(abandoned) == 0 {
		return "", errors.New("nothing to summarize")
	}
	var transcript chat.Transcript
	var pendingUser string
	for _, line := range abandoned {
		if line.Type != MessageEntryType {
			continue
		}
		switch line.Kind {
		case UserPromptKind:
			pendingUser = line.Text
		case ModelResponseKind:
			if pendingUser != "" && line.Text != "" && !messageHasToolCall(line.Message) {
				transcript = append(transcript, chat.Turn{User: pendingUser, Assistant: line.Text})
				pendingUser = ""
			}
		}
	}
	if len(transcript) == 0 {
		return "", errors.New("nothing to summarize")
	}
	return summarizeTurns(ctx, gateway, modelID, transcript, nil, "Summarize the abandoned branch and preserve anything needed to continue elsewhere.")
}

func summarizeTurns(ctx context.Context, gateway model.Client, modelID string, turns chat.Transcript, priorSummaries []string, customInstructions string) (string, error) {
	var instructions strings.Builder
	if len(priorSummaries) > 0 {
		instructions.WriteString("Incorporate and update the following prior context summary so important earlier decisions, constraints, and unresolved work are preserved:\n\n")
		instructions.WriteString(strings.Join(priorSummaries, "\n\n"))
	}
	if custom := strings.TrimSpace(customInstructions); custom != "" {
		if instructions.Len() > 0 {
			instructions.WriteString("\n\n")
		}
		instructions.WriteString(custom)
	}
	promptText := redact.String(prompt.BuildCompactionPrompt(turns, instructions.String()))
	response, err := gateway.Generate(ctx, model.Request{
		SystemPrompt: compactionSystemPrompt,
		ModelID:      modelID,
		Messages:     []model.Message{model.TextMessage(model.UserRole, promptText)},
	})
	if err != nil {
		return "", err
	}
	summary := redact.String(strings.TrimSpace(response.Text))
	if summary == "" {
		return "", fmt.Errorf("empty summary")
	}
	return summary, nil
}

func collectAbandonedLines(manager *Manager, oldLeafID string, targetID string) []Line {
	oldBranch := manager.Branch(oldLeafID)
	targetBranch := manager.Branch(targetID)
	common := ""
	for i := 0; i < min(len(oldBranch), len(targetBranch)); i++ {
		if oldBranch[i].ID != targetBranch[i].ID {
			break
		}
		common = oldBranch[i].ID
	}
	var out []Line
	for i := len(oldBranch) - 1; i >= 0; i-- {
		if oldBranch[i].ID == common {
			break
		}
		out = append(out, oldBranch[i])
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func activeMessagesToModel(active []activeMessage) []model.Message {
	msgs := make([]model.Message, len(active))
	for i, am := range active {
		msgs[i] = am.msg
	}
	return msgs
}

func buildRawReplacementMessages(active activeContext, cutMsgIdx int, summary string) []model.Message {
	if cutMsgIdx < 0 {
		cutMsgIdx = 0
	}
	if cutMsgIdx > len(active.messages) {
		cutMsgIdx = len(active.messages)
	}
	out := make([]model.Message, 0, 1+len(active.messages)-cutMsgIdx)
	out = append(out, model.TextMessage(model.UserRole, prompt.BuildCompactionSummaryMessage(summary)))
	for _, am := range active.messages[cutMsgIdx:] {
		out = append(out, am.msg)
	}
	return out
}

func chooseKeepTurnsForTarget(manager *Manager, targetTokens int, fallbackKeepTurns int) int {
	if targetTokens <= 0 {
		return fallbackKeepTurns
	}
	active := manager.buildActiveContext()
	totalTurns := len(active.turns)
	if totalTurns == 0 {
		return 0
	}
	if fallbackKeepTurns < 0 {
		fallbackKeepTurns = 0
	}
	if fallbackKeepTurns >= totalTurns {
		fallbackKeepTurns = totalTurns - 1
	}
	chosen := 0
	for keepTurns := fallbackKeepTurns; keepTurns >= 0; keepTurns-- {
		detail, ok := prepareCompactionFromActive(active, keepTurns)
		if !ok {
			continue
		}
		// Estimate unfitted replacement messages so excess turns are summarized
		// instead of being silently dropped later by fitCompactedMessages.
		rawMessages := buildRawReplacementMessages(active, detail.cutMsgIdx, "summary")
		if model.EstimateMessagesTokens(rawMessages) <= targetTokens {
			return keepTurns
		}
		chosen = keepTurns
	}
	return chosen
}

func effectiveCompactionTarget(cfg config.SessionConfig) int {
	target := cfg.CompactTargetTokens
	if cfg.CompactThresholdTokens > 0 && (target <= 0 || target > cfg.CompactThresholdTokens) {
		target = cfg.CompactThresholdTokens
	}
	return target
}

func fitCompactedMessages(messages []model.Message, targetTokens int) []model.Message {
	out := append([]model.Message(nil), messages...)
	if targetTokens <= 0 || model.EstimateMessagesTokens(out) <= targetTokens {
		return out
	}

	// Pass 1a: Omit payloads on earlier tool results first while keeping tool call/result pairing intact.
	for i := 1; i < len(out)-1 && model.EstimateMessagesTokens(out) > targetTokens; i++ {
		if !messageHasToolResult(out[i]) {
			continue
		}
		out[i] = omitToolResultPayloads(out[i])
	}

	// Pass 1b: If still over budget, also omit payloads on the latest tool result(s)
	// rather than deleting the active user prompt or leaving oversized tool results unshrunk.
	if len(out) > 1 && model.EstimateMessagesTokens(out) > targetTokens {
		last := len(out) - 1
		if messageHasToolResult(out[last]) {
			out[last] = omitToolResultPayloads(out[last])
		}
	}

	// Pass 2: Truncate non-protected non-tool messages (including image-heavy messages).
	latestUserIdx := latestActiveUserPromptIndex(out)
	for i := 1; i < len(out) && model.EstimateMessagesTokens(out) > targetTokens; i++ {
		if isProtectedFromCompactionDrop(i, out, latestUserIdx) {
			continue
		}
		tokens := model.EstimateMessageTokens(out[i])
		if tokens <= 64 && !messageHasImage(out[i]) {
			continue
		}
		out[i] = truncateMessageToTokens(out[i], max(16, targetTokens/4))
	}

	// Pass 3: Drop non-protected non-tool messages as a fallback (never dropping index 0,
	// the active user prompt, the final message, or any tool exchange).
	for i := 1; i < len(out) && model.EstimateMessagesTokens(out) > targetTokens; i++ {
		latestUserIdx = latestActiveUserPromptIndex(out)
		if isProtectedFromCompactionDrop(i, out, latestUserIdx) {
			continue
		}
		out = append(out[:i], out[i+1:]...)
		i = 0
	}

	// Pass 4: Truncate protected non-tool messages (e.g. overlong active user prompt or image)
	// to fit the remaining token budget.
	for i := 1; i < len(out) && model.EstimateMessagesTokens(out) > targetTokens; i++ {
		if messageHasToolExchange(out[i]) {
			continue
		}
		total := model.EstimateMessagesTokens(out)
		msgTokens := model.EstimateMessageTokens(out[i])
		remaining := max(16, targetTokens-(total-msgTokens))
		if msgTokens > remaining {
			out[i] = truncateMessageToTokens(out[i], remaining)
		}
	}

	// Pass 4b: If multiple protected non-tool messages still exceed targetTokens, cap each evenly.
	if model.EstimateMessagesTokens(out) > targetTokens {
		nonToolCount := 0
		for i := 1; i < len(out); i++ {
			if !messageHasToolExchange(out[i]) {
				nonToolCount++
			}
		}
		if nonToolCount > 0 {
			perMsg := max(16, (targetTokens-model.EstimateMessageTokens(out[0]))/nonToolCount)
			for i := 1; i < len(out) && model.EstimateMessagesTokens(out) > targetTokens; i++ {
				if messageHasToolExchange(out[i]) {
					continue
				}
				out[i] = truncateMessageToTokens(out[i], perMsg)
			}
		}
	}
	return out
}

func latestActiveUserPromptIndex(msgs []model.Message) int {
	for i := len(msgs) - 1; i >= 1; i-- {
		msg := msgs[i]
		if msg.Role != model.UserRole || messageHasToolResult(msg) {
			continue
		}
		text := strings.TrimSpace(msg.Text())
		if prompt.IsCompactionSummaryMessage(text) || strings.HasPrefix(text, "Branch summary:\n") {
			continue
		}
		if text != "" || messageHasImage(msg) {
			return i
		}
	}
	return -1
}

func isProtectedFromCompactionDrop(index int, msgs []model.Message, latestUserIdx int) bool {
	if index <= 0 || index >= len(msgs)-1 {
		return true
	}
	if index == latestUserIdx {
		return true
	}
	return messageHasToolExchange(msgs[index])
}

func messageHasToolResult(msg model.Message) bool {
	for _, part := range msg.Parts {
		if part.ToolResult != nil {
			return true
		}
	}
	return false
}

func messageHasToolCall(msg model.Message) bool {
	for _, part := range msg.Parts {
		if part.ToolCall != nil {
			return true
		}
	}
	return false
}

func messageHasToolExchange(msg model.Message) bool {
	return messageHasToolCall(msg) || messageHasToolResult(msg)
}

func omitToolResultPayloads(msg model.Message) model.Message {
	parts := make([]model.Part, 0, len(msg.Parts))
	for _, part := range msg.Parts {
		if part.ToolResult == nil {
			parts = append(parts, part)
			continue
		}
		result := *part.ToolResult
		result.Parts = []tool.ContentPart{tool.TextPart("Earlier tool result omitted after compaction to fit token budget.")}
		result.Details = nil
		parts = append(parts, model.Part{ToolResult: &result})
	}
	if len(parts) == 0 {
		return msg
	}
	return model.Message{Role: msg.Role, Parts: parts}
}

func stripImageParts(msg model.Message) model.Message {
	if !messageHasImage(msg) {
		return msg
	}
	var b strings.Builder
	for _, part := range msg.Parts {
		if part.Text != "" && !part.Thought {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(strings.TrimSpace(part.Text))
		}
	}
	if b.Len() > 0 {
		b.WriteByte('\n')
	}
	b.WriteString("[image omitted after compaction]")
	return model.TextMessage(msg.Role, b.String())
}

func truncateMessageToTokens(msg model.Message, targetTokens int) model.Message {
	if targetTokens <= 0 || model.EstimateMessageTokens(msg) <= targetTokens {
		return msg
	}
	if messageHasToolResult(msg) {
		return omitToolResultPayloads(msg)
	}
	if messageHasImage(msg) {
		msg = stripImageParts(msg)
		if model.EstimateMessageTokens(msg) <= targetTokens {
			return msg
		}
	}
	text := strings.TrimSpace(msg.Text())
	if text == "" {
		return msg
	}
	limit := targetTokens * model.ApproxBytesPerToken
	if limit < 1 {
		limit = 1
	}
	if len(text) <= limit {
		plain := model.TextMessage(msg.Role, text)
		if model.EstimateMessageTokens(plain) < model.EstimateMessageTokens(msg) {
			return plain
		}
		return msg
	}
	suffix := "\n[truncated after compaction]"
	if limit <= len(suffix) {
		return model.TextMessage(msg.Role, truncateUTF8Bytes(text, limit))
	}
	maxBody := limit - len(suffix)
	trimmed := truncateUTF8Bytes(text, maxBody)
	trimmed = strings.TrimRight(trimmed, " \n\t")
	if trimmed == "" {
		trimmed = truncateUTF8Bytes(text, maxBody)
	}
	return model.TextMessage(msg.Role, trimmed+suffix)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func scrubMessages(messages []model.Message) []model.Message {
	if len(messages) == 0 {
		return messages
	}
	out := make([]model.Message, len(messages))
	for i, msg := range messages {
		out[i] = scrubMessage(msg)
	}
	return out
}

func scrubMessage(msg model.Message) model.Message {
	if len(msg.Parts) == 0 {
		return msg
	}
	parts := make([]model.Part, len(msg.Parts))
	for i, part := range msg.Parts {
		part.Text = redact.String(part.Text)
		if part.ToolCall != nil {
			tc := *part.ToolCall
			tc.Args = redact.ToolArgs(tc.Name, tc.Args)
			part.ToolCall = &tc
		}
		if part.ToolResult != nil {
			tr := *part.ToolResult
			if len(tr.Parts) > 0 {
				tp := make([]tool.ContentPart, len(tr.Parts))
				for j, cp := range tr.Parts {
					if cp.Text != "" {
						cp.Text = redact.String(cp.Text)
					}
					tp[j] = cp
				}
				tr.Parts = tp
			}
			if tr.Details != nil {
				tr.Details = scrubToolDetails(tr.Details)
			}
			part.ToolResult = &tr
		}
		parts[i] = part
	}
	return model.Message{Role: msg.Role, Parts: parts}
}

func scrubToolDetails(details any) any {
	switch d := details.(type) {
	case tool.EditResultDetails:
		d.Diff = redact.String(d.Diff)
		return d
	case *tool.EditResultDetails:
		if d == nil {
			return nil
		}
		cp := *d
		cp.Diff = redact.String(cp.Diff)
		return &cp
	case tool.WriteResultDetails:
		d.Diff = redact.String(d.Diff)
		return d
	case *tool.WriteResultDetails:
		if d == nil {
			return nil
		}
		cp := *d
		cp.Diff = redact.String(cp.Diff)
		return &cp
	default:
		return redact.Default().ScrubValue(details)
	}
}

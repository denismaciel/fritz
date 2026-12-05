package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"fritz/internal/chat"
	"fritz/internal/config"
	"fritz/internal/model"
	"fritz/internal/prompt"
	"fritz/internal/tool"
)

type ctxAwareGateway struct {
	response string
}

func (g ctxAwareGateway) Generate(ctx context.Context, _ model.Request) (model.Response, error) {
	if err := ctx.Err(); err != nil {
		return model.Response{}, err
	}
	return model.Response{
		Message: model.TextMessage(model.ModelRole, g.response),
		Text:    g.response,
	}, nil
}

func (g ctxAwareGateway) StreamGenerate(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
	resp, err := g.Generate(ctx, req)
	if err != nil {
		return model.Response{}, err
	}
	if resp.Text != "" {
		if err := emit(model.StreamEvent{TextDelta: resp.Text}); err != nil {
			return model.Response{}, err
		}
	}
	return resp, nil
}

func TestRepro_BUG_02(t *testing.T) {
	t.Run("repeated_compaction_resurrects_dropped_turns_and_drops_prior_summary", func(t *testing.T) {
		manager := seededInMemoryManager(t,
			chat.Turn{User: "u1", Assistant: "a1"},
			chat.Turn{User: "u2", Assistant: "a2"},
			chat.Turn{User: "u3", Assistant: "a3"},
			chat.Turn{User: "u4", Assistant: "a4"},
		)

		if _, _, err := Compact(context.Background(), manager, fakeGateway{response: "summary-1"}, "m", 2, ""); err != nil {
			t.Fatalf("first Compact() error = %v", err)
		}
		if _, err := manager.AppendPrompt("u5"); err != nil {
			t.Fatalf("AppendPrompt(u5) error = %v", err)
		}
		if _, err := manager.AppendModelResponse(model.Response{
			Message: model.TextMessage(model.ModelRole, "a5"),
			Text:    "a5",
		}); err != nil {
			t.Fatalf("AppendModelResponse(a5) error = %v", err)
		}

		var secondSummaryReq model.Request
		prep2, _, err := Compact(context.Background(), manager, fakeGatewayWithCapture{
			capture:  &secondSummaryReq,
			response: "summary-2",
		}, "m", 2, "")
		if err != nil {
			t.Fatalf("second Compact() error = %v", err)
		}

		firstKeptLine, ok := manager.Entry(prep2.FirstKeptEntryID)
		if !ok {
			t.Fatalf("FirstKeptEntryID %q not found", prep2.FirstKeptEntryID)
		}
		if firstKeptLine.Text != "u4" {
			t.Errorf("second Compact() FirstKeptEntryID pointed to %q (%s), want u4", firstKeptLine.Text, prep2.FirstKeptEntryID)
		}

		ctx := manager.BuildContext()
		var gotUsers []string
		for _, turn := range ctx.Transcript {
			gotUsers = append(gotUsers, turn.User)
		}
		if len(ctx.Transcript) != 2 || gotUsers[0] != "u4" || gotUsers[1] != "u5" {
			t.Errorf("post-second-compaction Transcript users = %v (len=%d), want [u4 u5] (len=2)", gotUsers, len(ctx.Transcript))
		}

		hasPriorSummaryInPrompt := len(secondSummaryReq.Messages) > 0 && strings.Contains(secondSummaryReq.Messages[0].Text(), "summary-1")
		hasPriorSummaryInMessages := false
		for _, msg := range ctx.Messages {
			if strings.Contains(msg.Text(), "summary-1") {
				hasPriorSummaryInMessages = true
				break
			}
		}
		if !hasPriorSummaryInPrompt && !hasPriorSummaryInMessages {
			t.Errorf("prior compaction summary %q was neither passed to the second compaction prompt nor retained in BuildContext().Messages", "summary-1")
		}

		// Third compaction verifies stability across arbitrary compaction chains.
		if _, err := manager.AppendPrompt("u6"); err != nil {
			t.Fatalf("AppendPrompt(u6) error = %v", err)
		}
		if _, err := manager.AppendModelResponse(model.Response{
			Message: model.TextMessage(model.ModelRole, "a6"),
			Text:    "a6",
		}); err != nil {
			t.Fatalf("AppendModelResponse(a6) error = %v", err)
		}
		var thirdSummaryReq model.Request
		prep3, _, err := Compact(context.Background(), manager, fakeGatewayWithCapture{
			capture:  &thirdSummaryReq,
			response: "summary-3",
		}, "m", 2, "")
		if err != nil {
			t.Fatalf("third Compact() error = %v", err)
		}
		line3, ok := manager.Entry(prep3.FirstKeptEntryID)
		if !ok || line3.Text != "u5" {
			t.Fatalf("third Compact() FirstKeptEntryID = %q (%v, text=%q), want u5", prep3.FirstKeptEntryID, ok, line3.Text)
		}
		if len(thirdSummaryReq.Messages) == 0 || !strings.Contains(thirdSummaryReq.Messages[0].Text(), "summary-2") {
			t.Fatalf("third compaction prompt did not include summary-2: %#v", thirdSummaryReq.Messages)
		}
		ctx3 := manager.BuildContext()
		if len(ctx3.Transcript) != 2 || ctx3.Transcript[0].User != "u5" || ctx3.Transcript[1].User != "u6" {
			t.Fatalf("post-third-compaction Transcript = %#v, want [u5 u6]", ctx3.Transcript)
		}
	})

	t.Run("unanswered_prompt_shifts_first_kept_entry_id", func(t *testing.T) {
		manager := InMemory(t.TempDir())
		if _, err := manager.AppendPrompt("unanswered-u0"); err != nil {
			t.Fatalf("AppendPrompt(unanswered-u0) error = %v", err)
		}
		seedManagerTurns(t, manager,
			chat.Turn{User: "u1", Assistant: "a1"},
			chat.Turn{User: "u2", Assistant: "a2"},
			chat.Turn{User: "u3", Assistant: "a3"},
		)

		prep, _, err := Compact(context.Background(), manager, fakeGateway{response: "summary"}, "m", 1, "")
		if err != nil {
			t.Fatalf("Compact() error = %v", err)
		}
		firstKeptLine, ok := manager.Entry(prep.FirstKeptEntryID)
		if !ok {
			t.Fatalf("FirstKeptEntryID %q not found", prep.FirstKeptEntryID)
		}
		if firstKeptLine.Text != "u3" {
			t.Errorf("FirstKeptEntryID pointed to %q (%s), want u3", firstKeptLine.Text, prep.FirstKeptEntryID)
		}
		ctx := manager.BuildContext()
		var gotUsers []string
		for _, turn := range ctx.Transcript {
			gotUsers = append(gotUsers, turn.User)
		}
		if len(ctx.Transcript) != 1 || gotUsers[0] != "u3" {
			t.Errorf("Transcript users = %v (len=%d), want [u3] (len=1)", gotUsers, len(ctx.Transcript))
		}
	})

	t.Run("image_only_prompt_does_not_shift_first_kept_entry_id", func(t *testing.T) {
		manager := InMemory(t.TempDir())
		if _, err := manager.AppendPromptWithImages("", []tool.ContentPart{
			tool.ImagePart("image/png", "Zm9v"),
		}); err != nil {
			t.Fatalf("AppendPromptWithImages() error = %v", err)
		}
		seedManagerTurns(t, manager,
			chat.Turn{User: "u1", Assistant: "a1"},
			chat.Turn{User: "u2", Assistant: "a2"},
			chat.Turn{User: "u3", Assistant: "a3"},
		)

		prep, _, err := Compact(context.Background(), manager, fakeGateway{response: "summary"}, "m", 1, "")
		if err != nil {
			t.Fatalf("Compact() error = %v", err)
		}
		firstKeptLine, ok := manager.Entry(prep.FirstKeptEntryID)
		if !ok || firstKeptLine.Text != "u3" {
			t.Fatalf("FirstKeptEntryID = %q (ok=%v text=%q), want u3", prep.FirstKeptEntryID, ok, firstKeptLine.Text)
		}
		ctx := manager.BuildContext()
		if len(ctx.Transcript) != 1 || ctx.Transcript[0].User != "u3" {
			t.Fatalf("Transcript = %#v, want [u3]", ctx.Transcript)
		}
	})

	t.Run("compaction_preserves_pre_compaction_model_and_thinking_level", func(t *testing.T) {
		manager := InMemory(t.TempDir())
		if _, err := manager.AppendModelChange("claude-sonnet-4"); err != nil {
			t.Fatalf("AppendModelChange() error = %v", err)
		}
		if _, err := manager.AppendThinkingLevelChange("high"); err != nil {
			t.Fatalf("AppendThinkingLevelChange() error = %v", err)
		}
		seedManagerTurns(t, manager,
			chat.Turn{User: "u1", Assistant: "a1"},
			chat.Turn{User: "u2", Assistant: "a2"},
			chat.Turn{User: "u3", Assistant: "a3"},
		)

		if _, _, err := Compact(context.Background(), manager, fakeGateway{response: "summary"}, "m", 1, ""); err != nil {
			t.Fatalf("Compact() error = %v", err)
		}

		ctx := manager.BuildContext()
		if ctx.ModelID != "claude-sonnet-4" {
			t.Errorf("BuildContext().ModelID = %q, want %q", ctx.ModelID, "claude-sonnet-4")
		}
		if ctx.ThinkingLevel != "high" {
			t.Errorf("BuildContext().ThinkingLevel = %q, want %q", ctx.ThinkingLevel, "high")
		}

		// Subsequent post-compaction setting changes still override pre-compaction settings.
		if _, err := manager.AppendModelChange("gpt-5"); err != nil {
			t.Fatalf("AppendModelChange() error = %v", err)
		}
		ctx2 := manager.BuildContext()
		if ctx2.ModelID != "gpt-5" || ctx2.ThinkingLevel != "high" {
			t.Fatalf("post-override context = (%q, %q), want (gpt-5, high)", ctx2.ModelID, ctx2.ThinkingLevel)
		}
	})

	t.Run("dropped_branch_summary_threaded_into_compaction_prompt", func(t *testing.T) {
		manager := InMemory(t.TempDir())
		seedManagerTurns(t, manager, chat.Turn{User: "u1", Assistant: "a1"})
		if _, err := manager.AppendBranchSummary(manager.LeafID(), "branch-decision-alpha"); err != nil {
			t.Fatalf("AppendBranchSummary() error = %v", err)
		}
		seedManagerTurns(t, manager,
			chat.Turn{User: "u2", Assistant: "a2"},
			chat.Turn{User: "u3", Assistant: "a3"},
		)

		var captured model.Request
		if _, _, err := Compact(context.Background(), manager, fakeGatewayWithCapture{
			capture:  &captured,
			response: "rolled-summary",
		}, "m", 1, ""); err != nil {
			t.Fatalf("Compact() error = %v", err)
		}
		if len(captured.Messages) == 0 || !strings.Contains(captured.Messages[0].Text(), "branch-decision-alpha") {
			t.Fatalf("compaction prompt missed dropped branch summary: %#v", captured.Messages)
		}
	})
}

func TestRepro_BUG_04(t *testing.T) {
	t.Run("partial_tail_fuses_next_entry_and_severs_branch", func(t *testing.T) {
		cwd := t.TempDir()
		manager, err := Create(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		if _, err := manager.AppendPrompt("u1"); err != nil {
			t.Fatalf("AppendPrompt(u1) error = %v", err)
		}
		if _, err := manager.AppendModelResponse(model.Response{
			Message: model.TextMessage(model.ModelRole, "a1"),
			Text:    "a1",
		}); err != nil {
			t.Fatalf("AppendModelResponse(a1) error = %v", err)
		}

		// Simulate crash leaving an unterminated partial JSONL tail (no trailing newline).
		sessionFile := manager.SessionFile()
		f, err := os.OpenFile(sessionFile, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatalf("OpenFile() error = %v", err)
		}
		if _, err := f.WriteString(`{"type":"message"`); err != nil {
			_ = f.Close()
			t.Fatalf("WriteString() error = %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}

		// First reopen after crash, then append turn 2.
		reopened1, err := Open(sessionFile, ".fritz/sessions")
		if err != nil {
			t.Fatalf("Open() #1 error = %v", err)
		}
		u2, err := reopened1.AppendPrompt("u2")
		if err != nil {
			t.Fatalf("AppendPrompt(u2) error = %v", err)
		}
		if _, err := reopened1.AppendModelResponse(model.Response{
			Message: model.TextMessage(model.ModelRole, "a2"),
			Text:    "a2",
		}); err != nil {
			t.Fatalf("AppendModelResponse(a2) error = %v", err)
		}

		// Verify raw file didn't fuse u2 onto the partial tail.
		raw, err := os.ReadFile(sessionFile)
		if err != nil {
			t.Fatalf("ReadFile() error = %v", err)
		}
		if strings.Contains(string(raw), `{"type":"message"{"type":"message"`) {
			t.Errorf("BUG-04: u2 fused onto unterminated partial tail in %s", sessionFile)
		}

		// Second reopen: u2 and turn 1 must remain intact in Branch("").
		reopened2, err := Open(sessionFile, ".fritz/sessions")
		if err != nil {
			t.Fatalf("Open() #2 error = %v", err)
		}
		if _, ok := reopened2.Entry(u2.ID); !ok {
			t.Errorf("BUG-04: entry u2 (%s) lost on second Open after tail fusion", u2.ID)
		}
		branch := reopened2.Branch("")
		if len(branch) != 4 {
			t.Errorf("BUG-04: Branch(\"\") len = %d, want 4 (turn 1 severed from leaf)", len(branch))
		}
		ctx := reopened2.BuildContext()
		if len(ctx.Transcript) != 2 || ctx.Transcript[0].User != "u1" || ctx.Transcript[1].User != "u2" {
			t.Errorf("BUG-04: BuildContext().Transcript = %#v, want 2 turns (u1/a1, u2/a2)", ctx.Transcript)
		}
	})

	t.Run("unterminated_valid_json_tail_repaired_on_open", func(t *testing.T) {
		cwd := t.TempDir()
		manager, err := Create(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		_, _ = manager.AppendPrompt("u1")
		_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "a1"), Text: "a1"})

		// Strip trailing newline from valid file.
		raw, err := os.ReadFile(manager.SessionFile())
		if err != nil {
			t.Fatalf("ReadFile() error = %v", err)
		}
		trimmed := strings.TrimRight(string(raw), "\n")
		if err := os.WriteFile(manager.SessionFile(), []byte(trimmed), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		reopened, err := Open(manager.SessionFile(), ".fritz/sessions")
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		_, err = reopened.AppendPrompt("u2")
		if err != nil {
			t.Fatalf("AppendPrompt(u2) error = %v", err)
		}
		_, err = reopened.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "a2"), Text: "a2"})
		if err != nil {
			t.Fatalf("AppendModelResponse(a2) error = %v", err)
		}

		reopened2, err := Open(manager.SessionFile(), ".fritz/sessions")
		if err != nil {
			t.Fatalf("Open() #2 error = %v", err)
		}
		if got := reopened2.BuildContext().Transcript; len(got) != 2 || got[0].User != "u1" || got[1].User != "u2" {
			t.Fatalf("Transcript = %#v, want [u1, u2]", got)
		}
	})

	t.Run("appendLine_mutates_memory_on_persist_error", func(t *testing.T) {
		cwd := t.TempDir()
		manager, err := Create(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		if _, err := manager.AppendPrompt("u1"); err != nil {
			t.Fatalf("AppendPrompt(u1) error = %v", err)
		}
		if _, err := manager.AppendModelResponse(model.Response{
			Message: model.TextMessage(model.ModelRole, "a1"),
			Text:    "a1",
		}); err != nil {
			t.Fatalf("AppendModelResponse(a1) error = %v", err)
		}

		origLeaf := manager.LeafID()
		origCount := len(manager.Entries())

		// Force persistLine to fail by replacing the session file with a directory.
		if err := os.Remove(manager.SessionFile()); err != nil {
			t.Fatalf("Remove() error = %v", err)
		}
		if err := os.Mkdir(manager.SessionFile(), 0o700); err != nil {
			t.Fatalf("Mkdir() error = %v", err)
		}

		failedLine, err := manager.AppendPrompt("u2-must-fail")
		if err == nil {
			t.Fatal("expected AppendPrompt to fail when sessionFile is a directory")
		}
		if manager.LeafID() != origLeaf {
			t.Errorf("BUG-04: LeafID mutated to %q on persist failure, want %q", manager.LeafID(), origLeaf)
		}
		if len(manager.Entries()) != origCount {
			t.Errorf("BUG-04: Entries len mutated to %d on persist failure, want %d", len(manager.Entries()), origCount)
		}
		if _, ok := manager.Entry(failedLine.ID); ok {
			t.Errorf("BUG-04: unpersisted entry %q leaked into manager.byID", failedLine.ID)
		}
	})

	t.Run("navigateTree_ignores_ctx_cancellation", func(t *testing.T) {
		manager := InMemory(t.TempDir())
		firstPrompt, _ := manager.AppendPrompt("u1")
		_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "a1"), Text: "a1"})
		_, _ = manager.AppendPrompt("u2")
		_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "a2"), Text: "a2"})
		mainLeaf := manager.LeafID()

		if err := manager.MoveLeaf(firstPrompt.ID); err != nil {
			t.Fatalf("MoveLeaf() error = %v", err)
		}
		_, _ = manager.AppendPrompt("branch-u")
		_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "branch-a"), Text: "branch-a"})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := NavigateTree(ctx, manager, mainLeaf, true, ctxAwareGateway{response: "summary"}, "m")
		if !errors.Is(err, context.Canceled) {
			t.Errorf("BUG-04: NavigateTree() error = %v, want context.Canceled (ctx was discarded)", err)
		}
	})

	t.Run("zero_byte_file_breaks_list_and_continue_recent", func(t *testing.T) {
		cwd := t.TempDir()
		manager, err := Create(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		if _, err := manager.AppendPrompt("u1"); err != nil {
			t.Fatalf("AppendPrompt(u1) error = %v", err)
		}
		if _, err := manager.AppendModelResponse(model.Response{
			Message: model.TextMessage(model.ModelRole, "a1"),
			Text:    "a1",
		}); err != nil {
			t.Fatalf("AppendModelResponse(a1) error = %v", err)
		}

		// Simulate crash leaving a 0-byte .jsonl file.
		emptyFile := filepath.Join(manager.SessionDir(), "9999-12-31T23-59-59Z_truncated.jsonl")
		if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		list, err := List(cwd, ".fritz/sessions")
		if err != nil {
			t.Errorf("BUG-04: List() failed on 0-byte session file: %v", err)
		} else if len(list) != 1 {
			t.Errorf("BUG-04: List() len = %d, want 1", len(list))
		}

		continued, err := ContinueRecent(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("ContinueRecent() error = %v", err)
		}
		if continued.SessionFile() != manager.SessionFile() {
			t.Errorf("BUG-04: ContinueRecent() opened %q instead of valid session %q", continued.SessionFile(), manager.SessionFile())
		}
	})

	t.Run("cyclic_parent_id_does_not_hang_branch_or_tree", func(t *testing.T) {
		cwd := t.TempDir()
		sessionPath := filepath.Join(cwd, "cyclic.jsonl")
		pA := "node-a"
		pB := "node-b"
		pSelf := "node-self"
		lines := []Line{
			{Type: SessionEntryType, Version: CurrentSessionVersion, ID: "sess-1", Timestamp: "2026-01-01T00:00:00Z", Cwd: cwd},
			{Type: MessageEntryType, ID: "node-a", ParentID: &pB, Timestamp: "2026-01-01T00:00:01Z", Kind: UserPromptKind, Message: model.TextMessage(model.UserRole, "a"), Text: "a"},
			{Type: MessageEntryType, ID: "node-b", ParentID: &pA, Timestamp: "2026-01-01T00:00:02Z", Kind: ModelResponseKind, Message: model.TextMessage(model.ModelRole, "b"), Text: "b"},
			{Type: MessageEntryType, ID: "node-self", ParentID: &pSelf, Timestamp: "2026-01-01T00:00:03Z", Kind: UserPromptKind, Message: model.TextMessage(model.UserRole, "self"), Text: "self"},
		}
		var buf strings.Builder
		for _, line := range lines {
			data, err := json.Marshal(line)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			buf.Write(data)
			buf.WriteByte('\n')
		}
		if err := os.WriteFile(sessionPath, []byte(buf.String()), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		opened, err := Open(sessionPath, "")
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		branchCycle := opened.Branch("node-b")
		if len(branchCycle) != 2 {
			t.Fatalf("Branch(node-b) len = %d, want 2 (cycle broken cleanly)", len(branchCycle))
		}
		branchSelf := opened.Branch("node-self")
		if len(branchSelf) != 1 {
			t.Fatalf("Branch(node-self) len = %d, want 1", len(branchSelf))
		}
		tree := opened.Tree()
		if len(tree) == 0 {
			t.Fatal("Tree() returned empty on cyclic graph")
		}
	})

	t.Run("atomic_rewrite_uses_restrictive_permissions", func(t *testing.T) {
		cwd := t.TempDir()
		manager, err := Create(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		_, _ = manager.AppendPrompt("u1")
		_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "a1"), Text: "a1"})

		dirInfo, err := os.Stat(manager.SessionDir())
		if err != nil {
			t.Fatalf("Stat(dir) error = %v", err)
		}
		if got := dirInfo.Mode().Perm(); got != 0o700 {
			t.Errorf("SessionDir mode = %o, want 0700", got)
		}
		fileInfo, err := os.Stat(manager.SessionFile())
		if err != nil {
			t.Fatalf("Stat(file) error = %v", err)
		}
		if got := fileInfo.Mode().Perm(); got != 0o600 {
			t.Errorf("SessionFile mode = %o, want 0600", got)
		}
		entries, err := os.ReadDir(manager.SessionDir())
		if err != nil {
			t.Fatalf("ReadDir() error = %v", err)
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".tmp") {
				t.Errorf("leftover temp file in session dir: %s", entry.Name())
			}
		}
	})
}

func TestRepro_BUG_19(t *testing.T) {
	t.Run("plan_compaction_triggers_on_8_or_fewer_turns_over_token_budget", func(t *testing.T) {
		cfg := config.SessionConfig{
			Enabled:                true,
			AutoCompact:            true,
			CompactThresholdTurns:  20,
			CompactKeepTurns:       8,
			CompactThresholdTokens: 12000,
			CompactTargetTokens:    6000,
		}
		transcript := chat.Transcript{
			{User: "u1", Assistant: "a1"},
			{User: "u2", Assistant: "a2"},
			{User: "u3", Assistant: "a3"},
			{User: "u4", Assistant: "a4"},
			{User: "u5", Assistant: "a5"},
		}
		plan := PlanCompaction(cfg, transcript, 15000)
		if !plan.ShouldCompact {
			t.Fatalf("PlanCompaction(5 turns, 15000 tokens) ShouldCompact = false, want true: %#v", plan)
		}
		if plan.Reason != "token_threshold" || plan.DropTurns < 1 {
			t.Fatalf("PlanCompaction() = %#v", plan)
		}

		// Single completed turn over token threshold also compacts.
		oneTurn := PlanCompaction(cfg, transcript[:1], 15000)
		if !oneTurn.ShouldCompact || oneTurn.DropTurns != 1 || oneTurn.KeepTurns != 0 {
			t.Fatalf("PlanCompaction(1 turn, 15000 tokens) = %#v, want ShouldCompact=true DropTurns=1 KeepTurns=0", oneTurn)
		}
	})

	t.Run("choose_keep_turns_summarizes_excess_turns_instead_of_silently_dropping", func(t *testing.T) {
		manager := seededInMemoryManager(t,
			chat.Turn{User: "u1", Assistant: strings.Repeat("a", 800)},
			chat.Turn{User: "u2", Assistant: strings.Repeat("b", 800)},
			chat.Turn{User: "u3", Assistant: strings.Repeat("c", 800)},
			chat.Turn{User: "u4", Assistant: strings.Repeat("d", 800)},
			chat.Turn{User: "u5", Assistant: strings.Repeat("e", 800)},
		)
		cfg := config.SessionConfig{
			Enabled:                true,
			AutoCompact:            true,
			CompactThresholdTurns:  20,
			CompactKeepTurns:       8,
			CompactThresholdTokens: 500,
			CompactTargetTokens:    300,
		}
		var captured model.Request
		compacted, err := MaybeAutoCompact(context.Background(), manager, cfg, fakeGatewayWithCapture{
			capture:  &captured,
			response: "compact-summary",
		}, "m")
		if err != nil {
			t.Fatalf("MaybeAutoCompact() error = %v", err)
		}
		if !compacted {
			t.Fatal("expected MaybeAutoCompact to compact 5-turn over-budget session")
		}
		// Turns u1..u4 must have been summarized into the compaction prompt, NOT silently dropped.
		promptText := captured.Messages[0].Text()
		for _, wantUser := range []string{"u1", "u2", "u3", "u4"} {
			if !strings.Contains(promptText, wantUser) {
				t.Errorf("compaction prompt missed turn %q (would be silently dropped): %s", wantUser, promptText)
			}
		}
		ctx := manager.BuildContext()
		if len(ctx.Transcript) != 1 || ctx.Transcript[0].User != "u5" {
			t.Fatalf("post-compaction Transcript = %#v, want only [u5]", ctx.Transcript)
		}
		if got := model.EstimateMessagesTokens(ctx.Messages); got > cfg.CompactTargetTokens {
			t.Fatalf("post-compaction tokens = %d, want <= %d", got, cfg.CompactTargetTokens)
		}
	})

	t.Run("fit_compacted_messages_preserves_user_prompt_and_shrinks_huge_tool_result", func(t *testing.T) {
		call := tool.Call{ID: "call-huge", Name: "read", Args: map[string]any{"path": "big.log"}}
		msgs := []model.Message{
			model.TextMessage(model.UserRole, prompt.BuildCompactionSummaryMessage("summary")),
			model.TextMessage(model.UserRole, "analyze the log failure"),
			{
				Role:  model.ModelRole,
				Parts: []model.Part{{ToolCall: &call}},
			},
			{
				Role: model.UserRole,
				Parts: []model.Part{{
					ToolResult: &tool.Result{
						CallID: call.ID,
						Name:   call.Name,
						Parts:  []tool.ContentPart{tool.TextPart(strings.Repeat("log-line\n", 4000))},
					},
				}},
			},
		}

		fitted := fitCompactedMessages(msgs, 200)
		if got := model.EstimateMessagesTokens(fitted); got > 200 {
			t.Fatalf("fitCompactedMessages tokens = %d, want <= 200", got)
		}
		foundPrompt := false
		foundCall := false
		foundOmittedResult := false
		for _, msg := range fitted {
			if strings.Contains(msg.Text(), "analyze the log failure") {
				foundPrompt = true
			}
			for _, part := range msg.Parts {
				if part.ToolCall != nil && part.ToolCall.ID == call.ID {
					foundCall = true
				}
				if part.ToolResult != nil && part.ToolResult.CallID == call.ID {
					if strings.Contains(part.ToolResult.Text(), "Earlier tool result omitted") {
						foundOmittedResult = true
					}
				}
			}
		}
		if !foundPrompt {
			t.Fatalf("fitCompactedMessages deleted active user prompt: %#v", fitted)
		}
		if !foundCall || !foundOmittedResult {
			t.Fatalf("expected preserved tool call + omitted tool result, got foundCall=%v foundOmittedResult=%v msgs=%#v", foundCall, foundOmittedResult, fitted)
		}
	})

	t.Run("zero_turn_tool_heavy_session_auto_compacts_in_flight", func(t *testing.T) {
		manager := InMemory(t.TempDir())
		call := tool.Call{ID: "call-1", Name: "read", Args: map[string]any{"path": "huge.txt"}}
		_, _ = manager.AppendPrompt("inspect huge.txt")
		_, _ = manager.AppendModelResponse(model.Response{
			Message: model.Message{
				Role:  model.ModelRole,
				Parts: []model.Part{{ToolCall: &call}},
			},
			ToolCalls: []tool.Call{call},
		})
		_, _ = manager.AppendToolResult("huge output", model.Message{
			Role: model.UserRole,
			Parts: []model.Part{{
				ToolResult: &tool.Result{
					CallID: call.ID,
					Name:   call.Name,
					Parts:  []tool.ContentPart{tool.TextPart(strings.Repeat("data", 8000))},
				},
			}},
		})

		cfg := config.SessionConfig{
			Enabled:                true,
			AutoCompact:            true,
			CompactThresholdTurns:  20,
			CompactKeepTurns:       8,
			CompactThresholdTokens: 1000,
			CompactTargetTokens:    300,
		}
		req := model.Request{
			ModelID:  "m",
			Messages: manager.BuildContext().Messages,
		}
		var captured model.Request
		compactedReq, compacted, err := MaybeCompactRequest(context.Background(), manager, cfg, fakeGatewayWithCapture{
			capture:  &captured,
			response: "summarized huge.txt findings",
		}, req)
		if err != nil {
			t.Fatalf("MaybeCompactRequest() error = %v", err)
		}
		if !compacted {
			t.Fatal("expected 0-turn tool-heavy session to compact")
		}
		if len(captured.Messages) == 0 || !strings.Contains(captured.Messages[0].Text(), "inspect huge.txt") {
			t.Fatalf("in-flight compaction prompt missed context: %#v", captured.Messages)
		}
		if got := model.EstimateMessagesTokens(compactedReq.Messages); got > cfg.CompactTargetTokens {
			t.Fatalf("compacted request tokens = %d, want <= %d", got, cfg.CompactTargetTokens)
		}
		foundPrompt := false
		for _, msg := range compactedReq.Messages {
			if strings.Contains(msg.Text(), "inspect huge.txt") {
				foundPrompt = true
				break
			}
		}
		if !foundPrompt {
			t.Fatalf("active user prompt lost in 0-turn compaction: %#v", compactedReq.Messages)
		}
	})

	t.Run("narrated_tool_call_and_oversized_tool_result_preserves_prompt_and_pairing", func(t *testing.T) {
		for _, withPriorTurn := range []bool{false, true} {
			name := "turn1_in_flight"
			if withPriorTurn {
				name = "after_prior_completed_turn"
			}
			t.Run(name, func(t *testing.T) {
				manager := InMemory(t.TempDir())
				if withPriorTurn {
					seedManagerTurns(t, manager, chat.Turn{User: "earlier", Assistant: "done earlier"})
				}
				call := tool.Call{ID: "call-narrated", Name: "read", Args: map[string]any{"path": "huge.log"}}
				_, _ = manager.AppendPrompt("debug huge.log crash")
				_, _ = manager.AppendModelResponse(model.Response{
					Message: model.Message{
						Role: model.ModelRole,
						Parts: []model.Part{
							{Text: "Let me inspect huge.log first."},
							{ToolCall: &call},
						},
					},
					Text:      "Let me inspect huge.log first.",
					ToolCalls: []tool.Call{call},
				})
				_, _ = manager.AppendToolResult("huge log output", model.Message{
					Role: model.UserRole,
					Parts: []model.Part{
						{Text: "tool context"},
						{ToolResult: &tool.Result{
							CallID: call.ID,
							Name:   call.Name,
							Parts:  []tool.ContentPart{tool.TextPart(strings.Repeat("err-line\n", 4000))},
						}},
					},
				})

				// Verify the narrated tool-call turn was NOT falsely closed as a completed turn.
				wantCompleted := 0
				if withPriorTurn {
					wantCompleted = 1
				}
				if got := len(manager.BuildContext().Transcript); got != wantCompleted {
					t.Fatalf("pre-compaction Transcript len = %d, want %d (narrated tool-call turn must remain in-flight)", got, wantCompleted)
				}

				cfg := config.SessionConfig{
					Enabled:                true,
					AutoCompact:            true,
					CompactThresholdTurns:  20,
					CompactKeepTurns:       8,
					CompactThresholdTokens: 1000,
					CompactTargetTokens:    300,
				}
				req := model.Request{
					ModelID:  "m",
					Messages: manager.BuildContext().Messages,
				}
				compactedReq, compacted, err := MaybeCompactRequest(context.Background(), manager, cfg, fakeGateway{
					response: "compacted summary",
				}, req)
				if err != nil {
					t.Fatalf("MaybeCompactRequest() error = %v", err)
				}
				if !compacted {
					t.Fatal("expected narrated tool-call + oversized tool-result turn to compact")
				}
				if got := model.EstimateMessagesTokens(compactedReq.Messages); got > cfg.CompactTargetTokens {
					t.Fatalf("compacted request tokens = %d, want <= %d", got, cfg.CompactTargetTokens)
				}

				promptIdx, callIdx, resultIdx := -1, -1, -1
				for i, msg := range compactedReq.Messages {
					if msg.Role == model.UserRole && strings.Contains(msg.Text(), "debug huge.log crash") {
						promptIdx = i
					}
					for _, part := range msg.Parts {
						if part.ToolCall != nil && part.ToolCall.ID == call.ID {
							callIdx = i
						}
						if part.ToolResult != nil && part.ToolResult.CallID == call.ID {
							resultIdx = i
						}
					}
				}
				if promptIdx < 0 {
					t.Fatalf("active user prompt dropped: %#v", compactedReq.Messages)
				}
				if callIdx < 0 || resultIdx < 0 {
					t.Fatalf("tool call/result pairing broken (callIdx=%d, resultIdx=%d): %#v", callIdx, resultIdx, compactedReq.Messages)
				}
				if !(promptIdx < callIdx && callIdx < resultIdx) {
					t.Fatalf("unexpected message order (promptIdx=%d, callIdx=%d, resultIdx=%d): %#v", promptIdx, callIdx, resultIdx, compactedReq.Messages)
				}
			})
		}
	})

	t.Run("truncate_message_strips_images_and_respects_utf8_boundaries", func(t *testing.T) {
		// Multi-byte UTF-8 truncation must never produce invalid UTF-8.
		multiByte := strings.Repeat("café😀", 200)
		truncated := truncateMessageToTokens(model.TextMessage(model.UserRole, multiByte), 30)
		if !utf8.ValidString(truncated.Text()) {
			t.Fatalf("truncated text contains invalid UTF-8: %q", truncated.Text())
		}
		if got := model.EstimateMessageTokens(truncated); got > 30 {
			t.Fatalf("truncated tokens = %d, want <= 30", got)
		}

		// Image message with short caption must strip image part to meet targetTokens.
		imgMsg := model.MessageWithImages(model.UserRole, "short", []tool.ContentPart{
			tool.ImagePart("image/png", strings.Repeat("A", 100000)),
		})
		truncatedImg := truncateMessageToTokens(imgMsg, 50)
		if messageHasImage(truncatedImg) {
			t.Fatalf("expected image part to be omitted: %#v", truncatedImg)
		}
		if got := model.EstimateMessageTokens(truncatedImg); got > 50 {
			t.Fatalf("truncated image message tokens = %d, want <= 50", got)
		}
		if !strings.Contains(truncatedImg.Text(), "[image omitted after compaction]") {
			t.Fatalf("truncated image text = %q", truncatedImg.Text())
		}
	})

	t.Run("large_base64_image_does_not_trigger_premature_turn1_compaction", func(t *testing.T) {
		manager := InMemory(t.TempDir())
		_, _ = manager.AppendPromptWithImages("what is in this screenshot?", []tool.ContentPart{
			tool.ImagePart("image/png", strings.Repeat("B", 1_000_000)),
		})
		_, _ = manager.AppendModelResponse(model.Response{
			Message: model.TextMessage(model.ModelRole, "it shows a terminal"),
			Text:    "it shows a terminal",
		})
		cfg := config.SessionConfig{
			Enabled:                true,
			AutoCompact:            true,
			CompactThresholdTurns:  20,
			CompactKeepTurns:       8,
			CompactThresholdTokens: 12000,
			CompactTargetTokens:    6000,
		}
		compacted, err := MaybeAutoCompact(context.Background(), manager, cfg, fakeGateway{response: "summary"}, "m")
		if err != nil {
			t.Fatalf("MaybeAutoCompact() error = %v", err)
		}
		if compacted {
			t.Fatal("single image turn (~1600 tokens) should not trigger 12000-token compaction")
		}
	})
}

func TestRepro_BUG_21(t *testing.T) {
	t.Run("tree_preserves_nested_children_and_forks", func(t *testing.T) {
		manager := InMemory(t.TempDir())
		u1, _ := manager.AppendPrompt("u1")
		a1, _ := manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "a1"), Text: "a1"})
		u2, _ := manager.AppendPrompt("u2")
		_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "a2"), Text: "a2"})

		if err := manager.MoveLeaf(u1.ID); err != nil {
			t.Fatalf("MoveLeaf() error = %v", err)
		}
		forkPrompt, _ := manager.AppendPrompt("fork-u")

		roots := manager.Tree()
		if len(roots) != 1 {
			t.Fatalf("Tree() roots len = %d, want 1", len(roots))
		}
		if roots[0].Entry.ID != u1.ID {
			t.Fatalf("root ID = %q, want %q", roots[0].Entry.ID, u1.ID)
		}
		if len(roots[0].Children) != 2 {
			t.Fatalf("root.Children len = %d, want 2 (a1 and fork-u)", len(roots[0].Children))
		}
		if roots[0].Children[0].Entry.ID != a1.ID || roots[0].Children[1].Entry.ID != forkPrompt.ID {
			t.Fatalf("root.Children = %#v", roots[0].Children)
		}
		if len(roots[0].Children[0].Children) != 1 || roots[0].Children[0].Children[0].Entry.ID != u2.ID {
			t.Fatalf("a1.Children = %#v, want [u2]", roots[0].Children[0].Children)
		}
		if len(roots[0].Children[0].Children[0].Children) != 1 {
			t.Fatalf("u2.Children = %#v, want [a2]", roots[0].Children[0].Children[0].Children)
		}
	})

	t.Run("create_branched_session_and_set_session_file_do_not_double_nest", func(t *testing.T) {
		cwd := t.TempDir()
		manager, err := Create(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		u1, _ := manager.AppendPrompt("u1")
		_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "a1"), Text: "a1"})
		_, _ = manager.AppendPrompt("u2")
		_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "a2"), Text: "a2"})

		branchedPath, err := manager.CreateBranchedSession(u1.ID)
		if err != nil {
			t.Fatalf("CreateBranchedSession() error = %v", err)
		}
		if filepath.Dir(branchedPath) != manager.SessionDir() {
			t.Fatalf("branched path dir = %q, want %q (double-nested!)", filepath.Dir(branchedPath), manager.SessionDir())
		}

		list, err := List(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if len(list) != 2 {
			t.Fatalf("List() len = %d, want 2 (original + branched)", len(list))
		}

		if err := manager.SetSessionFile(branchedPath); err != nil {
			t.Fatalf("SetSessionFile() error = %v", err)
		}
		if manager.SessionDir() != filepath.Dir(branchedPath) {
			t.Fatalf("after SetSessionFile, SessionDir = %q, want %q", manager.SessionDir(), filepath.Dir(branchedPath))
		}

		// Second branch from the switched manager must also remain in the same dir.
		branchedPath2, err := manager.CreateBranchedSession(u1.ID)
		if err != nil {
			t.Fatalf("second CreateBranchedSession() error = %v", err)
		}
		if filepath.Dir(branchedPath2) != filepath.Dir(branchedPath) {
			t.Fatalf("second branched path dir = %q, want %q", filepath.Dir(branchedPath2), filepath.Dir(branchedPath))
		}
	})

	t.Run("list_all_finds_sessions_under_default_xdg_state_layout", func(t *testing.T) {
		stateHome := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateHome)

		ws1 := filepath.Join(t.TempDir(), "ws1")
		ws2 := filepath.Join(t.TempDir(), "ws2")
		_ = os.MkdirAll(ws1, 0o755)
		_ = os.MkdirAll(ws2, 0o755)

		m1, err := Create(ws1, "")
		if err != nil {
			t.Fatalf("Create(ws1) error = %v", err)
		}
		_, _ = m1.AppendPrompt("hello ws1")
		_, _ = m1.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "hi 1"), Text: "hi 1"})

		m2, err := Create(ws2, "")
		if err != nil {
			t.Fatalf("Create(ws2) error = %v", err)
		}
		_, _ = m2.AppendPrompt("hello ws2")
		_, _ = m2.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "hi 2"), Text: "hi 2"})

		// Add a corrupt session file in ws1's default sessions dir too.
		corrupt := filepath.Join(m1.SessionDir(), "corrupt.jsonl")
		if err := os.WriteFile(corrupt, []byte("not json at all\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(corrupt) error = %v", err)
		}

		all, err := ListAll(ws1, "")
		if err != nil {
			t.Fatalf("ListAll() error = %v", err)
		}
		if len(all) != 2 {
			t.Fatalf("ListAll() len = %d, want 2: %#v", len(all), all)
		}
	})

	t.Run("list_and_continue_recent_tolerate_corrupt_session_files", func(t *testing.T) {
		cwd := t.TempDir()
		manager, err := Create(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		_, _ = manager.AppendPrompt("valid")
		_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "reply"), Text: "reply"})

		if err := os.WriteFile(filepath.Join(manager.SessionDir(), "bad-header.jsonl"), []byte(`{"type":"message","id":"x"}`+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(manager.SessionDir(), "empty.jsonl"), nil, 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		list, err := List(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if len(list) != 1 || list[0].ID != manager.SessionID() {
			t.Fatalf("List() = %#v, want 1 valid session", list)
		}

		continued, err := ContinueRecent(cwd, ".fritz/sessions")
		if err != nil {
			t.Fatalf("ContinueRecent() error = %v", err)
		}
		if continued.SessionID() != manager.SessionID() {
			t.Fatalf("ContinueRecent() ID = %q, want %q", continued.SessionID(), manager.SessionID())
		}
	})
}

func TestManagerMetadataSessionRefAndStats(t *testing.T) {
	var nilMgr *Manager
	if ref := nilMgr.SessionRef(); ref != (Ref{}) {
		t.Fatalf("nil.SessionRef() = %#v", ref)
	}
	if meta := nilMgr.Metadata(); meta != (Metadata{}) {
		t.Fatalf("nil.Metadata() = %#v", meta)
	}

	cwd := t.TempDir()
	manager, err := Create(cwd, ".fritz/sessions")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	_, _ = manager.AppendPrompt("first")
	_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "second"), Text: "second"})
	_, _ = manager.AppendPrompt("third")
	_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "fourth"), Text: "fourth"})

	ref := manager.SessionRef()
	meta := manager.Metadata()
	stats := manager.Stats()

	if ref.ID != stats.ID || ref.Path != stats.Path {
		t.Fatalf("SessionRef() = %#v, Stats() = (%q, %q)", ref, stats.ID, stats.Path)
	}
	if meta.ID != stats.ID || meta.Path != stats.Path || meta.Cwd != cwd || !meta.Persisted || meta.LeafID != manager.LeafID() {
		t.Fatalf("Metadata() = %#v", meta)
	}
	if meta.Created.IsZero() || meta.Modified.IsZero() {
		t.Fatalf("Metadata timestamps should be populated: %#v", meta)
	}
	if stats.FirstMessage != "first" || stats.AllMessagesText != "first\nsecond\nthird\nfourth" {
		t.Fatalf("Stats() = %#v", stats)
	}
}

func TestManagerConcurrentAccessRace(t *testing.T) {
	cwd := t.TempDir()
	manager, err := Create(cwd, ".fritz/sessions")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	_, _ = manager.AppendPrompt("init")
	_, _ = manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "ready"), Text: "ready"})

	var wg sync.WaitGroup
	// Concurrent writer goroutines
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				_, _ = manager.AppendPrompt("prompt")
				_, _ = manager.AppendModelResponse(model.Response{
					Message: model.TextMessage(model.ModelRole, "reply"),
					Text:    "reply",
				})
			}
		}(w)
	}
	// Concurrent reader goroutines
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_ = manager.SessionRef()
				_ = manager.Metadata()
				_ = manager.Stats()
				_ = manager.BuildContext()
				_ = manager.Branch("")
				_ = manager.Tree()
				_ = manager.Entries()
				_ = manager.LeafID()
			}
		}()
	}
	wg.Wait()
}

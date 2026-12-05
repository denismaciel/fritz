package terminalui

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"fritz/internal/agent"
	"fritz/internal/tool"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestResizeInputTracksLineCountWithCap(t *testing.T) {
	model := NewModel(nil)

	model.input.SetValue("one")
	model.resizeInput()
	if model.input.Height() != 1 {
		t.Fatalf("height = %d", model.input.Height())
	}

	model.input.SetValue("one\ntwo\nthree")
	model.resizeInput()
	if model.input.Height() != 3 {
		t.Fatalf("height = %d", model.input.Height())
	}

	model.input.SetValue("1\n2\n3\n4\n5\n6\n7\n8")
	model.resizeInput()
	if model.input.Height() != 8 {
		t.Fatalf("height = %d", model.input.Height())
	}
}

func TestResizeInputTracksSoftWrappedLinesWithCap(t *testing.T) {
	model := NewModel(nil)
	model.input.SetWidth(12)

	model.input.SetValue("1234567890 1234567890 1234567890")
	model.resizeInput()
	if model.input.Height() <= 1 {
		t.Fatalf("height = %d", model.input.Height())
	}

	model.input.SetValue(strings.Repeat("1234567890 ", 20))
	model.resizeInput()
	if model.input.Height() <= 6 {
		t.Fatalf("height = %d", model.input.Height())
	}
}

func TestResizeInputCapsToAvailableTerminalHeight(t *testing.T) {
	model := NewModel(nil)
	model.height = 12
	model.input.SetWidth(12)

	model.input.SetValue(strings.Repeat("1234567890 ", 20))
	model.resizeInput()
	if model.input.Height() != 7 {
		t.Fatalf("height = %d", model.input.Height())
	}
}

func TestRenderInputBoxShowsPendingImages(t *testing.T) {
	rendered := renderInputBox("hello", []tool.ContentPart{
		tool.ImagePart("image/png", base64.StdEncoding.EncodeToString([]byte("x"))),
	})
	plain := ansi.Strip(rendered)
	for _, want := range []string{"hello", "[Image #1] image/png"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("rendered = %q missing %q", plain, want)
		}
	}
}

func TestNewModelRemovesShortcutHelpFromPlaceholder(t *testing.T) {
	model := NewModel(nil)
	if model.input.Placeholder != "Type a prompt." {
		t.Fatalf("placeholder = %q", model.input.Placeholder)
	}
}

func TestInputPlaceholderUsesLightReadableStyle(t *testing.T) {
	model := NewModel(nil)
	if got := model.input.FocusedStyle.Text.GetForeground(); got != lipgloss.Color("0") {
		t.Fatalf("text foreground = %#v", got)
	}
	if got := model.input.FocusedStyle.Text.GetBackground(); got != lipgloss.Color("15") {
		t.Fatalf("text background = %#v", got)
	}
	if got := model.input.FocusedStyle.Placeholder.GetForeground(); got != lipgloss.Color("8") {
		t.Fatalf("placeholder foreground = %#v", got)
	}
	if got := model.input.FocusedStyle.Placeholder.GetBackground(); got != lipgloss.Color("15") {
		t.Fatalf("placeholder background = %#v", got)
	}
}

func TestViewShowsConfiguredModelInFooter(t *testing.T) {
	runtime := &agent.Runtime{}
	setRuntimeModelID(t, runtime, "gpt-test")
	model := NewModel(runtime)

	view := model.View()
	if !strings.Contains(view, "Model: gpt-test") {
		t.Fatalf("view = %q", view)
	}
}

func TestViewShowsRunningStateAlongsideModel(t *testing.T) {
	runtime := &agent.Runtime{}
	setRuntimeModelID(t, runtime, "gemini-test")
	model := NewModel(runtime)
	model.activeRunID = "run-1"

	view := model.View()
	// The first spinner frame is ⠋
	if !strings.Contains(ansi.Strip(view), "Model: gemini-test | ⠋") {
		t.Fatalf("view = %q", view)
	}
}

func TestRenderItemColorsToolDiffPreview(t *testing.T) {
	rendered := renderItem(Item{
		Kind:          ItemTool,
		Title:         "edit path=\"README.md\"",
		Preview:       " context\n-before\n+after",
		PreviewIsDiff: true,
	}, 40)

	plain := ansi.Strip(rendered)
	for _, want := range []string{"[tool] edit path=\"README.md\"", " context", "-before", "+after"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("rendered = %q missing %q", plain, want)
		}
	}
	if strings.Contains(plain, "Successfully replaced") {
		t.Fatalf("rendered = %q", plain)
	}
}

func TestRenderItemLeavesNonDiffToolPreviewUnstyled(t *testing.T) {
	rendered := renderItem(Item{
		Kind:    ItemTool,
		Title:   "read path=\"README.md\"",
		Preview: "- bullet\n- bullet two",
	}, 40)

	plain := ansi.Strip(rendered)
	for _, want := range []string{"- bullet", "- bullet two"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("rendered = %q missing %q", plain, want)
		}
	}
}

func TestSyncViewportFollowsWhenAtBottom(t *testing.T) {
	model := modelWithTranscript(8)
	model.viewport.GotoBottom()
	before := model.viewport.YOffset

	model.state = model.state.AddUserPrompt("new line")
	model.syncViewport()

	if model.viewport.YOffset <= before {
		t.Fatalf("YOffset = %d, want greater than %d", model.viewport.YOffset, before)
	}
	if !model.viewport.AtBottom() {
		t.Fatalf("viewport should stay at bottom, YOffset = %d", model.viewport.YOffset)
	}
}

func TestSyncViewportPreservesManualScrollDuringUpdates(t *testing.T) {
	model := modelWithTranscript(12)
	model.viewport.GotoBottom()
	model.viewport.PageUp()
	before := model.viewport.YOffset

	model.state = model.state.AddUserPrompt("new line")
	model.syncViewport()

	if model.viewport.YOffset != before {
		t.Fatalf("YOffset = %d, want %d", model.viewport.YOffset, before)
	}
	if model.viewport.AtBottom() {
		t.Fatal("viewport should remain pinned above bottom")
	}
}

func TestPageKeysScrollTranscript(t *testing.T) {
	model := modelWithTranscript(12)
	model.viewport.GotoBottom()
	before := model.viewport.YOffset

	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	model = updated.(Model)

	if model.viewport.YOffset >= before {
		t.Fatalf("pgup YOffset = %d, want less than %d", model.viewport.YOffset, before)
	}

	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	model = updated.(Model)

	if model.viewport.YOffset <= 0 {
		t.Fatalf("pgdown YOffset = %d, want positive", model.viewport.YOffset)
	}
}

func TestMouseWheelScrollsTranscript(t *testing.T) {
	model := modelWithTranscript(12)
	model.viewport.GotoBottom()
	before := model.viewport.YOffset

	updated, _ := model.Update(tea.MouseMsg{
		Type:   tea.MouseWheelUp,
		Button: tea.MouseButtonWheelUp,
		Action: tea.MouseActionPress,
	})
	model = updated.(Model)

	if model.viewport.YOffset >= before {
		t.Fatalf("wheel up YOffset = %d, want less than %d", model.viewport.YOffset, before)
	}

	updated, _ = model.Update(tea.MouseMsg{
		Type:   tea.MouseWheelDown,
		Button: tea.MouseButtonWheelDown,
		Action: tea.MouseActionPress,
	})
	model = updated.(Model)

	if model.viewport.YOffset <= 0 {
		t.Fatalf("wheel down YOffset = %d, want positive", model.viewport.YOffset)
	}
}

func modelWithTranscript(items int) Model {
	model := NewModel(nil)
	model.viewport.Width = 40
	model.viewport.Height = 4
	for i := range items {
		model.state = model.state.AddUserPrompt(fmt.Sprintf("line %02d", i+1))
	}
	model.syncViewportAtBottom()
	return model
}

type fakeTUIRuntime struct {
	mu           sync.Mutex
	modelID      string
	submittedReq []agent.RunRequest
	submittedCtx []context.Context
	canceledIDs  []string
	resetCount   int
	submitFn     func(ctx context.Context, req agent.RunRequest) (agent.RunHandle, error)
}

func (f *fakeTUIRuntime) Submit(ctx context.Context, req agent.RunRequest) (agent.RunHandle, error) {
	f.mu.Lock()
	f.submittedReq = append(f.submittedReq, req)
	f.submittedCtx = append(f.submittedCtx, ctx)
	fn := f.submitFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	events := make(chan agent.Event)
	done := make(chan agent.RunResult, 1)
	close(events)
	done <- agent.RunResult{}
	close(done)
	return agent.RunHandle{ID: "local-1", Events: events, Done: done}, nil
}

func (f *fakeTUIRuntime) Reset() {
	f.mu.Lock()
	f.resetCount++
	f.mu.Unlock()
}

func (f *fakeTUIRuntime) CancelRun(runID string) bool {
	f.mu.Lock()
	f.canceledIDs = append(f.canceledIDs, runID)
	f.mu.Unlock()
	return true
}

func (f *fakeTUIRuntime) ModelID() string {
	if f.modelID == "" {
		return "fake-model"
	}
	return f.modelID
}

func TestUpdateIdleDoesNotTick(t *testing.T) {
	model := NewModel(&fakeTUIRuntime{})
	if cmd := model.Init(); cmd != nil {
		t.Fatal("Init() should return nil when idle")
	}

	updated, cmd := model.Update(tickMsg(time.Now()))
	if cmd != nil {
		t.Fatal("tickMsg should not reschedule tick when idle")
	}
	model = updated.(Model)

	model.activeRunID = "run-1"
	_, cmd = model.Update(tickMsg(time.Now()))
	if cmd == nil {
		t.Fatal("tickMsg should reschedule tick while activeRunID is set")
	}
}

func TestUpdateWindowResizeClampsZeroNegativeAndFitsWidthHeight(t *testing.T) {
	model := NewModel(&fakeTUIRuntime{})
	model.state = model.state.AddUserPrompt("hello world")

	// Zero and negative sizes must not panic or produce negative viewport dimensions.
	for _, size := range []tea.WindowSizeMsg{
		{Width: 0, Height: 0},
		{Width: -10, Height: -5},
		{Width: 4, Height: 4},
	} {
		updated, _ := model.Update(size)
		model = updated.(Model)
		if model.viewport.Width < 0 || model.viewport.Height < 1 {
			t.Fatalf("size %+v produced invalid viewport %dx%d", size, model.viewport.Width, model.viewport.Height)
		}
		_ = model.View()
	}

	// Normal size with multiline text and pending images must not overflow width or height.
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 30, Height: 14})
	model = updated.(Model)
	model.input.SetValue("line 1\nline 2\nline 3")
	model.pendingImgs = []tool.ContentPart{
		tool.ImagePart("image/png", "Zm9v"),
		tool.ImagePart("image/jpeg", "YmFy"),
	}
	model.resizeInput()
	model.syncViewport()

	view := model.View()
	lines := strings.Split(view, "\n")
	if len(lines) > 14 {
		t.Fatalf("rendered height = %d lines, exceeds terminal height 14:\n%s", len(lines), view)
	}
	for i, line := range lines {
		if w := lipgloss.Width(line); w > 30 {
			t.Fatalf("line %d width = %d exceeds terminal width 30: %q", i, w, ansi.Strip(line))
		}
	}
}

func TestUpdateLoopRunStartedUpdatesActiveIDAndEscCancelsRealID(t *testing.T) {
	parentCtx, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()

	eventsCh := make(chan agent.Event, 4)
	doneCh := make(chan agent.RunResult, 1)
	rt := &fakeTUIRuntime{
		submitFn: func(ctx context.Context, req agent.RunRequest) (agent.RunHandle, error) {
			return agent.RunHandle{
				ID:     "remote-000001",
				Events: eventsCh,
				Done:   doneCh,
			}, nil
		},
	}

	model := NewModelWithContextAndState(parentCtx, rt, NewState())
	defer model.Shutdown()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	model = updated.(Model)
	model.input.SetValue("check @README.md")

	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(Model)
	if cmd == nil {
		t.Fatal("expected async command on submit")
	}
	if model.activeRunID != "remote-000001" {
		t.Fatalf("activeRunID = %q, want remote-000001", model.activeRunID)
	}

	rt.mu.Lock()
	if len(rt.submittedReq) != 1 || !rt.submittedReq[0].ExpandFiles {
		rt.mu.Unlock()
		t.Fatalf("expected interactive TUI submit to set ExpandFiles=true, got %#v", rt.submittedReq)
	}
	rt.mu.Unlock()

	// Receive RUN_STARTED with server's real run ID.
	eventsCh <- agent.Event{Kind: agent.EventRunStarted, RunID: "server-run-99"}
	msg := <-model.events
	updated, _ = model.Update(msg)
	model = updated.(Model)
	if model.activeRunID != "server-run-99" {
		t.Fatalf("activeRunID after EventRunStarted = %q, want server-run-99", model.activeRunID)
	}

	// Pressing esc must cancel using the real server run ID.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(Model)

	rt.mu.Lock()
	canceled := append([]string(nil), rt.canceledIDs...)
	rt.mu.Unlock()
	if len(canceled) != 1 || canceled[0] != "server-run-99" {
		t.Fatalf("canceledIDs = %#v, want [server-run-99]", canceled)
	}

	close(eventsCh)
	doneCh <- agent.RunResult{}
	close(doneCh)
	doneMsg := <-model.events
	updated, _ = model.Update(doneMsg)
	model = updated.(Model)
	if model.activeRunID != "" {
		t.Fatalf("activeRunID after runDoneMsg = %q, want empty", model.activeRunID)
	}
}

func TestUpdateLoopSurfacesTransportErrorOnRunDone(t *testing.T) {
	model := NewModel(&fakeTUIRuntime{})
	model.activeRunID = "run-1"

	updated, _ := model.Update(runDoneMsg{result: agent.RunResult{Err: errors.New("stream reset by peer")}})
	model = updated.(Model)

	if model.activeRunID != "" {
		t.Fatalf("activeRunID = %q, want empty", model.activeRunID)
	}
	if len(model.state.Items) != 1 || model.state.Items[0].Kind != ItemStatus || !strings.Contains(model.state.Items[0].Text, "stream reset by peer") {
		t.Fatalf("expected visible transport error item, got %#v", model.state.Items)
	}

	// If EventRunFailed already surfaced the error, runDoneMsg must not duplicate it.
	model = NewModel(&fakeTUIRuntime{})
	model.activeRunID = "run-2"
	updated, _ = model.Update(agentEventMsg{event: agent.Event{ID: "e1", Kind: agent.EventRunFailed, Error: "boom"}})
	model = updated.(Model)
	updated, _ = model.Update(runDoneMsg{result: agent.RunResult{Err: errors.New("boom")}})
	model = updated.(Model)
	if len(model.state.Items) != 1 {
		t.Fatalf("expected single error item without duplication, got %#v", model.state.Items)
	}
}

func TestUpdateLoopCtrlLIgnoredMidRunAndCtrlCCancelsAndDrains(t *testing.T) {
	eventsCh := make(chan agent.Event)
	doneCh := make(chan agent.RunResult, 1)
	var runCtx context.Context
	rt := &fakeTUIRuntime{
		submitFn: func(ctx context.Context, req agent.RunRequest) (agent.RunHandle, error) {
			runCtx = ctx
			go func() {
				<-ctx.Done()
				close(eventsCh)
				doneCh <- agent.RunResult{Err: ctx.Err()}
				close(doneCh)
			}()
			return agent.RunHandle{
				ID:     "run-blocking",
				Events: eventsCh,
				Done:   doneCh,
			}, nil
		},
	}

	model := NewModel(rt)
	model.input.SetValue("long task")
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(Model)

	// ctrl+l must be ignored while a run is active.
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlL})
	model = updated.(Model)
	rt.mu.Lock()
	resets := rt.resetCount
	rt.mu.Unlock()
	if resets != 0 {
		t.Fatalf("Reset() called %d times mid-run, want 0", resets)
	}

	// ctrl+c must cancel the active run and quit cleanly.
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	model = updated.(Model)
	if cmd == nil {
		t.Fatal("expected tea.Quit cmd on ctrl+c")
	}
	if runCtx == nil || runCtx.Err() == nil {
		t.Fatal("expected run context to be canceled on ctrl+c")
	}
	rt.mu.Lock()
	canceled := append([]string(nil), rt.canceledIDs...)
	rt.mu.Unlock()
	if len(canceled) == 0 || canceled[0] != "run-blocking" {
		t.Fatalf("expected CancelRun(run-blocking) on ctrl+c, got %#v", canceled)
	}

	// Shutdown must drain the forwarding goroutine cleanly without double-canceling.
	model.Shutdown()

	rt.mu.Lock()
	canceledAfterShutdown := append([]string(nil), rt.canceledIDs...)
	rt.mu.Unlock()
	if len(canceledAfterShutdown) != 1 || canceledAfterShutdown[0] != "run-blocking" {
		t.Fatalf("expected exactly one CancelRun call after ctrl+c + Shutdown, got %#v", canceledAfterShutdown)
	}
}

package terminalui

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"fritz/internal/agent"
	"fritz/internal/brand"
	"fritz/internal/tool"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type agentEventMsg struct{ event agent.Event }
type runDoneMsg struct{ result agent.RunResult }
type runErrMsg struct{ err error }
type tickMsg time.Time

func tick() tea.Cmd {
	return tea.Tick(time.Millisecond*32, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

type pasteClipboardResultMsg struct {
	result clipboardPasteResult
	err    error
}

type runLifecycle struct {
	mu        sync.Mutex
	parentCtx context.Context
	runID     string
	runCancel context.CancelFunc
	stopCh    chan struct{}
	stopped   bool
	wg        sync.WaitGroup
}

func newRunLifecycle(ctx context.Context) *runLifecycle {
	if ctx == nil {
		ctx = context.Background()
	}
	return &runLifecycle{
		parentCtx: ctx,
		stopCh:    make(chan struct{}),
	}
}

func (l *runLifecycle) startRun(runtime Runtime, req agent.RunRequest, events chan<- tea.Msg) (agent.RunHandle, error) {
	if l == nil {
		return runtime.Submit(context.Background(), req)
	}
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		return agent.RunHandle{}, context.Canceled
	}
	runCtx, runCancel := context.WithCancel(l.parentCtx)
	l.mu.Unlock()

	handle, err := runtime.Submit(runCtx, req)
	if err != nil {
		runCancel()
		return agent.RunHandle{}, err
	}

	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		runCancel()
		if runtime != nil && handle.ID != "" {
			runtime.CancelRun(handle.ID)
		}
		drainHandle(handle, false)
		return agent.RunHandle{}, context.Canceled
	}
	l.runID = handle.ID
	l.runCancel = runCancel
	stopCh := l.stopCh
	l.wg.Add(1)
	l.mu.Unlock()

	go func() {
		doneRead := false
		defer l.wg.Done()
		defer func() {
			drainHandle(handle, doneRead)
		}()

		for event := range handle.Events {
			select {
			case events <- agentEventMsg{event: event}:
			case <-stopCh:
				return
			}
		}

		var result agent.RunResult
		if handle.Done != nil {
			result = <-handle.Done
			doneRead = true
		}
		select {
		case events <- runDoneMsg{result: result}:
		case <-stopCh:
		}
	}()

	return handle, nil
}

func drainHandle(handle agent.RunHandle, doneRead bool) {
	if handle.Events != nil {
		for range handle.Events {
		}
	}
	if !doneRead && handle.Done != nil {
		_, _ = <-handle.Done
	}
}

func (l *runLifecycle) setRunID(runID string) {
	if l == nil || runID == "" {
		return
	}
	l.mu.Lock()
	l.runID = runID
	l.mu.Unlock()
}

func (l *runLifecycle) clearRun() {
	if l == nil {
		return
	}
	l.mu.Lock()
	cancel := l.runCancel
	l.runID = ""
	l.runCancel = nil
	l.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (l *runLifecycle) cancelActive(runtime Runtime, fallbackRunID string, forceCancelCtx bool) {
	if l == nil {
		if runtime != nil && fallbackRunID != "" {
			runtime.CancelRun(fallbackRunID)
		}
		return
	}
	l.mu.Lock()
	runID := l.runID
	if runID == "" {
		runID = fallbackRunID
	}
	cancel := l.runCancel
	if forceCancelCtx {
		l.runID = ""
		l.runCancel = nil
	}
	l.mu.Unlock()

	canceledRemote := false
	if runtime != nil && runID != "" {
		canceledRemote = runtime.CancelRun(runID)
	}
	if cancel != nil && (forceCancelCtx || !canceledRemote) {
		cancel()
	}
}

func (l *runLifecycle) shutdown(runtime Runtime) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if !l.stopped {
		l.stopped = true
		close(l.stopCh)
	}
	runID := l.runID
	cancel := l.runCancel
	l.runID = ""
	l.runCancel = nil
	l.mu.Unlock()

	if runtime != nil && runID != "" {
		runtime.CancelRun(runID)
	}
	if cancel != nil {
		cancel()
	}
	l.wg.Wait()
}

type Model struct {
	runtime   Runtime
	events    chan tea.Msg
	lifecycle *runLifecycle

	state               State
	viewport            viewport.Model
	input               textarea.Model
	pendingImgs         []tool.ContentPart
	width               int
	height              int
	activeRunID         string
	runSawTerminalError bool
}

type Runtime interface {
	Submit(context.Context, agent.RunRequest) (agent.RunHandle, error)
	Reset()
	CancelRun(runID string) bool
	ModelID() string
}

func NewModel(runtime Runtime) Model {
	return NewModelWithState(runtime, NewState())
}

func NewModelWithState(runtime Runtime, state State) Model {
	return NewModelWithContextAndState(context.Background(), runtime, state)
}

func NewModelWithContextAndState(ctx context.Context, runtime Runtime, state State) Model {
	input := textarea.New()
	input.Placeholder = "Type a prompt."
	input.Focus()
	input.CharLimit = 0
	input.ShowLineNumbers = false
	input.SetHeight(1)
	input.KeyMap.InsertNewline.SetEnabled(true)
	_ = input.Cursor.SetMode(cursor.CursorStatic)
	applyInputStyles(&input)

	vp := viewport.New(80, 20)
	model := Model{
		runtime:   runtime,
		events:    make(chan tea.Msg, 128),
		lifecycle: newRunLifecycle(ctx),
		state:     state,
		viewport:  vp,
		input:     input,
	}
	model.resizeInput()
	return model
}

func (m Model) Shutdown() {
	if m.lifecycle != nil {
		m.lifecycle.shutdown(m.runtime)
	}
}

func applyInputStyles(input *textarea.Model) {
	text := lipgloss.NewStyle().Foreground(lipgloss.Color("0")).Background(lipgloss.Color("15"))
	placeholder := lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Background(lipgloss.Color("15"))
	prompt := lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Background(lipgloss.Color("15"))
	base := lipgloss.NewStyle().Foreground(lipgloss.Color("0")).Background(lipgloss.Color("15"))
	style := textarea.Style{
		Base:        base,
		CursorLine:  base,
		Placeholder: placeholder,
		Prompt:      prompt,
		Text:        text,
	}
	input.FocusedStyle = style
	input.BlurredStyle = style
	input.Cursor.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("15")).Background(lipgloss.Color("0"))
	input.Cursor.TextStyle = text
}

func Run(ctx context.Context, in io.Reader, out io.Writer, runtime Runtime) error {
	return RunWithState(ctx, in, out, runtime, NewState())
}

func RunWithState(ctx context.Context, in io.Reader, out io.Writer, runtime Runtime, state State) error {
	model := NewModelWithContextAndState(ctx, runtime, state)
	defer model.Shutdown()
	program := tea.NewProgram(model,
		tea.WithContext(ctx),
		tea.WithInput(in),
		tea.WithOutput(out),
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
	)
	_, err := program.Run()
	return err
}

func (m Model) Init() tea.Cmd {
	if m.activeRunID != "" {
		return tick()
	}
	return nil
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tickMsg:
		if m.activeRunID != "" {
			return m, tick()
		}
		return m, nil
	case tea.WindowSizeMsg:
		m.width = max(0, msg.Width)
		m.height = max(0, msg.Height)
		m.layout()
		m.syncViewport()
		return m, nil
	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c":
			if m.lifecycle != nil {
				m.lifecycle.cancelActive(m.runtime, m.activeRunID, true)
			} else if m.runtime != nil && m.activeRunID != "" {
				m.runtime.CancelRun(m.activeRunID)
			}
			return m, tea.Quit
		case "ctrl+v":
			if m.activeRunID != "" {
				return m, nil
			}
			return m, func() tea.Msg {
				result, err := readWaylandClipboard()
				return pasteClipboardResultMsg{result: result, err: err}
			}
		case "esc":
			if m.activeRunID != "" {
				if m.lifecycle != nil {
					m.lifecycle.cancelActive(m.runtime, m.activeRunID, false)
				} else if m.runtime != nil {
					m.runtime.CancelRun(m.activeRunID)
				}
				return m, nil
			}
			if strings.TrimSpace(m.input.Value()) != "" {
				m.input.SetValue("")
				m.resizeInput()
				return m, nil
			}
			return m, nil
		case "enter", "ctrl+s":
			if m.activeRunID != "" {
				return m, nil
			}
			text := strings.TrimSpace(m.input.Value())
			if text == "" {
				return m, nil
			}
			m.state = m.state.AddUserPromptWithImages(text, m.pendingImgs)
			images := append([]tool.ContentPart(nil), m.pendingImgs...)
			m.input.SetValue("")
			m.pendingImgs = nil
			m.resizeInput()
			m.syncViewportAtBottom()
			if m.runtime == nil {
				return m, sendMsg(runErrMsg{err: fmt.Errorf("runtime not configured")})
			}
			m.runSawTerminalError = false
			handle, err := m.lifecycle.startRun(m.runtime, agent.RunRequest{
				Prompt:      text,
				Images:      images,
				ExpandFiles: true,
			}, m.events)
			if err != nil {
				return m, sendMsg(runErrMsg{err: err})
			}
			m.activeRunID = handle.ID
			return m, tea.Batch(waitForAsync(m.events), tick())
		case "ctrl+l":
			if m.activeRunID != "" {
				return m, nil
			}
			if m.runtime != nil {
				m.runtime.Reset()
			}
			m.state = NewState()
			m.syncViewportAtBottom()
			return m, nil
		case "pgup":
			m.viewport.PageUp()
			return m, nil
		case "pgdown":
			m.viewport.PageDown()
			return m, nil
		}
	case tea.MouseMsg:
		var viewportCmd tea.Cmd
		m.viewport, viewportCmd = m.viewport.Update(msg)
		return m, viewportCmd
	case agentEventMsg:
		if msg.event.Kind == agent.EventRunStarted && msg.event.RunID != "" {
			m.activeRunID = msg.event.RunID
			if m.lifecycle != nil {
				m.lifecycle.setRunID(msg.event.RunID)
			}
		}
		if msg.event.Kind == agent.EventRunFailed || msg.event.Kind == agent.EventRunCanceled {
			m.runSawTerminalError = true
		}
		m.state = m.state.Apply(msg.event)
		m.syncViewport()
		return m, waitForAsync(m.events)
	case runDoneMsg:
		m.activeRunID = ""
		if m.lifecycle != nil {
			m.lifecycle.clearRun()
		}
		if msg.result.Err != nil && !m.runSawTerminalError {
			m.state = m.state.Apply(agent.Event{
				ID:    fmt.Sprintf("run-error-%d", len(m.state.Items)+1),
				Kind:  agent.EventRunFailed,
				Error: msg.result.Err.Error(),
			})
			m.syncViewport()
		}
		m.runSawTerminalError = false
		return m, nil
	case runErrMsg:
		m.activeRunID = ""
		m.runSawTerminalError = false
		m.state = m.state.Apply(agent.Event{
			ID:    fmt.Sprintf("submit-error-%d", len(m.state.Items)+1),
			Kind:  agent.EventRunFailed,
			Error: msg.err.Error(),
		})
		m.syncViewport()
		return m, nil
	case pasteClipboardResultMsg:
		if msg.err != nil {
			m.state = m.state.Apply(agent.Event{
				ID:    fmt.Sprintf("paste-image-error-%d", len(m.state.Items)+1),
				Kind:  agent.EventRunFailed,
				Error: msg.err.Error(),
			})
		} else if msg.result.image.Kind == tool.ImagePartKind {
			m.pendingImgs = append(m.pendingImgs, msg.result.image)
		} else if msg.result.text != "" {
			m.input.InsertString(msg.result.text)
		}
		m.resizeInput()
		m.syncViewport()
		return m, nil
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.resizeInput()
	return m, cmd
}

func (m Model) View() string {
	headerStyle := lipgloss.NewStyle().Bold(true)
	footerStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	if m.width > 0 {
		headerStyle = headerStyle.MaxWidth(m.width)
		footerStyle = footerStyle.MaxWidth(m.width)
	}
	header := headerStyle.Render(brand.CLIName)
	footerText := "Model: unknown"
	if m.runtime != nil {
		footerText = "Model: " + m.runtime.ModelID()
	}
	if m.activeRunID != "" {
		footerText += " | " + ActivityIndicator(time.Now())
	}
	footer := footerStyle.Render(footerText)

	innerWidth := m.inputInnerWidth()
	inputContent := renderInputBoxBounded(m.input.View(), m.pendingImgs, m.maxVisiblePendingImages(), innerWidth)
	inputStyle := lipgloss.NewStyle().
		Border(lipgloss.NormalBorder()).
		Foreground(lipgloss.Color("0")).
		Background(lipgloss.Color("15")).
		BorderForeground(lipgloss.Color("8")).
		Padding(0, 1)
	if m.width > 0 {
		inputStyle = inputStyle.MaxWidth(m.width)
	}
	inputBox := inputStyle.Render(inputContent)
	return lipgloss.JoinVertical(lipgloss.Left,
		header,
		m.viewport.View(),
		inputBox,
		footer,
	)
}

func (m *Model) layout() {
	if m.width > 0 {
		m.viewport.Width = m.width
		m.input.SetWidth(m.inputInnerWidth())
	} else {
		m.viewport.Width = 0
	}
	m.resizeInput()
}

func (m Model) inputInnerWidth() int {
	if m.width <= 0 {
		return m.input.Width()
	}
	// NormalBorder adds 2 columns and Padding(0, 1) adds 2 columns.
	return max(1, m.width-4)
}

func (m *Model) syncViewport() {
	m.syncViewportWithFollow(m.viewport.AtBottom())
}

func (m *Model) syncViewportAtBottom() {
	m.syncViewportWithFollow(true)
}

func (m *Model) syncViewportWithFollow(followBottom bool) {
	if m.viewport.Width <= 0 {
		return
	}
	lines := make([]string, 0, len(m.state.Items))
	for _, item := range m.state.Items {
		lines = append(lines, renderItem(item, m.viewport.Width))
	}
	m.viewport.SetContent(strings.Join(lines, "\n\n"))
	if followBottom {
		m.viewport.GotoBottom()
	}
}

func (m *Model) resizeInput() {
	textLines := wrappedInputLineCount(m.input)
	if textLines < 1 {
		textLines = 1
	}
	visibleImages := m.visiblePendingImages()
	if maxTotal := m.maxInputLines(); maxTotal > 0 {
		maxTextLines := max(1, maxTotal-visibleImages)
		if textLines > maxTextLines {
			textLines = maxTextLines
		}
	}
	m.input.SetHeight(textLines)
	if m.height > 0 {
		inputBoxHeight := m.input.Height() + visibleImages + 2
		m.viewport.Height = max(1, m.height-inputBoxHeight-2)
	}
}

func (m Model) maxVisiblePendingImages() int {
	if len(m.pendingImgs) == 0 {
		return 0
	}
	maxTotal := m.maxInputLines()
	if maxTotal <= 0 {
		return len(m.pendingImgs)
	}
	// Reserve at least 1 line for the text input itself.
	avail := maxTotal - 1
	if avail < 0 {
		return 0
	}
	if len(m.pendingImgs) <= avail {
		return len(m.pendingImgs)
	}
	return avail
}

func (m Model) visiblePendingImages() int {
	return m.maxVisiblePendingImages()
}

func wrappedInputLineCount(input textarea.Model) int {
	width := input.Width()
	if width <= 0 {
		return max(1, input.LineCount())
	}
	total := 0
	for _, line := range strings.Split(input.Value(), "\n") {
		if line == "" {
			total++
			continue
		}
		wrapped := ansi.Hardwrap(ansi.Wordwrap(line, width, ""), width, true)
		count := len(strings.Split(wrapped, "\n"))
		if count < 1 {
			count = 1
		}
		total += count
	}
	if total < 1 {
		return 1
	}
	return total
}

func (m Model) maxInputLines() int {
	if m.height <= 0 {
		return 0
	}
	// header (1) + min viewport (1) + input border (2) + footer (1) = 5 lines
	maxLines := m.height - 5
	if maxLines < 1 {
		return 1
	}
	return maxLines
}

func renderInputBox(input string, images []tool.ContentPart) string {
	return renderInputBoxBounded(input, images, len(images), 0)
}

func renderInputBoxBounded(input string, images []tool.ContentPart, maxImageLines int, maxWidth int) string {
	if len(images) == 0 || maxImageLines <= 0 {
		return input
	}
	parts := []string{input}
	style := lipgloss.NewStyle().Foreground(lipgloss.Color("14"))
	if maxWidth > 0 {
		style = style.MaxWidth(maxWidth)
	}
	if len(images) <= maxImageLines {
		for i, image := range images {
			label := fmt.Sprintf("[Image #%d] %s", i+1, image.MIMEType)
			parts = append(parts, style.Render(label))
		}
		return strings.Join(parts, "\n")
	}
	shown := maxImageLines - 1
	for i := range shown {
		label := fmt.Sprintf("[Image #%d] %s", i+1, images[i].MIMEType)
		parts = append(parts, style.Render(label))
	}
	remaining := len(images) - shown
	parts = append(parts, style.Render(fmt.Sprintf("[+%d more images]", remaining)))
	return strings.Join(parts, "\n")
}

func renderItem(item Item, width int) string {
	contentWidth := max(1, width)
	switch item.Kind {
	case ItemUser:
		return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12")).Width(contentWidth).Render("> " + item.Text)
	case ItemAssistant:
		return lipgloss.NewStyle().Width(contentWidth).Render(item.Text)
	case ItemReasoning:
		return lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Width(contentWidth).Render("[reasoning] " + item.Text)
	case ItemTool:
		body := item.Title
		if item.Preview != "" {
			body += "\n" + renderToolPreview(item.Preview, item.PreviewIsDiff)
		}
		if item.Error != "" {
			body += "\n" + lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(item.Error)
		}
		return lipgloss.NewStyle().Foreground(lipgloss.Color("14")).Width(contentWidth).Render("[tool] " + body)
	case ItemStatus:
		return lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Width(contentWidth).Render("[error] " + item.Text)
	default:
		return lipgloss.NewStyle().Width(contentWidth).Render(item.Text)
	}
}

func waitForAsync(ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg {
		return <-ch
	}
}

func sendMsg(msg tea.Msg) tea.Cmd {
	return func() tea.Msg { return msg }
}

func max(a int, b int) int {
	if a > b {
		return a
	}
	return b
}

func (m Model) String() string {
	return fmt.Sprintf("items=%d", len(m.state.Items))
}

func renderToolPreview(preview string, isDiff bool) string {
	if !isDiff {
		return lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Render(preview)
	}
	lines := strings.Split(preview, "\n")
	rendered := make([]string, 0, len(lines))
	for _, line := range lines {
		style := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
		switch {
		case strings.HasPrefix(line, "+"):
			style = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
		case strings.HasPrefix(line, "-"):
			style = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
		}
		rendered = append(rendered, style.Render(line))
	}
	return strings.Join(rendered, "\n")
}

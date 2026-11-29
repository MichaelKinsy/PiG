package codingagent

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/MichaelKinsy/PiG/extensions/sdk/frontend"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
	"github.com/MichaelKinsy/PiG/internal/lazyregexp"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/markdowntransform"
	"github.com/MichaelKinsy/PiG/internal/codingagent/tools"
	"github.com/MichaelKinsy/PiG/tui"
)

func (m *InteractiveMode) appendToChat(comp tui.Component) {
	m.chatContainer.Add(comp)
}

// markdownThemeWithSettings is getMarkdownThemeWithSettings (interactive-mode.ts:1378): the active theme's markdown theme with the
// codeBlockIndent setting, read when the component is built.
func (m *InteractiveMode) markdownThemeWithSettings() *tui.MarkdownTheme {
	var indent string
	if m.opts.SettingsManager != nil {
		indent = m.opts.SettingsManager.GetCodeBlockIndent()
	} else {
		indent = m.opts.Settings.GetCodeBlockIndent()
	}
	// Components only read the theme, and its functions read the active theme when they run, so blocks created under one indent share a theme.
	if m.markdownTheme != nil && m.markdownThemeIndent == indent {
		return m.markdownTheme
	}
	theme, built := tui.GetMarkdownTheme(), indent
	theme.CodeBlockIndent = &built
	m.markdownTheme, m.markdownThemeIndent = &theme, indent
	return m.markdownTheme
}

// messageMeta is the persisted session entry a transcript message renders from, handed to the Markdown transformers as the
// context's messageId and timestamp (Pi #11270 messageMeta). It is the zero value for a live message.
type messageMeta struct{ ID, Timestamp string }

// entryMeta is the messageMeta of a message drawn from a persisted session entry of a restored transcript, as Pi's renderSessionEntries
// fills it. An entry without an id gives the zero value.
func entryMeta(base SessionEntryBase) messageMeta {
	if base.ID == "" {
		return messageMeta{}
	}
	return messageMeta{ID: base.ID, Timestamp: base.Timestamp}
}

func (m *InteractiveMode) newUserMessageBlock(text string, meta messageMeta) *tui.UserMessageComponent {
	block := tui.NewUserMessageComponent(text, m.markdownThemeWithSettings(), m.outputPad, nil, meta.ID, meta.Timestamp)
	retry := &markdownRetry{m: m}
	block.SetMarkdownTransform(func(markdown string, width int) string {
		return markdowntransform.ApplyMarkdownTransformers(markdown, extension.MarkdownTransformContext{MessageType: extension.MarkdownMessageUser, AvailableWidth: width, MessageID: meta.ID, Timestamp: meta.Timestamp, Retry: retry.requester()}, m.markdownTransformers())
	})
	block.SetMarkdownTransformState(func() string {
		state := m.mermaidRenderingMode() + retry.state()
		if theme := tui.ActiveTheme(); theme != nil {
			state += " " + theme.Name
		}
		return state
	})
	block.SetAsyncMarkdownTransform(m.asyncMarkdownTransform(nil, extension.MarkdownMessageUser, retry, meta))
	m.userBlocks = append(m.userBlocks, block)
	m.markdownBlocks = append(m.markdownBlocks, block)
	return block
}

func (m *InteractiveMode) newAssistantMessageBlock(meta messageMeta) *tui.AssistantMessageComponent {
	block := tui.NewAssistantMessageComponent(nil, m.hideThinking, m.markdownThemeWithSettings(), "", nil, nil, meta.ID, meta.Timestamp)
	if m.hiddenThinkingLabel != nil {
		block.SetHiddenThinkingLabel(*m.hiddenThinkingLabel)
	}
	block.SetOutputPad(m.outputPad)
	block.SetOwnedThinkingRuns(m.ownsThinkingRuns()) // pig additive (D214)
	retry := &markdownRetry{m: m}
	block.SetMarkdownTransform(m.assistantMarkdownTransform(block, extension.MarkdownMessageAssistant, retry, meta))
	block.SetThinkingMarkdownTransform(m.assistantMarkdownTransform(block, extension.MarkdownMessageAssistantThinking, retry, meta))
	block.SetMarkdownTransformState(m.assistantMarkdownTransformState(block, retry))
	if m.hasAsyncMarkdownTransformers() {
		block.SetAsyncMarkdownTransforms(m.asyncMarkdownTransform(block, extension.MarkdownMessageAssistant, retry, meta), m.asyncMarkdownTransform(block, extension.MarkdownMessageAssistantThinking, retry, meta))
	}
	m.markdownBlocks = append(m.markdownBlocks, block)
	return block
}

func (m *InteractiveMode) disposeMarkdownBlocks() {
	for _, block := range m.markdownBlocks {
		block.Dispose()
	}
	m.markdownBlocks = nil
}

// markdownRetry is one message's request to transform again (D56): an extension's transform the renderer inactivity boundary abandoned
// is asked again after a backoff, and its host proxy calls RequestRetry then, off the UI loop. The count is part of the message's transform
// state, so its next frame discards the untransformed result and transforms again.
type markdownRetry struct {
	m     *InteractiveMode
	count atomic.Uint64
}

func (r *markdownRetry) RequestRetry() {
	r.count.Add(1)
	r.m.requestRender()
}

// requester returns r as a transform context's Retry; a nil r is no requester.
func (r *markdownRetry) requester() markdowntransform.RetryRequester {
	if r == nil {
		return nil
	}
	return r
}

// state is the retry count as a suffix of the message's transform state.
func (r *markdownRetry) state() string {
	if r == nil {
		return ""
	}
	if n := r.count.Load(); n != 0 {
		return " retry" + strconv.FormatUint(n, 10)
	}
	return ""
}

// hasExtensionMarkdownTransformers reports whether an extension registered a Markdown transformer.
func (m *InteractiveMode) hasExtensionMarkdownTransformers() bool {
	return m.newRunner != nil && len(m.newRunner.GetMarkdownTransformers()) > 0
}

// hasAsyncMarkdownTransformers reports whether asyncMarkdownTransform yields a transform; callers skip building its arguments when it does not.
func (m *InteractiveMode) hasAsyncMarkdownTransformers() bool {
	return m.backgroundCtx != nil && m.hasExtensionMarkdownTransformers()
}

// Ports packages/coding-agent/src/modes/interactive/components/markdown-transform.ts.
// asyncMarkdownTransform snapshots UI-owned inputs before starting the complete chain off-loop. New content remains unpublished until every transformer has answered.
// Invalidate runs on the worker that completed the chain, so it only asks for a paint: the message component marks itself dirty before calling it (SetAsyncMarkdownTransform, SetAsyncMarkdownTransforms), and every change to a component stays on the owner loop.
func (m *InteractiveMode) asyncMarkdownTransform(block *tui.AssistantMessageComponent, messageType extension.MarkdownMessageType, retry *markdownRetry, meta messageMeta) *tui.AsyncMarkdownTransform {
	if !m.hasAsyncMarkdownTransformers() {
		return nil
	}
	return &tui.AsyncMarkdownTransform{
		Context:    m.backgroundCtx,
		Start:      m.backgroundTasks.Go,
		Queue:      &m.markdownQueue,
		Invalidate: m.requestRender,
		Prepare: func(markdown string, width int) func(context.Context) string {
			mode, theme := m.mermaidRenderingMode(), tui.ActiveTheme()
			transformers := []extension.MarkdownTransformer{createCountedMermaidMarkdownTransformer(func() string { return mode }, theme, &m.mermaidFoldScanned)}
			transformers = append(transformers, m.newRunner.GetMarkdownTransformers()...)
			streaming := block != nil && m.evCurrentBlock == block && m.hasActiveAgentTurn()
			// Logical replacement revokes publication, not admitted chain execution. The captured Mode context owns invocation cancellation; subprocess inactivity and disconnect remain independent exit conditions.
			lifetime := m.backgroundCtx
			return func(context.Context) string {
				return markdowntransform.ApplyMarkdownTransformers(markdown, extension.MarkdownTransformContext{
					Context: lifetime, MessageType: messageType, IsStreaming: streaming, AvailableWidth: width, MessageID: meta.ID, Timestamp: meta.Timestamp, Retry: retry.requester(),
				}, transformers)
			}
		},
	}
}

// updateAssistantMessageBlock applies the authoritative content snapshot and terminal state on both live events and session redraws. Tool calls are invisible boundaries between thinking runs.
// It reads a projection of the message (kinds, texts, stop reason, error text), not an owned copy: a delta costs the blocks it shows, not a clone of every block and argument so far.
func updateAssistantMessageBlock(block *tui.AssistantMessageComponent, message *agent.AssistantMessage) {
	var scratch [8]ai.AssistantContentProjection
	blocks, stopReason, errorMessage := message.ObserveProjection(scratch[:0])
	view := tui.AssistantMessage{StopReason: string(stopReason), ErrorMessage: errorMessage, Content: make([]tui.AssistantContentBlock, 0, len(blocks))}
	for _, content := range blocks {
		switch content.Kind {
		case "text":
			view.Content = append(view.Content, tui.AssistantContentBlock{Type: "text", Text: content.Text})
		case "thinking":
			view.Content = append(view.Content, tui.AssistantContentBlock{Type: "thinking", Thinking: content.Thinking})
		case "toolCall":
			view.Content = append(view.Content, tui.AssistantContentBlock{Type: "toolCall"})
		}
	}
	block.UpdateContent(view)
}

// assistantMarkdownTransform builds the display-only transform for assistant text or thinking with its distinct messageType and this block's live streaming state, mode, and theme.
//
// The block is "streaming" while it is the current assistant block and the
// agent turn is active; once the turn ends or a later block becomes current it
// freezes to non-streaming (Mermaid then shows warnings / renders in final
// mode). Mode and theme are read per render so live setting/theme changes apply.
// Each render applies the chain to its context directly; the chain is the
// mode's cached list (markdownTransformers), so a render builds no closure.
//
// None of those three inputs is a function of (markdown, width), so
// assistantMarkdownTransformState reports them into the render cache key.
// Without it the cache serves the render made under the previous state: with
// mermaidRendering "final" a diagram is skipped while streaming and then never
// drawn, because the turn ending changes neither the text nor the width.
//
// The built-in Mermaid transformer runs first, then the transformers
// extensions registered, in load order (upstream getMarkdownTransformers).
func (m *InteractiveMode) assistantMarkdownTransform(block *tui.AssistantMessageComponent, messageType extension.MarkdownMessageType, retry *markdownRetry, meta messageMeta) func(string, int) string {
	return func(markdown string, width int) string {
		streaming := m.evCurrentBlock == block && m.hasActiveAgentTurn()
		return markdowntransform.ApplyMarkdownTransformers(markdown, extension.MarkdownTransformContext{MessageType: messageType, IsStreaming: streaming, AvailableWidth: width, MessageID: meta.ID, Timestamp: meta.Timestamp, Retry: retry.requester()}, m.markdownTransformers())
	}
}

// markdownTransformers is upstream InteractiveMode.getMarkdownTransformers:
// the Mermaid transformer, then each extension's. The list is built once per
// active theme and extension runner: the Mermaid transformer reads the mode on
// each call, and a runner's transformers are fixed when it is built (a
// registration after load reaches the loader's copy, not the runner's, and an
// extension restart keeps its transformer proxy). Callers must not modify it.
func (m *InteractiveMode) markdownTransformers() []extension.MarkdownTransformer {
	theme := tui.ActiveTheme()
	m.markdownTransformerMu.Lock()
	defer m.markdownTransformerMu.Unlock()
	if m.markdownTransformerList != nil && m.markdownTransformerTheme == theme && m.markdownTransformerRunner == m.newRunner {
		return m.markdownTransformerList
	}
	transformers := []extension.MarkdownTransformer{
		createCountedMermaidMarkdownTransformer(m.mermaidRenderingMode, theme, &m.mermaidFoldScanned),
	}
	if m.newRunner != nil {
		transformers = append(transformers, m.newRunner.GetMarkdownTransformers()...)
	}
	m.markdownTransformerList, m.markdownTransformerTheme, m.markdownTransformerRunner = transformers, theme, m.newRunner
	return transformers
}

// surfaceMarkdownTransform is the display-only transform of a Markdown surface that is not a transcript message: custom messages and skill blocks
// ("custom"), branch and compaction summaries ("summary"), the changelog notices ("changelog"). It is Pi's createMarkdownTransform(messageType, () => false,
// getMarkdownTransformers(), messageId, timestamp); meta is the zero value for a message that is not rendered from a restored session entry.
//
// Pi only re-renders a Markdown when its text or width changes, so a surface is static unless an extension registered a transformer: only then does it
// carry the state its chain reads, which makes the component polled every frame, and run the chain off the render loop (asyncMarkdownTransform, D19) as the
// user and assistant messages do.
func (m *InteractiveMode) surfaceMarkdownTransform(messageType extension.MarkdownMessageType, meta messageMeta) tui.MarkdownSurface {
	retry := &markdownRetry{m: m}
	surface := tui.MarkdownSurface{Transform: func(markdown string, width int) string {
		return markdowntransform.ApplyMarkdownTransformers(markdown, extension.MarkdownTransformContext{MessageType: messageType, AvailableWidth: width, MessageID: meta.ID, Timestamp: meta.Timestamp, Retry: retry.requester()}, m.markdownTransformers())
	}}
	if m.hasExtensionMarkdownTransformers() {
		surface.State = m.surfaceMarkdownTransformState(retry)
		surface.Async = m.asyncMarkdownTransform(nil, messageType, retry, meta)
	}
	return surface
}

// surfaceMarkdownTransformState is the state a surface's chain reads for the render cache key: the Mermaid mode, the retry count and the theme. The
// string is rebuilt only when one of them changes, so a frame that reads it allocates nothing.
func (m *InteractiveMode) surfaceMarkdownTransformState(retry *markdownRetry) func() string {
	var (
		state string
		mode  string
		count uint64
		theme *tui.Theme
		built bool
	)
	return func() string {
		currentMode, currentCount, currentTheme := m.mermaidRenderingMode(), retry.count.Load(), tui.ActiveTheme()
		if !built || mode != currentMode || count != currentCount || theme != currentTheme {
			state = currentMode + retry.state()
			if currentTheme != nil {
				state += " " + currentTheme.Name
			}
			mode, count, theme, built = currentMode, currentCount, currentTheme, true
		}
		return state
	}
}

// newChangelogMarkdown is InteractiveMode.createChangelogMarkdown: the Markdown of a changelog or release note, which runs the transformers of the
// "changelog" type.
func (m *InteractiveMode) newChangelogMarkdown(markdown string, paddingX, paddingY int, style *tui.DefaultTextStyle) *tui.Markdown {
	surface := m.surfaceMarkdownTransform(extension.MarkdownMessageChangelog, messageMeta{})
	block := tui.NewMarkdownWithOptions(markdown, paddingX, paddingY, m.markdownThemeWithSettings(), style, &tui.MarkdownOptions{Transform: surface.Transform})
	block.TransformState = surface.State
	block.AsyncTransform = surface.Async
	return block
}

// assistantMarkdownTransformState fingerprints the live state
// assistantMarkdownTransform reads, for the Markdown render cache key.
func (m *InteractiveMode) assistantMarkdownTransformState(block *tui.AssistantMessageComponent, retry *markdownRetry) func() string {
	return func() string {
		streaming := m.evCurrentBlock == block && m.hasActiveAgentTurn()
		state := m.mermaidRenderingMode() + retry.state()
		if streaming {
			state += " streaming"
		}
		if theme := tui.ActiveTheme(); theme != nil {
			state += " " + theme.Name
		}
		return state
	}
}

// mermaidRenderingMode returns the active Mermaid rendering mode
// ("off"/"final"/"streaming"), defaulting to "streaming" when no settings
// manager is present. Mirrors settings-manager.ts getMermaidRenderingMode.
func (m *InteractiveMode) mermaidRenderingMode() string {
	if m.opts.SettingsManager != nil {
		return string(m.opts.SettingsManager.GetMermaidRenderingMode())
	}
	return "streaming"
}

// appendChatBlock appends a standalone text/markdown block preceded by a
// blank spacer line. Use this for error messages, status messages, and
// login flow messages: any content that is NOT an AssistantMessageComponent
// (which handles its own leading spacer). Mirrors upstream's pattern of
// inserting new Spacer(1) before standalone chat additions.
func (m *InteractiveMode) appendChatBlock(comp tui.Component) {
	m.chatContainer.Add(tui.NewSpacer(1))
	m.chatContainer.Add(comp)
}

// addCacheMissNotice shows a formatted cache-miss notice: a spacer, then the text in the theme warning color at padding 1 (interactive-mode.ts addCacheMissNotice).
func (m *InteractiveMode) addCacheMissNotice(notice string) {
	m.appendChatBlock(themedNotice("warning", notice, 1))
}

// noticeFg and noticeBold style notice text as upstream theme.fg and
// theme.bold (chalk.bold) do: each closes only its own attribute.
func noticeFg(color, text string) string { return color + text + tui.FgClose(color) }

func noticeBold(text string) string { return tui.ChalkBold(text) }

// binaryUpdateNoticeBody builds the heading+instruction line for the
// self-update notification, mirroring upstream showNewVersionNotification:
// bold-warning "Update Available", newline, muted instruction with the accent
// update command.
func binaryUpdateNoticeBody(t *tui.Theme, latestVersion, command string) string {
	return noticeBold(noticeFg(t.Warning, "Update Available")) +
		"\n" + noticeFg(t.Muted, fmt.Sprintf("New version %s is available. Run ", latestVersion)) + noticeFg(t.Accent, command)
}

// showNewVersionNotification appends the startup update notice: the heading block, the release note as a muted Markdown block
// between spacers, and the Changelog line, each padded by one column.
//
// upstream: packages/coding-agent/src/modes/interactive/interactive-mode.ts:4635 (showNewVersionNotification)
func (m *InteractiveMode) showNewVersionNotification(release LatestPiRelease) {
	t := tui.ActiveTheme()
	var note string
	if release.Note != nil {
		note = jsstring.Trim(*release.Note)
	}
	// pig divergence (D39): Pi links its fixed pi.dev changelog; a release note that is a bare URL is pig's changelog link.
	changelogURL, note := splitBinaryUpdateNotes(note)
	blocks := []tui.Component{tui.NewThemedText(func() string { return binaryUpdateNoticeBody(tui.ActiveTheme(), release.Version, AppName+" update") }, 1, 0)}
	if note != "" {
		muted := func(text string) string { return noticeFg(t.Muted, text) }
		noteBody := m.newChangelogMarkdown(note, 1, 0, &tui.DefaultTextStyle{Color: muted})
		noteBody.FinishStreaming()
		blocks = append(blocks,
			tui.NewSpacer(1),
			noteBody,
			tui.NewSpacer(1),
		)
	}
	if changelogURL != "" {
		blocks = append(blocks, tui.NewThemedText(func() string {
			t := tui.ActiveTheme()
			link := noticeFg(t.Accent, changelogURL)
			if tui.GetCapabilities().Hyperlinks {
				link = tui.Hyperlink(link, changelogURL)
			}
			return noticeFg(t.Muted, "Changelog: ") + link
		}, 1, 0))
	}
	m.appendBorderedNotice(blocks...)
}

// splitBinaryUpdateNotes separates a manifest note into a changelog URL and a
// release note. PiG's release manifest carries the release page URL as its
// note; that URL is the changelog link, so it is not repeated as a note block.
// Any other text is a release note and names no changelog.
func splitBinaryUpdateNotes(notes string) (changelogURL, note string) {
	notes = jsstring.Trim(notes)
	if u, err := url.Parse(notes); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && !strings.ContainsAny(notes, " \t\r\n") {
		return notes, ""
	}
	return "", notes
}

// packageUpdateNoticeBody builds the body text for the package-update
// notification, mirroring upstream showPackageUpdateNotification: bold-warning
// heading, muted instruction with the accent command, a muted "Packages:"
// label, then one "- <name>" line per package.
func packageUpdateNoticeBody(t *tui.Theme, packages []string) string {
	var body strings.Builder
	body.WriteString(noticeBold(noticeFg(t.Warning, "Package Updates Available")) +
		"\n" + noticeFg(t.Muted, "Package updates are available. Run ") + noticeFg(t.Accent, AppName+" update --extensions") +
		"\n" + noticeFg(t.Muted, "Packages:"))
	for _, name := range packages {
		body.WriteString("\n- " + name)
	}
	return body.String()
}

// ShowPackageUpdateNotification adds the bordered "Package Updates Available" notice naming the packages to the chat.
//
// upstream: interactive-mode.ts:4627 (showPackageUpdateNotification)
func (m *InteractiveMode) ShowPackageUpdateNotification(packages []string) {
	m.appendBorderedNotice(tui.NewThemedText(func() string { return packageUpdateNoticeBody(tui.ActiveTheme(), packages) }, 1, 0))
}

// finishPackageUpdateCheck shows the startup package update notice. On Windows
// it then restores pig's title, because npm can overwrite the shared console
// title while it checks package versions. Mirrors upstream run(), which
// restores the title in the check's finally on win32.
func (m *InteractiveMode) finishPackageUpdateCheck(goos string, updates []string) {
	if len(updates) > 0 {
		m.ShowPackageUpdateNotification(updates)
	}
	if goos == "windows" {
		m.updateTerminalTitle()
	}
}

// updateTerminalTitle sets the title from the session name and the cwd.
// Mirrors upstream updateTerminalTitle (interactive-mode.ts).
func (m *InteractiveMode) updateTerminalTitle() {
	name := ""
	if session := m.currentSession(); session != nil {
		name = session.GetSessionName()
	}
	m.setTerminalTitle(tui.BuildTerminalTitle(name, m.opts.CWD))
}

// setTerminalTitle writes title on the terminal the renderer draws on, as every title write of Pi's interactive mode does
// (interactive-mode.ts `this.ui.terminal.setTitle`): the session's title and an extension's title. The
// process terminal is that terminal only when the mode was given no other, so the title never goes past the renderer to the process's
// stdout.
func (m *InteractiveMode) setTerminalTitle(title string) {
	m.writeBetweenFrames(func() {
		// The terminal is read from where createInteractiveTui kept it: this write may run on a goroutine that is not the owner loop, once the exit's stop began.
		if terminal := m.drawTerminal.Load(); terminal != nil {
			(*terminal).SetTitle(title)
		} else if m.tuiInst != nil {
			m.tuiInst.Terminal().SetTitle(title)
		}
	})
}

// setTerminalProgress turns the OSC 9;4 progress indicator of the terminal the renderer draws on on or off (interactive-mode.ts
// `this.ui.terminal.setProgress`).
func (m *InteractiveMode) setTerminalProgress(active bool) {
	if m.tuiInst != nil {
		m.tuiInst.Terminal().SetProgress(active)
	}
}

// appendBorderedNotice wraps the supplied body components between two
// warning-colored DynamicBorders, mirroring upstream's
// showNewVersionNotification / showPackageUpdateNotification layout: a leading
// Spacer(1), a DynamicBorder, the body blocks, and a closing DynamicBorder, all
// in the warning color. Callers supply pre-colored components.
func (m *InteractiveMode) appendBorderedNotice(blocks ...tui.Component) {
	m.chatContainer.Add(tui.NewSpacer(1))
	m.chatContainer.Add(tui.NewDynamicBorderToken("warning"))
	for _, b := range blocks {
		m.chatContainer.Add(b)
	}
	m.chatContainer.Add(tui.NewDynamicBorderToken("warning"))
	m.requestRenderPastHold()
}

// lastAssistantMessageText is session.getLastAssistantText(), which /copy reads (interactive-mode.ts handleCopyCommand): empty when the Session has no assistant text.
func (m *InteractiveMode) lastAssistantMessageText() string {
	if m.opts.SessionHandle == nil {
		return ""
	}
	if text := m.opts.SessionHandle.LastAssistantText(); text != nil {
		return *text
	}
	return ""
}

// handleCopyCommand copies to the clipboard and confirms it. Ports upstream
// handleCopyCommand (interactive-mode.ts): with preferSelection, an active
// fullscreen selection is copied when automatic copy-on-select is off;
// otherwise the last assistant message is copied. flashConfirmation flashes
// "Copied!" in fullscreen, otherwise a status line.
func (m *InteractiveMode) handleCopyCommand(flashConfirmation, preferSelection bool) {
	if preferSelection && m.altScreen != nil && !m.altScreen.GetCopyOnSelect() && m.altScreen.HasActiveSelection() {
		m.altScreen.CopyActiveSelectionToClipboard()
		return
	}
	text := m.lastAssistantMessageText()
	if text == "" {
		m.showError("No agent messages to copy yet.")
		return
	}
	if err := m.effectiveCopyClipboard()(text); err != nil {
		m.showError(err.Error())
		return
	}
	m.confirmMessageCopied(flashConfirmation)
}

var cancelledAssistantError = lazyregexp.New(`(?i)\b(?:abort(?:ed)?|cancel(?:l?ed)?)\b`)

// maybeSuggestBugReport emits one hint per interactive lifetime, excluding retryable and cancellation errors.
func (m *InteractiveMode) maybeSuggestBugReport(message *agent.AssistantMessage) {
	if message.StopReason != ai.StopReasonError || ai.IsRetryableAssistantError(message.LLMMessage()) || cancelledAssistantError.MatchString(message.ErrorMessage) {
		return
	}
	if m.maybeShowInstallChangeWarning() {
		return
	}
	m.suggestBugReport()
}

// suggestBugReport shows the hint once per interactive lifetime.
func (m *InteractiveMode) suggestBugReport() {
	if m.bugReportHintShown {
		return
	}
	m.bugReportHintShown = true
	m.chatContainer.Add(themedNotice("muted", "If this looks like a pig bug, use /bug to send a report to the developers.", m.outputPad))
	m.tuiInst.RequestRender()
}

// showError appends an error line to the chat. Mirrors upstream showError:
// "Error: <message>" in the theme's error color.
func (m *InteractiveMode) showError(msg string) {
	m.showErrorFrom(msg, "host")
}

func (m *InteractiveMode) showErrorFrom(msg, source string) {
	if m.chatContainer == nil {
		return
	}
	m.appendNoticeBlock(themedToastNotice(frontend.ToastError, source, msg, "error", "Error: "+msg, m.outputPad))
	if m.tuiInst != nil {
		m.tuiInst.RequestRender()
	}
	// pig additive (D95): a failure may be a cell or runtime file another pig pruned, so check where errors are shown.
	m.maybeShowInstallChangeWarning()
}

// confirmMessageCopied surfaces the copy confirmation. In fullscreen with
// flashConfirmation set it flashes "Copied!" on the alt-screen renderer;
// otherwise it appends the status line. Mirrors the
// `flashConfirmation && ui instanceof TuiAltScreen` branch upstream.
func (m *InteractiveMode) confirmMessageCopied(flashConfirmation bool) {
	if flashConfirmation && m.altScreen != nil {
		// Go has no optional method argument, so pass upstream's default.
		m.altScreen.Flash("Copied!", 1000)
		return
	}
	m.showStatus("Copied last agent message to clipboard")
}

// showManagedToolStatus mirrors upstream showManagedToolStatus: a spacer
// before the first report, then each report as a padded line, warnings
// prefixed and colored as warnings, info dimmed.
func (m *InteractiveMode) showManagedToolStatus(status tools.ToolStatus) {
	if m.chatContainer == nil {
		return
	}
	if !m.managedToolStatusStarted {
		m.chatContainer.Add(tui.NewSpacer(1))
		m.managedToolStatusStarted = true
	}
	message, token := status.Message, "dim"
	if status.Type == "warning" {
		message, token = "Warning: "+status.Message, "warning"
	}
	m.chatContainer.Add(themedNotice(token, message, 1))
	m.lastStatusSpacer = nil
	m.lastStatusText = nil
	if m.tuiInst != nil {
		m.requestRenderPastHold()
	}
}

func (m *InteractiveMode) showStatus(msg string) {
	m.showStatusFrom(msg, "host")
}

func (m *InteractiveMode) showStatusFrom(msg, source string) {
	if m.chatContainer == nil {
		return
	}
	secondLast, last := m.chatContainer.LastTwoChildren()
	if last != nil && secondLast != nil && last == m.lastStatusText && secondLast == m.lastStatusSpacer {
		m.lastStatusMessage = msg
		m.lastStatusText.Invalidate()
	} else {
		spacer := tui.NewNoticeSpacer(1)
		m.lastStatusMessage = msg
		text := tui.NewNoticeText(
			frontend.ToastInfo,
			source,
			func() string { return m.lastStatusMessage },
			func() string { return tui.ActiveTheme().Fg("dim", m.lastStatusMessage) },
			1, 0,
		)
		m.chatContainer.Add(spacer)
		m.chatContainer.Add(text)
		m.lastStatusSpacer = spacer
		m.lastStatusText = text
	}
	// Mirror upstream's `this.ui.requestRender()` (interactive-mode.ts:3972,3983): a request, painted by the next frame, never a render of its own (D270: while a /tree hold lasts, the paint is by name).
	if m.tuiInst != nil {
		m.requestRenderPastHold()
	}
}

func (m *InteractiveMode) setWorkingVisible(visible bool) {
	m.workingVisible = visible
	if !visible {
		m.clearStatusIndicator("working")
	} else if !m.isIdle && m.tuiInst != nil && m.statusContainer != nil && (m.activeStatusIndicator == nil || m.activeStatusIndicator.Kind != "working") {
		m.startWorkingLoader()
	}
	if m.statusLine == nil {
		return
	}
	m.statusLine.SetWorking(visible && !m.isIdle)
	if m.tuiInst != nil {
		m.tuiInst.Render()
	}
}

// themedNotice is a chat notice whose color follows theme changes: ThemedText rebuilds it after the UI invalidates the chat (interactive-mode.ts ThemedText call sites).
func themedNotice(token, message string, paddingX int) *tui.ThemedText {
	return tui.NewThemedText(func() string { return tui.ActiveTheme().Fg(token, message) }, paddingX, 0)
}

func themedToastNotice(level frontend.ToastLevel, source, rawMessage, token, styledMessage string, paddingX int) *tui.ThemedText {
	return tui.NewNoticeText(
		level,
		source,
		func() string { return rawMessage },
		func() string { return tui.ActiveTheme().Fg(token, styledMessage) },
		paddingX, 0,
	)
}

func (m *InteractiveMode) appendNoticeBlock(comp tui.Component) {
	m.chatContainer.Add(tui.NewNoticeSpacer(1))
	m.chatContainer.Add(comp)
}

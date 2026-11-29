package tui

import "github.com/MichaelKinsy/PiG/extensions/sdk/frontend"

// NoticeSpacer is a Spacer paired with a NoticeComponent; when a D91 frontend
// opts into StructuredTranscriptOptions.Toasts, TuiSurface omits this spacer
// so RegionMain does not accumulate blank Lines nodes before each Toast.
// Terminal Render is identical to Spacer.
// pig additive (D91).
type NoticeSpacer struct {
	*Spacer
}

// NewNoticeSpacer returns a Spacer marked as paired with a notice/toast.
func NewNoticeSpacer(n int) *NoticeSpacer {
	return &NoticeSpacer{Spacer: NewSpacer(n)}
}

// NewNoticeText creates a ThemedText tagged with structured toast metadata
// (level, raw message provider, source). Terminal Render output is 100%
// identical to NewThemedText; only a D91 frontend opting into
// StructuredTranscriptOptions.Toasts receives a frontend.Toast node.
// pig additive (D91).
func NewNoticeText(level frontend.ToastLevel, source string, rawText func() string, build func() string, paddingX, paddingY int) *ThemedText {
	tt := NewThemedText(build, paddingX, paddingY)
	tt.notice = &noticeMeta{
		level:   level,
		source:  source,
		rawText: rawText,
	}
	return tt
}

type noticeMeta struct {
	level   frontend.ToastLevel
	source  string
	rawText func() string
}

// FormCardComponent mounts an inline multi-field form in chatContainer for a
// D91 frontend that opted into StructuredTranscriptOptions.FormCards.
// pig additive (D91).
type FormCardComponent struct {
	invalidatable
	Card frontend.FormCard
}

// NewFormCardComponent returns a FormCardComponent for card.
func NewFormCardComponent(card frontend.FormCard) *FormCardComponent {
	return &FormCardComponent{Card: card}
}

// Render returns a compact plain-text fallback representation if ever rendered
// by a terminal renderer.
func (f *FormCardComponent) Render(width int) []string {
	title := f.Card.Title
	if title == "" {
		title = "Form"
	}
	return []string{title}
}

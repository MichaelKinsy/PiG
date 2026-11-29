package extension

import "context"

// FormOption is one selectable option in a [FormField].
// pig additive (D91).
type FormOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// FormField describes one input control inside a [FormSection].
// pig additive (D91).
type FormField struct {
	ID          string       `json:"id"`
	Kind        string       `json:"kind"` // "radio" | "checkbox" | "text" | "textarea" | "number" | "select"
	Label       string       `json:"label"`
	Description string       `json:"description,omitempty"`
	Required    bool         `json:"required,omitempty"`
	Default     any          `json:"default,omitempty"`
	Placeholder string       `json:"placeholder,omitempty"`
	AllowOther  bool         `json:"allowOther,omitempty"`
	Options     []FormOption `json:"options,omitempty"` //portlint:allow emptydrop PiG-only form field omits options when empty (non-choice kinds)
}

// FormSection groups related fields inside a [FormDialogRequest].
// pig additive (D91).
type FormSection struct {
	ID          string      `json:"id,omitempty"`
	Title       string      `json:"title,omitempty"`
	Description string      `json:"description,omitempty"`
	Fields      []FormField `json:"fields"`
}

// FormDialogRequest describes a structured multi-field interactive form (e.g. ask).
// pig additive (D91).
type FormDialogRequest struct {
	Title      string        `json:"title,omitempty"`
	Sections   []FormSection `json:"sections"`
	TimeoutMs  int           `json:"timeoutMs,omitempty"`
	SubmitText string        `json:"submitText,omitempty"`
	// Inline requests mounting in RegionMain alongside the live editor when a
	// D91 frontend supports FormCards; terminal renderers fall back to dialogs.
	Inline bool `json:"inline,omitempty"`
}

// FormDialogResponse is the user's answer to a [FormDialogRequest].
// pig additive (D91).
type FormDialogResponse struct {
	Submitted bool              `json:"submitted"`
	TimedOut  bool              `json:"timedOut,omitempty"`
	Values    map[string]any    `json:"values,omitempty"` //portlint:allow emptydrop PiG-only form response omits values when cancelled or empty
	Notes     map[string]string `json:"notes,omitempty"`  //portlint:allow emptydrop PiG-only form response omits notes when none were entered
}

// FormDialogUI is an optional interface a [UIContext] may implement to present
// structured multi-field forms. Headless UIs omit it and FormDialog returns
// Submitted=false.
// pig additive (D91).
type FormDialogUI interface {
	FormDialog(ctx context.Context, req FormDialogRequest) (FormDialogResponse, error)
}

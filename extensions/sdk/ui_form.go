package sdk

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
	Options     []FormOption `json:"options,omitempty"`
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
	Inline     bool          `json:"inline,omitempty"`
}

// FormDialogResponse is the user's answer to a [FormDialogRequest].
// pig additive (D91).
type FormDialogResponse struct {
	Submitted bool              `json:"submitted"`
	TimedOut  bool              `json:"timedOut,omitempty"`
	Values    map[string]any    `json:"values,omitempty"`
	Notes     map[string]string `json:"notes,omitempty"`
}

// FormDialog presents a structured multi-field interactive form. When req.Inline is true
// and a D91 frontend supports FormCards, the form mounts in RegionMain alongside the
// live editor; plain terminals fall back to sequential Select/Input dialogs, and
// headless hosts return Submitted=false.
// pig additive (D91).
func (c Context) FormDialog(req FormDialogRequest) (FormDialogResponse, error) {
	return hostDecoded[FormDialogResponse](c, "ui.formDialog", req)
}

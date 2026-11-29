package codingagent

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/extensions/sdk/frontend"
	"github.com/MichaelKinsy/PiG/tui"
)

var _ extension.FormDialogUI = (*ExtUIContext)(nil)

type pendingFrontendForm struct {
	comp     *tui.FormCardComponent
	resultCh chan extension.FormDialogResponse
	done     bool
}

// FormDialog presents a structured multi-field interactive form. When req.Inline
// is true and a D91 frontend opted into StructuredTranscriptOptions.FormCards,
// the form mounts in RegionMain alongside the live Editor in RegionDock and
// resolves via Env.SubmitForm. Otherwise, it falls back sequentially to
// Select/Input dialogs so extensions work identically in plain ANSI terminals.
// pig additive (D91).
func (u *ExtUIContext) FormDialog(ctx context.Context, req extension.FormDialogRequest) (extension.FormDialogResponse, error) {
	if ctx == nil {
		ctx = context.Background() //portlint:allow ctxmapping nil defensive fallback for direct Go callers without an active context
	}
	if req.Inline && u.m != nil && u.m.surface != nil && u.m.surface.SupportsFormCards() {
		return u.runInlineFormCard(ctx, req)
	}
	return u.runFallbackFormDialog(ctx, req)
}

func (u *ExtUIContext) runInlineFormCard(ctx context.Context, req extension.FormDialogRequest) (extension.FormDialogResponse, error) {
	resultCh := make(chan extension.FormDialogResponse, 1)
	var (
		formID string
		timer  *time.Timer
	)
	var timeoutAt time.Time
	if req.TimeoutMs > 0 {
		timeoutAt = time.Now().Add(time.Duration(req.TimeoutMs) * time.Millisecond) //portlint:allow clock wall-clock deadline displayed by D91 FormCard countdown
	}

	u.m.runOnMain(ctx, func() {
		if ctx.Err() != nil {
			return
		}
		u.m.formSeq++
		formID = fmt.Sprintf("form-%d", u.m.formSeq)
		card := toFrontendFormCard(formID, req, timeoutAt)
		comp := tui.NewFormCardComponent(card)
		if u.m.activeForms == nil {
			u.m.activeForms = map[string]*pendingFrontendForm{}
		}
		u.m.activeForms[formID] = &pendingFrontendForm{comp: comp, resultCh: resultCh}
		if u.m.chatContainer != nil {
			u.m.chatContainer.Add(comp)
		}
		u.m.programStatusReporter().Report()
		if req.TimeoutMs > 0 {
			id := formID
			timer = time.AfterFunc(time.Duration(req.TimeoutMs)*time.Millisecond, func() {
				u.m.postFrontendAction(func() {
					u.m.timeoutFrontendForm(id)
				})
			})
		}
		if u.m.tuiInst != nil {
			u.m.tuiInst.RequestRender()
		}
	})
	extension.CallInitiated(ctx)

	if timer != nil {
		defer timer.Stop()
	}
	select {
	case resp := <-resultCh:
		return resp, nil
	case <-ctx.Done():
		cleanupCtx := u.m.runCtx
		if cleanupCtx == nil {
			cleanupCtx = context.WithoutCancel(ctx)
		}
		u.m.runOnMain(cleanupCtx, func() {
			u.m.cancelFrontendForm(formID)
		})
		return extension.FormDialogResponse{Submitted: false}, ctx.Err()
	}
}

func (m *InteractiveMode) resolveFrontendForm(submit frontend.FormSubmit) {
	if m.activeForms == nil {
		return
	}
	pending, ok := m.activeForms[submit.FormID]
	if !ok || pending.done {
		return
	}
	pending.done = true
	delete(m.activeForms, submit.FormID)
	if m.chatContainer != nil && pending.comp != nil {
		m.chatContainer.Remove(pending.comp)
	}
	m.programStatusReporter().Report()
	if m.tuiInst != nil {
		m.tuiInst.RequestRender()
	}
	pending.resultCh <- extension.FormDialogResponse{
		Submitted: submit.Submitted,
		Values:    submit.Values,
		Notes:     submit.Notes,
	}
}

func (m *InteractiveMode) timeoutFrontendForm(formID string) {
	if m.activeForms == nil {
		return
	}
	pending, ok := m.activeForms[formID]
	if !ok || pending.done {
		return
	}
	pending.done = true
	delete(m.activeForms, formID)
	if m.chatContainer != nil && pending.comp != nil {
		m.chatContainer.Remove(pending.comp)
	}
	m.programStatusReporter().Report()
	if m.tuiInst != nil {
		m.tuiInst.RequestRender()
	}
	pending.resultCh <- extension.FormDialogResponse{Submitted: false, TimedOut: true}
}

func (m *InteractiveMode) cancelFrontendForm(formID string) {
	if formID == "" || m.activeForms == nil {
		return
	}
	pending, ok := m.activeForms[formID]
	if !ok || pending.done {
		return
	}
	pending.done = true
	delete(m.activeForms, formID)
	if m.chatContainer != nil && pending.comp != nil {
		m.chatContainer.Remove(pending.comp)
	}
	m.programStatusReporter().Report()
	if m.tuiInst != nil {
		m.tuiInst.RequestRender()
	}
}

func toFrontendFormCard(formID string, req extension.FormDialogRequest, timeoutAt time.Time) frontend.FormCard {
	sections := make([]frontend.FormSection, len(req.Sections))
	for i, sec := range req.Sections {
		fields := make([]frontend.FormField, len(sec.Fields))
		for j, f := range sec.Fields {
			opts := make([]frontend.FormOption, len(f.Options))
			for k, o := range f.Options {
				opts[k] = frontend.FormOption{Value: o.Value, Label: o.Label, Description: o.Description}
			}
			fields[j] = frontend.FormField{
				ID:          f.ID,
				Kind:        f.Kind,
				Label:       f.Label,
				Description: f.Description,
				Required:    f.Required,
				Default:     f.Default,
				Placeholder: f.Placeholder,
				AllowOther:  f.AllowOther,
				Options:     opts,
			}
		}
		sections[i] = frontend.FormSection{
			ID:          sec.ID,
			Title:       sec.Title,
			Description: sec.Description,
			Fields:      fields,
		}
	}
	return frontend.FormCard{
		FormID:     formID,
		Title:      req.Title,
		Sections:   sections,
		SubmitText: req.SubmitText,
		TimeoutAt:  timeoutAt,
	}
}

// runFallbackFormDialog prompts field-by-field through Select/Input when no
// inline FormCard frontend is attached.
func (u *ExtUIContext) runFallbackFormDialog(ctx context.Context, req extension.FormDialogRequest) (extension.FormDialogResponse, error) {
	values := map[string]any{}
	var opts extension.ExtensionUIDialogOptions
	if req.TimeoutMs > 0 {
		ms := float64(req.TimeoutMs)
		opts.Timeout = &ms
	}
	for _, sec := range req.Sections {
		for _, field := range sec.Fields {
			title := field.Label
			if title == "" {
				title = field.ID
			}
			if sec.Title != "" {
				title = sec.Title + ": " + title
			}
			switch field.Kind {
			case "radio", "select":
				labels := make([]string, 0, len(field.Options)+1)
				byLabel := make(map[string]string, len(field.Options))
				for _, o := range field.Options {
					lbl := o.Label
					if lbl == "" {
						lbl = o.Value
					}
					labels = append(labels, lbl)
					byLabel[lbl] = o.Value
				}
				const otherLabel = "Other..."
				if field.AllowOther {
					labels = append(labels, otherLabel)
				}
				picked, err := u.Select(ctx, title, labels, opts)
				if err != nil {
					if ctx.Err() != nil || errors.Is(err, context.Canceled) {
						return extension.FormDialogResponse{Submitted: false}, nil
					}
					return extension.FormDialogResponse{}, err
				}
				if field.AllowOther && picked == otherLabel {
					custom, err := u.Input(ctx, title, field.Placeholder, opts)
					if err != nil {
						if ctx.Err() != nil || errors.Is(err, context.Canceled) {
							return extension.FormDialogResponse{Submitted: false}, nil
						}
						return extension.FormDialogResponse{}, err
					}
					values[field.ID] = custom
				} else if v, ok := byLabel[picked]; ok {
					values[field.ID] = v
				} else {
					values[field.ID] = picked
				}
			case "checkbox":
				var selected []string
				checked := make(map[string]bool, len(field.Options))
				switch defs := field.Default.(type) {
				case []string:
					for _, v := range defs {
						checked[v] = true
					}
				case []any:
					for _, item := range defs {
						if v, ok := item.(string); ok {
							checked[v] = true
						}
					}
				}
				const doneLabel = "Done"
				const otherLabel = "Other..."
				for {
					labels := make([]string, 0, len(field.Options)+2)
					byLabel := make(map[string]string, len(field.Options))
					for _, opt := range field.Options {
						mark := "[ ]"
						if checked[opt.Value] {
							mark = "[x]"
						}
						lbl := mark + " " + opt.Label
						labels = append(labels, lbl)
						byLabel[lbl] = opt.Value
					}
					if field.AllowOther {
						labels = append(labels, otherLabel)
					}
					labels = append(labels, doneLabel)
					picked, err := u.Select(ctx, title, labels, opts)
					if err != nil {
						if ctx.Err() != nil || errors.Is(err, context.Canceled) {
							return extension.FormDialogResponse{Submitted: false}, nil
						}
						return extension.FormDialogResponse{}, err
					}
					if picked == doneLabel {
						break
					}
					if field.AllowOther && picked == otherLabel {
						custom, err := u.Input(ctx, title, field.Placeholder, opts)
						if err != nil {
							if ctx.Err() != nil || errors.Is(err, context.Canceled) {
								return extension.FormDialogResponse{Submitted: false}, nil
							}
							return extension.FormDialogResponse{}, err
						}
						if custom != "" {
							selected = append(selected, custom)
						}
						continue
					}
					if val, ok := byLabel[picked]; ok {
						checked[val] = !checked[val]
					}
				}
				for _, opt := range field.Options {
					if checked[opt.Value] {
						selected = append(selected, opt.Value)
					}
				}
				values[field.ID] = selected
			case "number":
				raw, err := u.Input(ctx, title, field.Placeholder, opts)
				if err != nil {
					if ctx.Err() != nil || errors.Is(err, context.Canceled) {
						return extension.FormDialogResponse{Submitted: false}, nil
					}
					return extension.FormDialogResponse{}, err
				}
				if n, parseErr := strconv.ParseFloat(strings.TrimSpace(raw), 64); parseErr == nil {
					values[field.ID] = n
				} else {
					values[field.ID] = raw
				}
			default:
				raw, err := u.Input(ctx, title, field.Placeholder, opts)
				if err != nil {
					if ctx.Err() != nil || errors.Is(err, context.Canceled) {
						return extension.FormDialogResponse{Submitted: false}, nil
					}
					return extension.FormDialogResponse{}, err
				}
				values[field.ID] = raw
			}
		}
	}
	return extension.FormDialogResponse{Submitted: true, Values: values}, nil
}

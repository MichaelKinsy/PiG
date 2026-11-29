package subprocess

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/MichaelKinsy/PiG/coding/extension"
)

type stubFormUI struct {
	extension.UIContext
	gotReq extension.FormDialogRequest
	resp   extension.FormDialogResponse
}

func (s *stubFormUI) FormDialog(_ context.Context, req extension.FormDialogRequest) (extension.FormDialogResponse, error) {
	s.gotReq = req
	return s.resp, nil
}

func TestUIBridgeFormDialogRoundTripAndNoopFallback(t *testing.T) {
	reqRaw, _ := json.Marshal(extension.FormDialogRequest{
		Title:  "Setup",
		Inline: true,
		Sections: []extension.FormSection{{
			Fields: []extension.FormField{{ID: "mode", Kind: "radio", Label: "Mode"}},
		}},
	})

	// Headless / NoopUIContext returns Submitted=false cleanly.
	b := NewUIBridge(nil)
	res, err := b.HandleCall("ext", &CallPayload{Method: CallUIFormDialog, Args: reqRaw})
	if err != nil {
		t.Fatalf("noop formDialog: %v", err)
	}
	var got extension.FormDialogResponse
	if err := json.Unmarshal(res.Result, &got); err != nil || got.Submitted {
		t.Fatalf("noop formDialog = %s, err=%v", res.Result, err)
	}

	// Bound FormDialogUI receives request and returns values/notes.
	ui := &stubFormUI{
		UIContext: extension.NoopUIContext,
		resp: extension.FormDialogResponse{
			Submitted: true,
			Values:    map[string]any{"mode": "fast"},
			Notes:     map[string]string{"mode": "default"},
		},
	}
	b.SetUIContext(ui)
	res, err = b.HandleCall("ext", &CallPayload{Method: CallUIFormDialog, Args: reqRaw})
	if err != nil {
		t.Fatalf("bound formDialog: %v", err)
	}
	if !ui.gotReq.Inline || ui.gotReq.Title != "Setup" {
		t.Fatalf("ui.gotReq = %+v", ui.gotReq)
	}
	if err := json.Unmarshal(res.Result, &got); err != nil || !got.Submitted || got.Values["mode"] != "fast" || got.Notes["mode"] != "default" {
		t.Fatalf("bound formDialog = %s, err=%v", res.Result, err)
	}
}

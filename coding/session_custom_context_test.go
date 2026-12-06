// SPDX-License-Identifier: MIT

package coding

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

func TestResumeAndContextUsageSkipOpaqueCustomBodies(t *testing.T) {
	dir := t.TempDir()
	services, err := CreateAgentSessionServices(CreateAgentSessionServicesOptions{
		CWD: dir, AgentDir: filepath.Join(dir, "agent"),
		SettingsManager: NewInMemorySettingsManager(Settings{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer services.Close()
	faux := ai.NewFauxProvider(ai.FauxConfig{})
	if err := services.ModelRuntime().RegisterNativeProvider(faux.Provider()); err != nil {
		t.Fatal(err)
	}
	opts := SessionOptions{
		Model: faux.GetModel(), SessionDir: filepath.Join(dir, "sessions"),
		ResourceLoader: NoResources, SkipBuiltinTools: true,
	}
	initial, err := NewSession(services, opts)
	if err != nil {
		t.Fatal(err)
	}
	manager := initial.SessionManager()
	if _, err := manager.AppendMessage(agent.AgentMessage{User: &agent.UserMessage{Role: "user", Content: ai.UserText("kept question"), Timestamp: 1793952720000}}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AppendCustomMessageEntry("model-visible", "kept custom message", true, nil); err != nil {
		t.Fatal(err)
	}
	const records = 24
	payload := strings.Repeat("x", 256<<10)
	var lastID string
	for range records {
		lastID, err = manager.AppendCustomEntry("opaque", payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	path := *manager.GetSessionFile()
	if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	manager, err = SessionManagerFor(services, SessionStartOptions{ResumePath: path, SessionDir: opts.SessionDir})
	if err != nil {
		t.Fatal(err)
	}
	opts.SessionManager = manager
	before := manager.EntryReads()
	resumed, err := NewSession(services, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resumed.Close(); err != nil {
			t.Error(err)
		}
	}()
	messages := resumed.Messages()
	if usage := resumed.ContextUsage(); len(messages) != 2 || messages[0].User == nil ||
		messages[1].Role() != agent.RoleCustom || usage.Tokens == nil || *usage.Tokens == 0 {
		t.Fatalf("resume lost model-visible context: %v, %v", messages, usage)
	}
	if reads := manager.EntryReads() - before; reads != 0 {
		t.Fatalf("resume and usage read %d cold records with %d opaque custom entries", reads, records)
	}
	branch := manager.GetContextBranch()
	if entry, err := manager.ReadEntries(t.Context(), []string{lastID}); err != nil ||
		len(branch) == 0 || string(branch[len(branch)-1].Raw()) != string(entry[0].Raw()) {
		t.Fatal("explicit context branch lost the custom record", err)
	}
	projection := manager.BuildSessionProjectionView()
	if len(projection.Entries) != len(branch) ||
		string(projection.Entries[len(projection.Entries)-1].SourceEntry.Raw()) != string(branch[len(branch)-1].Raw()) {
		t.Fatal("explicit projection lost the custom entry's provenance")
	}
	if entry, ok := projection.Entries[len(projection.Entries)-1].SourceEntry.(extension.CustomEntry); !ok || entry.Data != payload {
		t.Fatal("explicit projection did not return the decoded custom entry")
	}

	faux.SetResponses([]ai.FauxResponseStep{ai.FauxStaticStep(ai.FauxResponse{
		Content: []ai.FauxContentBlock{ai.FauxText("continued")},
	})})
	before = manager.EntryReads()
	turn, err := resumed.Send(t.Context(), "follow-up")
	if err != nil || len(turn) == 0 || faux.CallCount() != 1 {
		t.Fatalf("could not continue the resumed session: calls=%d, %v", faux.CallCount(), err)
	}
	answer := turn[len(turn)-1].Assistant
	if answer == nil || answer.StopReason != ai.StopReasonStop || len(answer.Content) != 1 ||
		answer.Content[0] != (ai.TextContent{Text: "continued"}) {
		t.Fatalf("unexpected continued assistant response: %v", answer)
	}
	if reads := manager.EntryReads() - before; reads != 0 {
		t.Fatalf("continued turn read %d cold records", reads)
	}
}

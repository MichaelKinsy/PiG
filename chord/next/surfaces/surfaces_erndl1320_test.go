package surfaces

import (
	"path/filepath"
	"testing"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/host"
	"github.com/MichaelKinsy/PiG/chord/next/registries"
	"github.com/MichaelKinsy/PiG/chord/next/store"
	"github.com/MichaelKinsy/PiG/chord/sqlite/node"
)

func TestRenderMessageERNDL1320(t *testing.T) {
	t.Run("renders any plugin's message from the host's composed declarations and reports unknown namespaces", func(t *testing.T) {
		msgs, err := DefineMessages("acme.notes",
			LocaleCatalog{Locale: "en", Catalog: Catalog{
				"denied": "Access denied",
				"count": MessageFunc(func(_ *Language, args ...any) (string, error) {
					n, _ := args[0].(int)
					return "count=" + string(rune('0'+n)), nil
				}),
			}},
			LocaleCatalog{Locale: "fr", Catalog: Catalog{
				"denied": "Acces refuse",
				"count": MessageFunc(func(_ *Language, args ...any) (string, error) {
					n, _ := args[0].(int)
					return "compte=" + string(rune('0'+n)), nil
				}),
			}},
		)
		if err != nil {
			t.Fatalf("DefineMessages: %v", err)
		}
		if msgs.Translations[0].Declaration == nil || msgs.Translations[1].Declaration != nil {
			t.Fatalf("declaration should be attached only to first entry")
		}

		var conflicts []registries.RegistryConflict
		index, err := ComposeTranslations(registries.RegistryTable[[]Translation]{
			{Plugin: "@acme/notes", Value: msgs.Translations},
			{Plugin: "@acme/dup", Value: msgs.Translations},
		}, registries.ComposeContext{Report: func(c registries.RegistryConflict) { conflicts = append(conflicts, c) }})
		if err != nil {
			t.Fatalf("ComposeTranslations: %v", err)
		}
		if len(conflicts) == 0 {
			t.Fatalf("expected conflict for duplicate declaration")
		}

		var reports []MessagesReport
		lang, err := CreateLanguage("fr", index, func(r MessagesReport) { reports = append(reports, r) })
		if err != nil {
			t.Fatalf("CreateLanguage: %v", err)
		}
		if got := RenderMessage(msgs.Message("denied"), lang); got != "Acces refuse" {
			t.Fatalf("RenderMessage(fr) = %q, want Acces refuse", got)
		}
		if got := RenderMessage(msgs.Message("count", 3), lang); got != "compte=3" {
			t.Fatalf("RenderMessage(count) = %q, want compte=3", got)
		}
		if got := RenderMessage(MessageData{Namespace: "other.ns", Key: "missing", Params: []any{}}, lang); got != "missing" {
			t.Fatalf("RenderMessage(unknown) = %q, want missing", got)
		}
		if len(reports) != 1 || reports[0].Kind != ReportUnknown || reports[0].Namespace != "other.ns" {
			t.Fatalf("reports = %+v, want 1 unknown report", reports)
		}
	})
}

func TestPreferenceUsesHostPrincipalKeyERNDL1320(t *testing.T) {
	choice, err := PreferenceContract("acme.theme", contracts.Str())
	if err != nil {
		t.Fatalf("PreferenceContract: %v", err)
	}
	facet, err := PreferenceFacet(choice, "acme.theme.picks", contracts.Str(), "system")
	if err != nil {
		t.Fatalf("PreferenceFacet: %v", err)
	}
	db, err := node.OpenNodeSqliteDatabase(filepath.Join(t.TempDir(), "prefs.sqlite"), node.NodeSqliteDatabaseOptions{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	st, err := store.OpenStore(store.SqliteBackend(db), bg, store.StoreOptions{})
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer func() { _ = st.Close(bg) }()

	addr := serverKind.Address(nil)
	pk := data.NewPrincipalKeyFunction(func(p data.Principal) string {
		if p != nil {
			if u, ok := p.Value("user").(string); ok {
				return u
			}
		}
		return "anon"
	})
	h, err := host.CreateHost(host.HostOptions{
		Address:      &addr,
		Principal:    delta.JsonObjectOf("user", "42", "session", "s1"),
		PrincipalKey: pk,
		Store:        st,
		OnError:      func(host.HostError) {},
	})
	if err != nil {
		t.Fatalf("CreateHost: %v", err)
	}
	defer func() { _ = h.Close(bg) }()
	report, err := h.Load([]host.HostFacet{{Name: "@acme/prefs", Facet: facet}}, bg)
	if err != nil || len(report.Failed) != 0 {
		t.Fatalf("Load: %v %+v", err, report.Failed)
	}
	ref, err := h.Get(bg, choice, delta.NewJsonObject(0), host.GetOptions{})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer ref.Release()
	if _, err := ref.Call("choose", "dark", bg); err != nil {
		t.Fatalf("choose: %v", err)
	}
	got, err := ref.Member("pick").Value()
	if err != nil || got != "dark" {
		t.Fatalf("pick = %v, %v; want dark", got, err)
	}
}

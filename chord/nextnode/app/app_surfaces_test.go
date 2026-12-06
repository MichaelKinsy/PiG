package app

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/host"
	nextsurfaces "github.com/MichaelKinsy/PiG/chord/next/surfaces"
	chordhttp "github.com/MichaelKinsy/PiG/chord/nextnode/http"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/build"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/pluginstest"
	nodesurfaces "github.com/MichaelKinsy/PiG/chord/nextnode/surfaces"
)

// Ports packages/chord/test/node/surfaces/web.test.ts (Pi 1.5.1: the web surface's server side through the app kit; tui.test.ts is ported in
// chord/nextnode/tui/tui_kit_upstream_test.go) and
// tests the kit's surface steps (app_surfaces.go, Pi's `surfacesOf` and the `web`/`tui` options of app.ts): the surfaces' base
// hashes, their order in the rollout (the server's step, the workers', then the web's and the terminal's), the base marks their
// bundles' inputs give. A base bundle that does not build after the listen is reported and the server runs on (Pi 284e63d9: the
// test of a start that fails is `TestAppReportsABaseThatFailsAfterTheListenAndRunsOn...` in app_bases_test.go).
//
// Forced differences: none beyond the app kit's (D601: the client tree is vendored; the Go app serves it through the same
// routes). The tests' page template is Pi's, the HTTP requests go through net/http, and the dirty mark is awaited through the
// plugins state's watch (Pi polls it) after the watcher barrier (pluginstest.Settle, see reload_support_test.go: an in-place
// os.WriteFile emits truncate and write events on a separate watcher goroutine, and one handled after the build's snapshot keeps
// the plugin dirty by watcher.ts:201-208).

// surfacesFixture is the vendored fixtures' dir (the terminal entry the kit's terminal surface bundles).
func surfacesFixture(t testing.TB, path ...string) string {
	t.Helper()
	full, err := filepath.Abs(filepath.Join(append([]string{"..", "surfaces", "client", "pi", "chord", "test", "node", "fixtures"}, path...)...))
	if err != nil {
		t.Fatal(err)
	}
	return full
}

// webEntry writes a web entry (with a stylesheet) in a new directory: its path.
func webEntry(t testing.TB, text string) string {
	t.Helper()
	dir := t.TempDir()
	for file, body := range map[string]string{"style.css": ":root { --brand: red; }\n", "main.ts": "import \"./style.css\";\n" + text} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "main.ts")
}

const webStarted = "globalThis.started = true;\n"

// webPlugin is a web plugin's files: a facet with a stylesheet.
var webPlugin = map[string]string{
	"web.ts":    "import { defineFacet } from \"@test/app/v1\";\nimport \"./notes.css\";\nexport default defineFacet(() => {});",
	"notes.css": ".notes { color: var(--accent); }",
}

// webPage is the page template of these tests: the assets' tags in a minimal document.
func webPage(request chordhttp.HttpRequest, assets nodesurfaces.PageAssets) (string, error) {
	return "<!doctype html><title>t</title>" + nodesurfaces.PageScripts(assets, request.Nonce()) + "<div id=root></div>", nil
}

// withWeb adds the web kind and the web surface (entry, public or not) to the options.
func withWeb(entry string, public bool) func(*AppOptions) {
	return func(o *AppOptions) {
		o.Kinds = append(o.Kinds, AppKindEntry{Name: "web", Kind: AppKind{Platform: model.PlatformBrowser}})
		o.Web = &AppWeb{Entry: entry, Page: webPage, Public: public}
	}
}

// surfaceGet is a GET of path on port with headers.
func surfaceGet(t testing.TB, port int, path string, headers map[string]string) reply {
	t.Helper()
	ctx, cancel := context.WithTimeout(background, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return reply{status: response.StatusCode, headers: response.Header, body: body}
}

// ownerHeaders is a bearer header of a new owner sign-in of app.
func ownerHeaders(t testing.TB, app *App) map[string]string {
	t.Helper()
	signIns, err := app.Host.Get(background, SignIns, delta.NewJsonObject(0), host.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer signIns.Release()
	issued, err := signIns.Call("issue", delta.JsonObjectOf("principal", delta.JsonObjectOf("kind", "owner"), "label", "t", "kind", "device"), background)
	if err != nil {
		t.Fatal(err)
	}
	return bearer(issued.(*delta.JsonObject).Value("token").(string))
}

// webScripts is the current set of the web scripts object (release it with the returned function).
func webScripts(t testing.TB, app *App) (func() nextsurfaces.ScriptSet, func()) {
	t.Helper()
	scripts, err := app.Host.Get(background, nextsurfaces.WebScripts, delta.NewJsonObject(0), host.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	current := func() nextsurfaces.ScriptSet {
		value, err := scripts.Member("scripts").Value()
		if err != nil {
			t.Fatal(err)
		}
		return nextsurfaces.ScriptsStateOf(value).Set
	}
	return current, scripts.Release
}

// urlsOf are the `src`s and `href`s of a page, in order.
func urlsOf(html string) []string {
	var urls []string
	for _, found := range regexp.MustCompile(`(?:src|href)="([^"]+)"`).FindAllStringSubmatch(html, -1) {
		urls = append(urls, found[1])
	}
	return urls
}

// untilDirty returns once the watcher handled every file event written before the call and plugin is among the dirty plugins;
// the plugins state's watch wakes it. The barrier (pluginstest.Settle) keeps a trailing event of an in-place write (truncate
// then write) from arriving after a following ApplyChanges snapshots the marks, which would rightly leave the plugin dirty.
func untilDirty(t testing.TB, app *App, plugin string) {
	t.Helper()
	pluginstest.Settle(t, app.Plugins.Component)
	untilMarks(t, app, plugin+" dirty", func(m plugins.PluginsState) bool {
		return slices.Contains(m.Dirty, plugin)
	})
}

// untilBase returns once the plugins' base mark is set.
func untilBase(t testing.TB, app *App) {
	t.Helper()
	untilMarks(t, app, "the base mark", func(m plugins.PluginsState) bool { return len(m.Base) > 0 })
}

func TestWebSurfaceServesThePageWithTheBootstrapTheScriptsAndTheStylesheetsTheFilesForever(t *testing.T) {
	s := startTestApp(t, map[string]map[string]string{"notes": webPlugin}, withWeb(webEntry(t, webStarted), false))
	headers := ownerHeaders(t, s.app)
	answer := surfaceGet(t, s.port, "/", headers)
	if answer.status != 200 {
		t.Fatalf("page = %d %s", answer.status, answer.body)
	}
	html := string(answer.body)
	csp := answer.headers.Get("Content-Security-Policy")
	found := regexp.MustCompile(`script-src [^;]*'nonce-([^']+)'`).FindStringSubmatch(csp)
	if found == nil {
		t.Fatalf("no script nonce in the CSP %q", csp)
	}
	nonce := found[1]
	base := s.app.Web.Base()
	if want := `<script nonce="` + nonce + `">globalThis.chordPage={"base":"` + base + `"`; !strings.Contains(html, want) {
		t.Fatalf("the page has no bootstrap %q: %s", want, html)
	}
	if !strings.Contains(csp, "style-src 'self'") {
		t.Fatalf("csp = %q", csp)
	}
	// Scripts from the surface's files and the nonce only, not any same-origin response (Opus L8).
	if want := "script-src http://127.0.0.1:" + strconv.Itoa(s.port) + "/_chord/web/ 'nonce-" + nonce + "'"; !strings.Contains(csp, want) {
		t.Fatalf("csp = %q, want it to contain %q", csp, want)
	}
	urls := urlsOf(html)
	if len(urls) != 4 || urls[0] != "/_chord/web/base."+base+".css" || urls[3] != "/_chord/web/base."+base+".js" ||
		!regexp.MustCompile(`^/_chord/web/plugin/@test~notes\.[0-9a-f]+\.[0-9a-f]{16}\.css$`).MatchString(urls[1]) ||
		!regexp.MustCompile(`^/_chord/web/plugins\.[0-9a-f]{16}\.js$`).MatchString(urls[2]) {
		t.Fatalf("urls = %v", urls)
	}
	for _, url := range urls {
		file := surfaceGet(t, s.port, url, headers)
		if file.status != 200 || file.headers.Get("Cache-Control") != "private, max-age=31536000, immutable" {
			t.Fatalf("%s = %d, cache-control %q", url, file.status, file.headers.Get("Cache-Control"))
		}
	}
	script := surfaceGet(t, s.port, urls[3], headers)
	if got := script.headers.Get("Content-Type"); got != "text/javascript; charset=utf-8" {
		t.Fatalf("content type = %q", got)
	}
	if !strings.Contains(string(script.body), "globalThis.started=!0") {
		t.Fatalf("the base script does not start the app: %.200s", script.body)
	}
	if style := surfaceGet(t, s.port, urls[0], headers); !strings.Contains(string(style.body), "--brand:") {
		t.Fatalf("the base stylesheet: %s", style.body)
	}
}

func TestWebSurfaceAnswersTheCurrentBaseHashPubliclyAndRefusesThePageAndFilesToARequestWithoutASignIn(t *testing.T) {
	s := startTestApp(t, nil, withWeb(webEntry(t, webStarted), false))
	base := surfaceGet(t, s.port, "/_chord/web/base", nil)
	if base.status != 200 || string(base.body) != `"`+s.app.Web.Base()+`"` || base.headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("base = %d %s (cache-control %q)", base.status, base.body, base.headers.Get("Cache-Control"))
	}
	if status := surfaceGet(t, s.port, "/", nil).status; status != 401 {
		t.Fatalf("page without a sign-in = %d, want 401", status)
	}
	if status := surfaceGet(t, s.port, "/_chord/web/base."+s.app.Web.Base()+".js", nil).status; status != 401 {
		t.Fatalf("base script without a sign-in = %d, want 401", status)
	}
	// One app at a time: the leak check of each app's cleanup would see the other's goroutines.
	if err := s.app.Close(background); err != nil {
		t.Fatal(err)
	}
	open := startTestApp(t, nil, withWeb(webEntry(t, webStarted), true))
	if status := surfaceGet(t, open.port, "/", nil).status; status != 200 {
		t.Fatalf("public page = %d, want 200", status)
	}
}

func TestWebSurfaceRebuildsTheBaseBundleAtEachStartTheSameCodeGivesTheSameHashOtherCodeAnother(t *testing.T) {
	main := webEntry(t, webStarted)
	first := startTestApp(t, nil, withWeb(main, false))
	hash := first.app.Web.Base()
	if err := first.app.Close(background); err != nil {
		t.Fatal(err)
	}
	restart := func() string {
		again := startTestApp(t, nil, func(o *AppOptions) {
			withWeb(main, false)(o)
			o.DataDir, o.Root = first.dataDir, first.root
		})
		hash := again.app.Web.Base()
		if err := again.app.Close(background); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	if got := restart(); got != hash {
		t.Fatalf("the same code gave %s, want %s", got, hash)
	}
	if err := os.WriteFile(main, []byte("import \"./style.css\";\nglobalThis.started = \"changed\";\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := restart(); got == hash {
		t.Fatalf("other code gave the same hash %s", hash)
	}
}

func TestWebSurfaceServesEachWebFacetAsAScriptThatRegistersItselfAndTheSetAsOneCombinedFileNoEval(t *testing.T) {
	s := startTestApp(t, map[string]map[string]string{"notes": webPlugin}, withWeb(webEntry(t, webStarted), false))
	headers := ownerHeaders(t, s.app)
	current, release := webScripts(t, s.app)
	defer release()
	set := current()
	if set.Base != s.app.Web.Base() || len(set.Plugins) != 1 {
		t.Fatalf("set = %+v, want the base %s and one plugin", set, s.app.Web.Base())
	}
	entry := set.Plugins[0]
	if entry.Name != "@test/notes" || !regexp.MustCompile(`^[0-9a-f]+$`).MatchString(entry.Digest) ||
		entry.URL != "/_chord/web/plugin/@test~notes."+entry.Digest+".js" || entry.CSS == nil ||
		!regexp.MustCompile(`^/_chord/web/plugin/@test~notes\.`+entry.Digest+`\.[0-9a-f]{16}\.css$`).MatchString(*entry.CSS) {
		t.Fatalf("entry = %+v", entry)
	}
	script := string(surfaceGet(t, s.port, entry.URL, headers).body)
	if !strings.HasPrefix(script, `chordFacet("@test/notes","`+entry.Digest+`",(function (require, module, exports) {`) {
		t.Fatalf("script = %.160s", script)
	}
	if regexp.MustCompile(`\beval\(|new Function`).MatchString(script) {
		t.Fatal("the script evaluates a string")
	}
	combined := string(surfaceGet(t, s.port, set.Combined, headers).body)
	// The combined file without source maps (a browser reads one per file); each script keeps its own (Fable L8).
	if !regexp.MustCompile(`\n//# sourceMappingURL=data:application/json;base64,`).MatchString(script) {
		t.Fatal("the script has no source map of its own")
	}
	if strings.Contains(combined, "sourceMappingURL") {
		t.Fatal("the combined file has a source map")
	}
	if want := regexp.MustCompile(`\n//# sourceMappingURL=data:[^\n]*`).ReplaceAllString(script, ""); combined != want {
		t.Fatal("the combined file is not the script without its source map")
	}
}

func TestWebSurfaceKeepsAPluginsAssetsWhileItKeepsItsOldScriptAfterFailedBuildsOpusL4FableM3(t *testing.T) {
	pictured := map[string]string{
		"web.ts":   "import { defineFacet } from \"@test/app/v1\";\nimport icon from \"./icon.svg?url\";\nexport default defineFacet(() => { void icon; });",
		"icon.svg": "<svg/>",
	}
	s := startTestApp(t, map[string]map[string]string{"pictured": pictured, "notes": webPlugin}, withWeb(webEntry(t, webStarted), false))
	headers := ownerHeaders(t, s.app)
	current, release := webScripts(t, s.app)
	defer release()
	var script string
	for _, entry := range current().Plugins {
		if entry.Name == "@test/pictured" {
			script = string(surfaceGet(t, s.port, entry.URL, headers).body)
		}
	}
	found := regexp.MustCompile(`"(/_chord/web/assets/icon-[^"]+)"`).FindStringSubmatch(script)
	if found == nil {
		t.Fatalf("the pictured script names no asset: %.300s", script)
	}
	if err := os.WriteFile(filepath.Join(s.root, "pictured", "web.ts"), []byte("export default {"), 0o644); err != nil {
		t.Fatal(err)
	}
	for round := range 6 {
		if err := os.WriteFile(filepath.Join(s.root, "notes", "notes.css"), []byte(".notes { order: "+strconv.Itoa(round)+"; }"), 0o644); err != nil {
			t.Fatal(err)
		}
		untilDirty(t, s.app, "@test/notes")
		if _, err := s.app.ApplyChanges(background); err != nil {
			t.Fatal(err)
		}
	}
	if status := surfaceGet(t, s.port, found[1], headers).status; status != 200 {
		t.Fatalf("the asset %s = %d after six rollouts with the plugin's build failing", found[1], status)
	}
}

func TestWebSurfacePublishesANewSetOnARolloutWithoutWaitingForClientsThePreviousFilesStayServed(t *testing.T) {
	s := startTestApp(t, map[string]map[string]string{"notes": webPlugin}, withWeb(webEntry(t, webStarted), false))
	headers := ownerHeaders(t, s.app)
	current, release := webScripts(t, s.app)
	defer release()
	before := current()
	if err := os.WriteFile(filepath.Join(s.root, "notes", "notes.css"), []byte(".notes { color: var(--fg); }"), 0o644); err != nil {
		t.Fatal(err)
	}
	untilDirty(t, s.app, "@test/notes")
	result, err := s.app.ApplyChanges(background)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, step := range result.Steps {
		names = append(names, step.Name)
	}
	if !reflect.DeepEqual(names, []string{"server", "web"}) {
		t.Fatalf("steps = %v, want [server web]", names)
	}
	hosts := result.Steps[1].Hosts
	if len(hosts) != 1 || hosts[0].Kind != plugins.RolloutReloaded || hosts[0].Host != "web" || hosts[0].Error != nil ||
		!reflect.DeepEqual(hosts[0].Report.Plugins.Changed, []string{"@test/notes"}) || len(hosts[0].Report.Plugins.Added) != 0 ||
		len(hosts[0].Report.Plugins.Removed) != 0 || len(hosts[0].Report.Failed) != 0 || len(hosts[0].Report.Objects) != 0 {
		t.Fatalf("web step = %+v", hosts)
	}
	after := current()
	if after.Plugins[0].Digest == before.Plugins[0].Digest {
		t.Fatalf("the plugin's digest did not change: %s", after.Plugins[0].Digest)
	}
	if dirty := s.app.Plugins.Component.Marks().Dirty; len(dirty) != 0 {
		t.Fatalf("dirty after the rollout = %v", dirty)
	}
	for _, url := range []string{before.Plugins[0].URL, before.Combined, after.Plugins[0].URL, after.Combined} {
		if status := surfaceGet(t, s.port, url, headers).status; status != 200 {
			t.Fatalf("%s = %d, want 200", url, status)
		}
	}
}

// surfaceApp is an app with the web surface and the terminal surface (the vendored fixtures' terminal entry), a web plugin and a
// terminal plugin.
func surfaceApp(t testing.TB) started {
	t.Helper()
	tuiAPI := surfacesFixture(t, "tui", "api.ts")
	files := map[string]map[string]string{
		"notes": webPlugin,
		"lines": {"tui.ts": "import { defineFacet } from \"@test/app/v1\";\nexport default defineFacet(() => {});"},
	}
	return startTestApp(t, files, func(o *AppOptions) {
		withWeb(webEntry(t, webStarted), false)(o)
		o.Kinds = append(o.Kinds, AppKindEntry{Name: "tui", Kind: AppKind{Platform: model.PlatformNode, Packages: map[string]string{"@test/app/v1/tui": tuiAPI}}})
		o.Tui = &AppTui{Entry: surfacesFixture(t, "tui", "main.ts"), Conditions: []string{"source"}}
	})
}

func TestAppRunsTheWebAndTheTerminalSurfacesWithTheirOwnBaseBundles(t *testing.T) {
	s := surfaceApp(t)
	if s.app.Web == nil || s.app.Tui == nil || s.app.Web.Base() == "" || s.app.Tui.Base() == "" || s.app.Web.Base() == s.app.Tui.Base() {
		t.Fatalf("surfaces: web %+v, tui %+v", s.app.Web, s.app.Tui)
	}
	if got := surfaceGet(t, s.port, "/_chord/web/base", nil); string(got.body) != `"`+s.app.Web.Base()+`"` {
		t.Fatalf("web base = %s", got.body)
	}
	if got := surfaceGet(t, s.port, "/_chord/tui/base", nil); string(got.body) != `"`+s.app.Tui.Base()+`"` {
		t.Fatalf("tui base = %s", got.body)
	}
	if err := s.app.Close(background); err != nil {
		t.Fatal(err)
	}
	bare := startTestApp(t, nil, nil)
	if bare.app.Web != nil || bare.app.Tui != nil {
		t.Fatalf("an app without surfaces has %+v, %+v", bare.app.Web, bare.app.Tui)
	}
	if status := surfaceGet(t, bare.port, "/_chord/web/base", nil).status; status != 404 {
		t.Fatalf("web base of an app without a web surface = %d, want 404", status)
	}
}

// Pi 53af02378 (webSurface and tuiSurface take tsconfig; app.ts spreads options.web and options.tui into them): an app whose web and terminal
// entries import a package that exports only an unbuilt dist/ builds both bases through the given tsconfig's `paths` (without it
// the imports do not resolve: TestConditionsResolvesThroughAGivenTsconfigsPaths...).
func TestAppSurfacesBuildTheirBasesThroughAGivenTsconfigsPathsPi53af02378(t *testing.T) {
	dir := t.TempDir()
	for file, body := range map[string]string{
		"workspace/aiish/package.json":          `{"name":"aiish","type":"module","exports":{"./utils/*":{"import":"./dist/utils/*.js"}}}`,
		"workspace/aiish/src/utils/estimate.ts": "export const from: string = \"paths\";\n",
		"tsconfig.json":                         `{"compilerOptions":{"paths":{"aiish/*":["./workspace/aiish/src/*.ts"]}}}`,
		"web.ts":                                "import { from } from \"aiish/utils/estimate\";\nglobalThis.started = from;\n",
		"tui.ts":                                "import { from } from \"aiish/utils/estimate\";\nglobalThis.started = from;\n",
	} {
		path := filepath.Join(dir, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tuiAPI := surfacesFixture(t, "tui", "api.ts")
	tsconfig := filepath.Join(dir, "tsconfig.json")
	s := startTestApp(t, nil, func(o *AppOptions) {
		withWeb(filepath.Join(dir, "web.ts"), false)(o)
		o.Web.Tsconfig = tsconfig
		o.Kinds = append(o.Kinds, AppKindEntry{Name: "tui", Kind: AppKind{Platform: model.PlatformNode, Packages: map[string]string{"@test/app/v1/tui": tuiAPI}}})
		o.Tui = &AppTui{Entry: filepath.Join(dir, "tui.ts"), Conditions: []string{}, Tsconfig: tsconfig}
	})
	if s.app.Web.Base() == "" || s.app.Tui.Base() == "" {
		t.Fatalf("web base %q, tui base %q: a base did not build through the tsconfig", s.app.Web.Base(), s.app.Tui.Base())
	}
}

func TestAppAppliesChangesToTheServerThenTheWebAndTheTerminalSurfacesEachWithItsOwnPlugins(t *testing.T) {
	s := surfaceApp(t)
	if err := os.WriteFile(filepath.Join(s.root, "lines", "tui.ts"), []byte("import { defineFacet } from \"@test/app/v1\";\nexport default defineFacet(() => { void 1; });"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.root, "notes", "notes.css"), []byte(".notes { order: 1; }"), 0o644); err != nil {
		t.Fatal(err)
	}
	untilDirty(t, s.app, "@test/lines")
	untilDirty(t, s.app, "@test/notes")
	result, err := s.app.ApplyChanges(background)
	if err != nil {
		t.Fatal(err)
	}
	if result.Stopped != nil {
		t.Fatalf("rollout stopped: %+v", result.Stopped)
	}
	changed := map[string][]string{}
	var names []string
	for _, step := range result.Steps {
		names = append(names, step.Name)
		for _, each := range step.Hosts {
			if each.Error != nil {
				t.Fatalf("%s: %v", step.Name, each.Error)
			}
			changed[step.Name] = append(changed[step.Name], each.Report.Plugins.Changed...)
		}
	}
	if want := []string{"server", "web", "tui"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("steps = %v, want %v", names, want)
	}
	if !reflect.DeepEqual(changed["web"], []string{"@test/notes"}) || !reflect.DeepEqual(changed["tui"], []string{"@test/lines"}) {
		t.Fatalf("changed plugins by step = %v: the web step rolls out the web plugins, the terminal step the terminal plugins", changed)
	}
	if dirty := s.app.Plugins.Component.Marks().Dirty; len(dirty) != 0 {
		t.Fatalf("dirty after the rollout = %v", dirty)
	}
}

func TestAppMarksBaseForAChangeOfTheWebSurfacesBaseBundleInputs(t *testing.T) {
	for file, text := range map[string]string{"style.css": ":root { --brand: blue; }\n", "main.ts": "import \"./style.css\";\nglobalThis.started = 2;\n"} {
		t.Run(file, func(t *testing.T) {
			main := webEntry(t, webStarted)
			s := startTestApp(t, nil, withWeb(main, false))
			if len(s.app.Plugins.Component.Marks().Base) > 0 {
				t.Fatal("base is marked at start")
			}
			if err := os.WriteFile(filepath.Join(filepath.Dir(main), file), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			untilBase(t, s.app)
		})
	}
}

// An app with an HTTP stack of its own serves the surface itself (Pi 22fe46c7b: webSurface(server, { routes: false })): the surface
// contributes no Http routes and gives file, pageAssets and base. Forced difference: Go's optional routes flag is the pointer Routes.
func TestAnAppServingTheSurfaceItselfRoutesFalseContributesNoRoutesAndGivesTheFilesThePagesAssetsAndTheBaseHash(t *testing.T) {
	root := filepath.Join(t.TempDir(), "plugins")
	if err := os.MkdirAll(filepath.Join(root, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	for file, text := range map[string]string{"package.json": `{ "name": "notes" }`, "web.ts": "export default { setup() {} };\n"} {
		if err := os.WriteFile(filepath.Join(root, "notes", file), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	kind, err := contracts.NewHostKind("server")
	if err != nil {
		t.Fatal(err)
	}
	address := kind.Address(nil)
	server, err := host.CreateHost(host.HostOptions{Address: &address, Principal: delta.JsonObjectOf("kind", "server"), OnError: func(host.HostError) {}})
	if err != nil {
		t.Fatal(err)
	}
	created := plugins.CreatePlugins(plugins.PluginsOptions{
		Build: build.BuildFacet, Roots: []model.PluginRoot{{Path: root}}, Kinds: []plugins.KindEntry{{Name: "web", Definition: plugins.KindDefinition{Platform: model.PlatformBrowser}}},
	}, chordctx.Background())
	routes := false
	web := nodesurfaces.NewWebSurface(nodesurfaces.WebSurfaceOptions{Plugins: created, Entry: webEntry(t, webStarted), Routes: &routes}, background)
	component := chordhttp.CreateHttp(server, chordhttp.HttpOptions{OnError: func(chordhttp.HttpError) {}}, background)
	defer func() {
		component.Close(background)
		_ = server.Close(background)
		created.Close()
	}()
	if report, err := server.Load([]host.HostFacet{
		{Name: "chord.http", Facet: component.Facet()},
		{Name: "chord.web", Facet: web.Facet},
		{Name: "chord.web.scripts", Facet: web.Scripts},
	}, background); err != nil || len(report.Failed) != 0 {
		t.Fatalf("load = %+v, %v", report.Failed, err)
	}
	if built := web.Build(); built.Kind != nodesurfaces.SurfaceBuiltKindBuilt {
		t.Fatalf("build = %+v", built)
	}
	// The surface's public route of every app serving it through the HTTP component: none here.
	request, err := http.NewRequest(http.MethodGet, "http://127.0.0.1/_chord/web/base", nil)
	if err != nil {
		t.Fatal(err)
	}
	asked := component.Fetch(request, chordhttp.Connection{LocalAddress: "127.0.0.1", LocalPort: 80, RemoteAddress: "127.0.0.1"})
	_ = asked.Body.Close()
	if asked.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", asked.StatusCode)
	}
	base, err := web.Base(background)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(base) {
		t.Fatalf("base = %q", base)
	}
	assets, err := web.PageAssets(background)
	if err != nil {
		t.Fatal(err)
	}
	scripts, err := server.Get(background, nextsurfaces.WebScripts, delta.NewJsonObject(0), host.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer scripts.Release()
	value, err := scripts.Member("scripts").Value()
	if err != nil {
		t.Fatal(err)
	}
	set := nextsurfaces.ScriptsStateOf(value).Set
	var names []string
	for _, entry := range set.Plugins {
		names = append(names, entry.Name)
	}
	if !reflect.DeepEqual(names, []string{"notes"}) {
		t.Fatalf("plugins = %v", names)
	}
	want := nodesurfaces.PageAssets{
		Bootstrap: nodesurfaces.PageBootstrap(base, set),
		Script:    "/_chord/web/base." + base + ".js",
		Plugins:   set.Combined,
		Styles:    []string{"/_chord/web/base." + base + ".css"},
	}
	if assets == nil || !reflect.DeepEqual(*assets, want) {
		t.Fatalf("assets = %+v, want %+v", assets, want)
	}
	file, err := web.File(set.Combined, background)
	if err != nil || file.Kind != chordhttp.KindBytes {
		t.Fatalf("file = %+v, %v, want bytes", file, err)
	}
	missing, err := web.File("/_chord/web/none.js", background)
	if err != nil || missing.Kind != chordhttp.KindError {
		t.Fatalf("missing = %+v, %v, want error", missing, err)
	}
}

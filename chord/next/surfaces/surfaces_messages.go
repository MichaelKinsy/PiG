package surfaces

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
)

// Ports packages/chord/src/surfaces/messages.ts. A plugin defines its texts once, per namespace: DefineMessages takes
// the catalogs by locale, the first defining the keys. A Messages renders in a language: bound to one (In), or plain,
// in the first catalog. Message builds a message as data (`{namespace, key, params}`) for state, notices and errors,
// which each client renders with Render in its own language, checked at run time (it crossed a link).

// MessageFunc is a message that is a function of its arguments (plurals, word order). Its language is the one the
// message renders in, nil outside a render (language mechanics: Pi's current language is this parameter). It returns the error a
// JavaScript message would throw (its arguments do not fit).
type MessageFunc func(lang *Language, args ...any) (string, error)

// MessageValue is a message's value: a string, or a MessageFunc.
type MessageValue any

// Catalog is the messages of one namespace in one language, by key.
type Catalog map[string]MessageValue

// LocaleCatalog is one catalog of DefineMessages with its locale, in the order the plugin lists them (the first defines
// the keys).
type LocaleCatalog struct {
	Locale  string
	Catalog Catalog
}

// MessageParam is re-exported from contracts (Pi v1.7.0 surfaces/index.ts).
type MessageParam = contracts.MessageParam

// MessageData is re-exported from contracts (Pi v1.7.0 surfaces/index.ts).
type MessageData = contracts.MessageData

// MessageSchema is re-exported from contracts (Pi v1.7.0 surfaces/index.ts).
var MessageSchema = contracts.MessageSchema

// MessagesSource is a namespace's declaration as DefineMessages made it: its own catalogs by canonical locale, and its
// first, which defines the keys. What its Messages and RenderMessage render from (ERNDL-1320).
type MessagesSource struct {
	Namespace string
	Own       map[string]Catalog
	First     Catalog
}

// Messages is a plugin's messages: its namespace, its catalogs as contributions, and the renderings.
type Messages struct {
	Namespace string
	// Translations are its catalogs as `Translations` entries: a facet that renders contributes them.
	Translations []Translation
	source       *MessagesSource
}

// DefineMessages is the messages of namespace (a name like a type's, `[a-z0-9@/._~-]`) in catalogs by locale; the first
// catalog defines the keys.
func DefineMessages(namespace string, catalogs ...LocaleCatalog) (*Messages, error) {
	// Declaration policy: a namespace is a name, a catalog's key a language tag.
	if err := contracts.CheckName(namespace, "A messages namespace"); err != nil {
		return nil, err
	}
	own := map[string]Catalog{}
	var order []string
	for _, entry := range catalogs {
		canonical, ok := CanonicalLocale(entry.Locale)
		if !ok {
			return nil, fmt.Errorf("%s: %q is no language tag", namespace, entry.Locale)
		}
		if _, seen := own[canonical]; !seen {
			order = append(order, canonical)
		}
		own[canonical] = entry.Catalog
	}
	if len(order) == 0 {
		return nil, fmt.Errorf("%s: defineMessages needs a catalog", namespace)
	}
	first := own[order[0]]
	// Pi types every catalog by the first (CatalogShape, a compile error): the same intention at the declaration, where a
	// catalog with another key set, or a text where the first has a function, is refused.
	for _, locale := range order[1:] {
		if err := matchesFirst(first, own[locale]); err != nil {
			return nil, fmt.Errorf("%s: the %s catalog %w", namespace, locale, err)
		}
	}
	source := &MessagesSource{Namespace: namespace, Own: own, First: first}
	m := &Messages{Namespace: namespace, source: source}
	for index, locale := range order {
		tr := Translation{Namespace: namespace, Locale: locale, Messages: own[locale]}
		if index == 0 {
			tr.Declaration = source
		}
		m.Translations = append(m.Translations, tr)
	}
	return m, nil
}

// T renders the message key with its arguments in the first catalog (Pi's `t(...)` outside a render).
func (m *Messages) T(key string, args ...any) (string, error) { return m.In(nil).T(key, args...) }

// Render renders a message as data in the first catalog.
func (m *Messages) Render(message MessageData) string { return m.In(nil).Render(message) }

// matchesFirst is nil when catalog has the keys of first, no other, each a text where first's is and a function where
// first's is (the signatures are Go's untyped args).
func matchesFirst(first, catalog Catalog) error {
	for _, key := range slices.Sorted(maps.Keys(first)) {
		other, has := catalog[key]
		if !has {
			return fmt.Errorf("lacks the key %q of the first", key)
		}
		_, firstText := first[key].(string)
		_, otherText := other.(string)
		if firstText != otherText {
			return fmt.Errorf("has a text and a function for the key %q where the first has the other", key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(catalog)) {
		if _, has := first[key]; !has {
			return fmt.Errorf("has the key %q the first lacks", key)
		}
	}
	return nil
}

// isMessageParam is whether value is a MessageParam: plain JSON that crosses a link (a text, a number, a boolean or null).
func isMessageParam(value any) bool {
	switch value.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return true
	}
	return false
}

// Message is the message key with its arguments as data, for state that clients render. Pi types it at compile time (DataKeys:
// a key of the catalog whose arguments are all MessageParams); a Go call that breaks that, a key the first catalog lacks or an
// argument that is no plain data (a time.Time would not cross a link), panics, as a constructor does where TypeScript rejects
// the call at compile time.
func (m *Messages) Message(key string, params ...any) MessageData {
	if _, ok := m.source.First[key]; !ok {
		panic(fmt.Sprintf("%s: %q is not a message", m.Namespace, key))
	}
	for i, param := range params {
		if !isMessageParam(param) {
			panic(fmt.Sprintf("%s: the argument %d of message %q is %T, no plain data that crosses a link", m.Namespace, i, key, param))
		}
	}
	return MessageData{Namespace: m.Namespace, Key: key, Params: append([]any{}, params...)}
}

// Translator renders the messages of one namespace in one language.
type Translator struct {
	messages *Messages
	language *Language
}

// In is `t` in language (nil: the first catalog).
func (m *Messages) In(language *Language) *Translator {
	return &Translator{messages: m, language: language}
}

// InScope is `t` in the current language of ctx (Pi's `t` outside `in`: the language of the render under way, the first
// catalog outside one).
func (m *Messages) InScope(ctx context.Context) *Translator { return m.In(CurrentLanguage(ctx)) }

// T renders the message key with its arguments: down the language's chain, at each locale the host's contributed
// catalog, then the plugin's own; else the first catalog. A key the first catalog lacks is an error.
func (t *Translator) T(key string, args ...any) (string, error) {
	return renderKey(t.messages.source, t.language, key, args)
}

// Render renders a message as data. Checked first (wire input: the message crossed a link as state): another
// namespace, a key the first catalog lacks or params that fit no message show the key, reported.
func (t *Translator) Render(message MessageData) string {
	return renderData(t.messages.source, t.language, message)
}

// RenderMessage renders a message of any namespace as data in language, as its plugin's t.Render renders it: from the
// declaration its DefineMessages contributed to the host (TranslationIndex.Own); a namespace the host has none of
// shows the key, reported (ERNDL-1320).
func RenderMessage(message MessageData, language *Language) string {
	if language != nil && language.Translations != nil {
		if own, ok := language.Translations.Own[message.Namespace]; ok && own.Value != nil {
			return renderData(own.Value, language, message)
		}
	}
	if language != nil {
		language.Report(MessagesReport{Kind: ReportUnknown, Namespace: message.Namespace, Key: message.Key, Expected: message.Namespace})
	}
	return message.Key
}

func renderKey(source *MessagesSource, language *Language, key string, args []any) (string, error) {
	if language == nil {
		return call(nil, source.First, key, args)
	}
	for index, locale := range language.Chain {
		contributed, hasContributed := language.Translations.Catalogs[source.Namespace][locale]
		if hasContributed {
			if _, ok := contributed.Value.Messages[key]; ok {
				text, err := call(language, contributed.Value.Messages, key, args)
				if err == nil {
					return foundMessage(language, source, key, index, text), nil
				}
				// A contributed catalog is a plugin's code: reported, and the chain goes on (design §17).
				language.Report(MessagesReport{
					Kind: ReportFailed, Namespace: source.Namespace, Locale: locale, Key: key, Plugin: contributed.Plugin, Error: err,
				})
			}
		}
		own, hasOwn := source.Own[locale]
		if hasOwn && (!hasContributed || !sameCatalog(own, contributed.Value.Messages)) {
			if _, ok := own[key]; ok {
				text, err := call(language, own, key, args)
				if err != nil {
					return "", err
				}
				return foundMessage(language, source, key, index, text), nil
			}
		}
	}
	text, err := call(language, source.First, key, args)
	if err != nil {
		return "", err
	}
	return foundMessage(language, source, key, len(language.Chain), text), nil
}

// foundMessage is text, found at index in language's chain (its length: the first catalog), a fallback reported past the
// first.
func foundMessage(language *Language, source *MessagesSource, key string, index int, text string) string {
	if index > 0 {
		used := ""
		if index < len(language.Chain) {
			used = language.Chain[index]
		}
		language.Report(MessagesReport{Kind: ReportFallback, Namespace: source.Namespace, Locale: language.Locale, Key: key, Used: used})
	}
	return text
}

func renderData(source *MessagesSource, language *Language, message MessageData) string {
	_, known := source.First[message.Key]
	if message.Namespace != source.Namespace || !known || message.Params == nil {
		if language != nil {
			language.Report(MessagesReport{Kind: ReportUnknown, Namespace: message.Namespace, Key: message.Key, Expected: source.Namespace})
		}
		return message.Key
	}
	text, err := renderKey(source, language, message.Key, message.Params)
	if err != nil {
		if language != nil {
			language.Report(MessagesReport{Kind: ReportFailed, Namespace: message.Namespace, Locale: language.Locale, Key: message.Key, Error: err})
		}
		return message.Key
	}
	return text
}

// call is a message's text: the text, or the function called with args. A panic is the error a throw would be; a key
// the catalog lacks is the TypeError JavaScript throws calling `undefined`.
func call(language *Language, catalog Catalog, key string, args []any) (text string, err error) {
	value, ok := catalog[key]
	if !ok {
		return "", fmt.Errorf("%s is not a message", key)
	}
	switch v := value.(type) {
	case string:
		return v, nil
	case MessageFunc:
		defer func() {
			if recovered := recover(); recovered != nil {
				text, err = "", fmt.Errorf("message %s panicked: %v", key, recovered)
			}
		}()
		return v(language, args...)
	default:
		return "", fmt.Errorf("message %s is a %T: a string or a MessageFunc", key, value)
	}
}

// sameCatalog is JavaScript's identity of two catalogs: one map.
func sameCatalog(a, b Catalog) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

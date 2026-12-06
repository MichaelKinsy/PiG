package agent

// Ports packages/env/daemon/src/agent/forwards.rs

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	maxForwards = 50
	maxName     = 40
	idAlphabet  = "abcdefghijklmnopqrstuvwxyz0123456789"
	idLength    = 10
)

// ForwardError is a structured protocol error returned by Forwards.Handle.
type ForwardError struct {
	Code    string
	Message string
	Path    string
}

func (e *ForwardError) Error() string { return e.Message }

// Forward is one port forward on this machine.
type Forward struct {
	ID     string
	Port   uint16
	Name   *string
	Public bool
	Tag    any
}

// AdmissionKind describes the outcome of Forwards.Admit.
type AdmissionKind int

const (
	AdmissionUnknown AdmissionKind = iota
	AdmissionFull
	AdmissionAdmitted
)

// Forwards manages port forwards in memory and persists them to forwards.json.
type Forwards struct {
	path     string
	origin   *string
	mu       sync.Mutex
	list     []Forward
	visitors *Visitors
}

// OpenForwards loads forwards from path (empty if absent).
func OpenForwards(path string, origin *string) (*Forwards, error) {
	var list []Forward
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err == nil {
		list, err = parseForwards(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %s", path, err.Error())
		}
	}
	return &Forwards{
		path:     path,
		origin:   origin,
		list:     list,
		visitors: NewVisitors(),
	}, nil
}

// Get looks up a forward by id.
func (f *Forwards) Get(id string) (Forward, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, fwd := range f.list {
		if fwd.ID == id {
			return fwd, true
		}
	}
	return Forward{}, false
}

// Admit checks whether an anonymous visitor may open a channel of kind to public forward id.
func (f *Forwards) Admit(id string, kind VisitKind, end func()) (AdmissionKind, Forward, *Visit) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, fwd := range f.list {
		if fwd.ID == id && fwd.Public {
			visit := f.visitors.Admit(id, kind, end)
			if visit == nil {
				return AdmissionFull, Forward{}, nil
			}
			return AdmissionAdmitted, fwd, visit
		}
	}
	return AdmissionUnknown, Forward{}, nil
}

// Handle executes one of the forward protocol operations: "forwards", "forwardSet", or "forwardRemove".
func (f *Forwards) Handle(op string, req map[string]any) (map[string]any, *ForwardError) {
	switch op {
	case "forwards":
		f.mu.Lock()
		views := make([]map[string]any, len(f.list))
		for i := range f.list {
			views[i] = f.view(&f.list[i])
		}
		f.mu.Unlock()
		var origin any
		if f.origin != nil {
			origin = *f.origin
		}
		return map[string]any{"origin": origin, "forwards": views}, nil
	case "forwardSet":
		fwd, err := f.set(req)
		if err != nil {
			return nil, err
		}
		return map[string]any{"forward": f.view(&fwd)}, nil
	default:
		removed, err := f.remove(req)
		if err != nil {
			return nil, err
		}
		return map[string]any{"removed": removed}, nil
	}
}

func (f *Forwards) set(req map[string]any) (Forward, *ForwardError) {
	port, ok := parsePort(req["port"])
	if !ok {
		return Forward{}, &ForwardError{Code: "EINVAL", Message: "port must be a number from 1 to 65535"}
	}
	var (
		hasName bool
		nameVal *string
	)
	if rawName, exists := req["name"]; exists && rawName != nil {
		validated, err := validateForwardName(rawName)
		if err != nil {
			return Forward{}, err
		}
		hasName = true
		nameVal = validated
	}
	var (
		hasPublic bool
		publicVal bool
	)
	if rawPub, exists := req["public"]; exists && rawPub != nil {
		b, ok := rawPub.(bool)
		if !ok {
			return Forward{}, &ForwardError{Code: "EINVAL", Message: "public must be a boolean"}
		}
		hasPublic = true
		publicVal = b
	}
	var tag any
	if rawTag, exists := req["tag"]; exists && rawTag != nil {
		tag = rawTag
	}

	f.mu.Lock()
	list := slices.Clone(f.list)
	existing := -1
	rawID, hasID := req["id"].(string)
	if hasID {
		for i := range list {
			if list[i].ID == rawID {
				existing = i
				break
			}
		}
		if existing < 0 {
			f.mu.Unlock()
			return Forward{}, &ForwardError{Code: "ENOENT", Message: "no forward " + rawID}
		}
	} else {
		for i := range list {
			if list[i].Port == port && reflect.DeepEqual(list[i].Tag, tag) {
				existing = i
				break
			}
		}
	}

	var fwd Forward
	if existing >= 0 {
		entry := &list[existing]
		entry.Port = port
		if hasName {
			entry.Name = nameVal
		}
		if hasPublic {
			entry.Public = publicVal
		}
		if hasID && tag != nil {
			entry.Tag = tag
		}
		fwd = *entry
	} else {
		if len(list) >= maxForwards {
			f.mu.Unlock()
			return Forward{}, &ForwardError{Code: "EINVAL", Message: fmt.Sprintf("at most %d forwards", maxForwards)}
		}
		fwd = Forward{
			ID:     newForwardID(list),
			Port:   port,
			Name:   nameVal,
			Public: hasPublic && publicVal,
			Tag:    tag,
		}
		list = append(list, fwd)
	}

	if err := f.saveLocked(list); err != nil {
		f.mu.Unlock()
		return Forward{}, err
	}

	moved := existing >= 0 && (f.list[existing].Port != fwd.Port || f.list[existing].Public != fwd.Public)
	var ends []func()
	if moved {
		ends = f.visitors.Take(fwd.ID)
	}
	f.list = list
	f.mu.Unlock()
	for _, end := range ends {
		end()
	}
	return fwd, nil
}

func (f *Forwards) remove(req map[string]any) (int, *ForwardError) {
	f.mu.Lock()
	id, hasID := req["id"].(string)
	rawTag, hasTag := req["tag"]
	if !hasID && (!hasTag || rawTag == nil) {
		f.mu.Unlock()
		return 0, &ForwardError{Code: "EINVAL", Message: "forwardRemove needs id or tag"}
	}
	var removed, kept []Forward
	for _, fwd := range f.list {
		match := false
		if hasID {
			match = fwd.ID == id
		} else {
			match = fwd.Tag != nil && reflect.DeepEqual(fwd.Tag, rawTag)
		}
		if match {
			removed = append(removed, fwd)
		} else {
			kept = append(kept, fwd)
		}
	}
	if len(removed) == 0 {
		f.mu.Unlock()
		return 0, nil
	}
	if err := f.saveLocked(kept); err != nil {
		f.mu.Unlock()
		return 0, err
	}
	f.list = kept
	var ends []func()
	for _, fwd := range removed {
		ends = append(ends, f.visitors.Take(fwd.ID)...)
	}
	f.mu.Unlock()
	for _, end := range ends {
		end()
	}
	return len(removed), nil
}

func (f *Forwards) saveLocked(list []Forward) *ForwardError {
	entries := make([]map[string]any, len(list))
	for i := range list {
		entries[i] = storedForward(&list[i])
	}
	//portlint:allow mapkeyorder relay/local JSON object key order is not observable
	data, err := json.MarshalIndent(map[string]any{"forwards": entries}, "", "  ") //portlint:allow jsonescape local forwards.json persistence
	if err != nil {
		return &ForwardError{Code: "EIO", Message: err.Error()}
	}
	data = append(data, '\n')
	if err := WriteAtomic(f.path, data, false); err != nil {
		return &ForwardError{Code: "EIO", Message: err.Error(), Path: f.path}
	}
	return nil
}

func (f *Forwards) view(fwd *Forward) map[string]any {
	v := storedForward(fwd)
	v["public"] = fwd.Public
	if f.origin != nil {
		if url, ok := ForwardOrigin(*f.origin, fwd.ID, "fwd"); ok {
			v["url"] = url
		}
		if fwd.Public {
			if url, ok := ForwardOrigin(*f.origin, fwd.ID, "pub"); ok {
				v["publicUrl"] = url
			}
		}
	}
	return v
}

// ForwardOrigin derives a forward's origin beside the machine's origin:
// `https://<prefix>--<label>--<id>.<domain>`.
func ForwardOrigin(origin, id, prefix string) (string, bool) {
	scheme, rest, ok := strings.Cut(origin, "://")
	if !ok {
		return "", false
	}
	label, domain, ok := strings.Cut(rest, ".")
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%s://%s--%s--%s.%s", scheme, prefix, label, id, domain), true
}

func storedForward(fwd *Forward) map[string]any {
	m := map[string]any{"id": fwd.ID, "port": int(fwd.Port)}
	if fwd.Name != nil {
		m["name"] = *fwd.Name
	}
	if fwd.Public {
		m["public"] = true
	}
	if fwd.Tag != nil {
		m["tag"] = fwd.Tag
	}
	return m
}

func parseForwards(data []byte) ([]Forward, error) {
	var doc struct {
		Forwards []json.RawMessage `json:"forwards"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc.Forwards == nil {
		return nil, errors.New("forwards.json lacks forwards")
	}
	list := make([]Forward, 0, len(doc.Forwards))
	for _, rawItem := range doc.Forwards {
		var entry struct {
			ID     *string         `json:"id"`
			Port   json.RawMessage `json:"port"`
			Name   *string         `json:"name"`
			Public *bool           `json:"public"`
			Tag    json.RawMessage `json:"tag"`
		}
		if err := json.Unmarshal(rawItem, &entry); err != nil {
			return nil, errors.New("invalid forward entry")
		}
		if entry.ID == nil || !validForwardID(*entry.ID) {
			return nil, errors.New("invalid forward id")
		}
		var portNum float64
		if len(entry.Port) == 0 || json.Unmarshal(entry.Port, &portNum) != nil {
			return nil, errors.New("invalid forward port")
		}
		port, ok := parsePort(portNum)
		if !ok {
			return nil, errors.New("invalid forward port")
		}
		fwd := Forward{ID: *entry.ID, Port: port}
		if entry.Name != nil {
			name := *entry.Name
			fwd.Name = &name
		}
		if entry.Public != nil {
			fwd.Public = *entry.Public
		}
		if len(entry.Tag) > 0 && string(entry.Tag) != "null" {
			var s string
			if entry.Tag[0] == '"' && json.Unmarshal(entry.Tag, &s) == nil {
				fwd.Tag = s
			} else {
				fwd.Tag = entry.Tag
			}
		}
		list = append(list, fwd)
	}
	return list, nil
}

func parsePort(v any) (uint16, bool) {
	switch n := v.(type) {
	case float64:
		if n >= 1 && n <= 65535 && float64(uint16(n)) == n { //portlint:allow numbers TCP port range 1..65535 integer check
			return uint16(n), true //portlint:allow numbers TCP port range 1..65535 verified on preceding line
		}
	case int:
		if n >= 1 && n <= 65535 {
			return uint16(n), true
		}
	case int64:
		if n >= 1 && n <= 65535 {
			return uint16(n), true
		}
	case uint64:
		if n >= 1 && n <= 65535 {
			return uint16(n), true
		}
	}
	return 0, false
}

func validateForwardName(v any) (*string, *ForwardError) {
	invalid := &ForwardError{Code: "EINVAL", Message: fmt.Sprintf("names have at most %d characters", maxName)}
	s, ok := v.(string)
	if !ok {
		return nil, invalid
	}
	if utf8.RuneCountInString(s) > maxName {
		return nil, invalid
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return nil, invalid
		}
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil, nil
	}
	return &trimmed, nil
}

func validForwardID(id string) bool {
	if len(id) < 1 || len(id) > 24 { //portlint:allow utf16units forward id is validated ASCII [a-z0-9-]
		return false
	}
	for i := range len(id) {
		if strings.IndexByte(idAlphabet, id[i]) < 0 {
			return false
		}
	}
	return true
}

func newForwardID(list []Forward) string {
	var buf [idLength]byte
	for {
		_, _ = rand.Read(buf[:])
		var sb strings.Builder
		sb.Grow(idLength)
		for _, b := range buf {
			sb.WriteByte(idAlphabet[int(b)%len(idAlphabet)])
		}
		id := sb.String()
		if !slices.ContainsFunc(list, func(f Forward) bool { return f.ID == id }) {
			return id
		}
	}
}

package host

// Ports packages/chord/src/host/member-reads.ts (ERNDL-1242, decision 138):
// - the list rule: a plain state member may not reach a list or a followed member of a reference;
// - followedReads: which readers are reached by followed members;
// - getsFollowed: whether any declared reference points to a contract with followed members.

import (
	"fmt"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/state"
)

type readNodeKind uint8

const (
	readNodeReads readNodeKind = iota
	readNodeFollowed
)

type readNode struct {
	kind    readNodeKind
	what    string
	sources []any
}

type memberEntry struct {
	name   string
	source any
}

// checkListRule refuses an implementation in which a plain state member reaches a list or a reference's followed member.
func checkListRule(members []memberEntry, followed map[string]bool, nodeOf func(node any) *readNode) error {
	visited := map[any]struct{}{}
	var pending []any
	for _, entry := range members {
		if followed[entry.name] {
			continue
		}
		if reached := walkReadGraph(entry.source, nodeOf, visited, &pending); reached != "" {
			const rule = "a plain member may not read a list or a followed member (mark it listOf or whileFollowed)"
			return fmt.Errorf("state member %q reaches %s: %s", entry.name, reached, rule)
		}
	}
	return nil
}

// getsFollowed reports whether any declared reference is to a contract whose current version has followed members.
func getsFollowed(references []declaredReference) bool {
	for _, ref := range references {
		if cur, err := contracts.CurrentVersion(ref.contract); err == nil && len(cur.Followed) > 0 {
			return true
		}
	}
	return false
}

func listReadNode(name string, sources []any) *readNode {
	return &readNode{kind: readNodeFollowed, what: fmt.Sprintf("list %q", name), sources: sources}
}

func followedMemberReadNode(member, label string) *readNode {
	return &readNode{kind: readNodeFollowed, what: fmt.Sprintf("followed member %q of %s", member, label)}
}

// followedReads returns the set of nodes reached by followed state members.
func followedReads(members []memberEntry, followed map[string]bool, nodeOf func(node any) *readNode) map[any]struct{} {
	reached := map[any]struct{}{}
	var pending []any
	for _, entry := range members {
		if followed[entry.name] {
			walkReadGraph(entry.source, nodeOf, reached, &pending)
		}
	}
	return reached
}

func walkReadGraph(source any, nodeOf func(node any) *readNode, visited map[any]struct{}, pending *[]any) string {
	var reached string
	if source == nil {
		return ""
	}
	*pending = append(*pending, source)
	for len(*pending) > 0 {
		n := len(*pending) - 1
		next := (*pending)[n]
		*pending = (*pending)[:n]
		if next == nil {
			continue
		}
		if _, seen := visited[next]; seen {
			continue
		}
		visited[next] = struct{}{}
		node := nodeOf(next)
		if node == nil {
			continue
		}
		if node.kind == readNodeFollowed && reached == "" {
			reached = node.what
		}
		for _, read := range node.sources {
			if read != nil {
				*pending = append(*pending, read)
			}
		}
	}
	return reached
}

// attemptReadNodes maps an attempt's runtime nodes (derives, reference sources, readers, lists) for checkListRule and followedReads.
func attemptReadNodes(readers []*reader) func(node any) *readNode {
	argsOf := make(map[any]any, len(readers))
	for _, r := range readers {
		if src := r.argumentsSource(); src != nil {
			argsOf[r.sourceKey()] = src
		}
	}
	return func(node any) *readNode {
		node = unwrapMember(node)
		if d, ok := node.(*state.Derive); ok {
			inputs := d.Sources()
			sources := make([]any, len(inputs))
			for i, in := range inputs {
				sources[i] = in
			}
			return &readNode{kind: readNodeReads, sources: sources}
		}
		if rs, ok := node.(*referenceSource); ok {
			if fm := rs.followedMember(); fm != nil {
				return followedMemberReadNode(fm.member, fm.reference.label())
			}
			return nil
		}
		var sources []any
		if argSrc, ok := argsOf[node]; ok {
			sources = []any{argSrc}
		}
		if l, ok := node.(*list); ok {
			return listReadNode(l.name, sources)
		}
		if l, ok := node.(*orderedList); ok {
			return listReadNode(l.name, sources)
		}
		if len(sources) > 0 {
			return &readNode{kind: readNodeReads, sources: sources}
		}
		return nil
	}
}

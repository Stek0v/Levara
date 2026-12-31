// Package archivechunk implements the native WAL lifecycle of split archive records.
package archivechunk

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

const Prefix = "_levara_archive_part_v1_"

// ID retains the original ID for the first part, which is the writable anchor.
func ID(parent string, part int) string {
	if part == 0 {
		return parent
	}
	return fmt.Sprintf("%s%x_%d", Prefix, sha256.Sum256([]byte(parent)), part)
}

type link struct {
	Parent string `json:"parent_id"`
	Field  string `json:"field"`
	Part   int    `json:"part"`
	Parts  int    `json:"parts"`
	Start  int    `json:"start_byte"`
	End    int    `json:"end_byte"`
}
type member struct {
	link
	scope, text [sha256.Size]byte
	version     string
}

func (m member) sameSource(other member) bool {
	return m.link == other.link && m.scope == other.scope && m.text == other.text
}

func decode(id string, data []byte) (member, bool) {
	// The migrator writes this literal key. Also accept equivalent escaped keys.
	if !bytes.Contains(data, []byte(`"archive_chunk"`)) && !bytes.Contains(data, []byte(`\u`)) {
		return member{}, false
	}
	var envelope struct {
		Link link `json:"archive_chunk"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return member{}, false
	}
	l := envelope.Link
	if l.Parts < 2 || l.Part < 0 || l.Part >= l.Parts || l.Start < 0 || l.End <= l.Start || (l.Part == 0) != (l.Start == 0) || l.Parent == "" || strings.HasPrefix(l.Parent, Prefix) || id != ID(l.Parent, l.Part) {
		return member{}, false
	}
	switch l.Field {
	case "text", "description", "name", "content":
	default:
		return member{}, false
	}
	// Include all metadata outside the text, locator and replaceable vector
	// contract. This binds tenant, document, ACL, generation and unknown fields
	// without guessing their types or rounding 64-bit JSON numbers.
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var fields map[string]any
	if d.Decode(&fields) != nil {
		return member{}, false
	}
	text, ok := fields[l.Field].(string)
	if !ok || len(text) != l.End-l.Start {
		return member{}, false
	}
	delete(fields, l.Field)
	delete(fields, "archive_chunk")
	delete(fields, "embedding_contract")
	version, _ := fields["embedding_version"].(string)
	delete(fields, "embedding_version")
	scope, err := json.Marshal(fields)
	if err != nil {
		return member{}, false
	}
	return member{l, sha256.Sum256(scope), sha256.Sum256([]byte(text)), version}, true
}

// Index tracks only existing members of split records. Call Apply in WAL order
// under the same lock as the active ID map. A zero value is ready to use.
type Index struct {
	members map[string]member
	tails   map[string]map[string]struct{}
}

// IsAnchor reports whether this ID is a current split-record head.
func (x *Index) IsAnchor(id string) bool {
	m, ok := x.members[id]
	return ok && m.Part == 0
}

// AdmitLive checks a proposed tail against the current head while the native
// write lock is held. An old locator has no whole-source revision hash. Only
// a head submitted in this batch may authorize a previously absent child ID.
func (x *Index) AdmitLive(id string, data []byte, batchHeads map[string]struct{}) error {
	if !strings.HasPrefix(id, Prefix) {
		return nil
	}
	next, ok := decode(id, data)
	if !ok {
		// Unrelated raw IDs can share the prefix. A tracked child or an explicit
		// archive locator in the reserved namespace must remain valid.
		_, tracked := x.members[id]
		var envelope struct {
			Link json.RawMessage `json:"archive_chunk"`
		}
		if tracked || json.Unmarshal(data, &envelope) == nil && len(envelope.Link) != 0 {
			return fmt.Errorf("invalid archive part %q", id)
		}
		return nil
	}
	head, ok := x.members[next.Parent]
	if !ok || head.Part != 0 || head.Field != next.Field || head.Parts != next.Parts ||
		head.scope != next.scope || head.version != next.version || next.Start < head.End ||
		next.Part == 1 && next.Start != head.End {
		return fmt.Errorf("archive part %q does not match its current anchor", id)
	}
	if current, exists := x.members[id]; exists {
		if !current.sameSource(next) {
			return fmt.Errorf("archive part %q differs from its stored source", id)
		}
		return nil
	}
	if _, supplied := batchHeads[next.Parent]; !supplied {
		return fmt.Errorf("new archive part %q requires its anchor in the same batch", id)
	}
	if previous, ok := x.members[ID(next.Parent, next.Part-1)]; ok && previous.End != next.Start {
		return fmt.Errorf("archive part %q has a noncontiguous start", id)
	}
	if next.Part+1 < next.Parts {
		if sibling, ok := x.members[ID(next.Parent, next.Part+1)]; ok && sibling.Start != next.End {
			return fmt.Errorf("archive part %q has a noncontiguous end", id)
		}
	}
	return nil
}

// Apply processes an upsert (data) or deletion (nil) and emits any additional
// existing child IDs retired by this frame. Supplied metadata never controls
// the number of IDs probed. Re-embedding an unchanged anchor preserves tails.
func (x *Index) Apply(id string, data []byte, retire func(string)) {
	next, ok := decode(id, data)
	if prev, exists := x.members[id]; exists {
		if ok && prev.sameSource(next) {
			x.members[id] = next
			return
		}
		if prev.Part == 0 {
			for sibling := range x.tails[id] {
				child := x.members[sibling]
				if child.Field != prev.Field || child.Parts != prev.Parts || child.scope != prev.scope || child.Start < prev.End || child.Part == 1 && child.Start != prev.End {
					continue
				}
				retire(sibling)
				x.forget(sibling, child)
			}
		}
		x.forget(id, prev)
	}
	if !ok {
		return
	}
	if x.members == nil {
		x.members = make(map[string]member)
		x.tails = make(map[string]map[string]struct{})
	}
	x.members[id] = next
	if next.Part > 0 {
		ids := x.tails[next.Parent]
		if ids == nil {
			ids = make(map[string]struct{})
			x.tails[next.Parent] = ids
		}
		ids[id] = struct{}{}
	}
}
func (x *Index) forget(id string, m member) {
	delete(x.members, id)
	if m.Part > 0 {
		ids := x.tails[m.Parent]
		delete(ids, id)
		if len(ids) == 0 {
			delete(x.tails, m.Parent)
		}
	}
}

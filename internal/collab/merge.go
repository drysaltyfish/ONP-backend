package collab

import (
	"strings"
)

// Three-way paragraph merge (spec.md §8, ADR-0002). A "paragraph" is one line
// of the text field: the client change wins where only the client changed a
// paragraph, the server change stays where only the server changed it, and a
// paragraph both sides rewrote keeps the server value and is reported as a
// conflict. The merge is a pure function so it is unit-testable without a
// database.
//
// This is deliberately not a character-level CRDT: M2 replaces the body of
// merge3 without touching the protocol or the data model.
const lcsBudgetCells = 2_000_000

// hunk replaces base[start:end] with lines.
type hunk struct {
	start int
	end   int
	lines []string
}

// merge3 merges the client edit (base-to-client) with the server edit
// (base-to-server) and returns the result plus the paragraphs that conflicted.
// Newlines are normalized to "\n" so a CRLF client and an LF server compare
// equal instead of reporting every line as changed.
func merge3(baseText, serverText, clientText string) (string, []MergeConflict) {
	baseText = normalizeNewlines(baseText)
	serverText = normalizeNewlines(serverText)
	clientText = normalizeNewlines(clientText)
	switch {
	case baseText == serverText:
		// Only the client changed: no merge needed.
		return clientText, nil
	case baseText == clientText || serverText == clientText:
		// Only the server changed, or both sides agree.
		return serverText, nil
	}
	base := strings.Split(baseText, "\n")
	server := strings.Split(serverText, "\n")
	client := strings.Split(clientText, "\n")

	clientHunks := diffHunks(base, client)
	serverHunks := diffHunks(base, server)
	return applyMerge(base, clientHunks, serverHunks)
}

// applyMerge applies two hunk lists to one base. Overlapping hunks are
// conflicts and keep the server lines.
func applyMerge(base []string, clientHunks, serverHunks []hunk) (string, []MergeConflict) {
	out := make([]string, 0, len(base)+4)
	conflicts := make([]MergeConflict, 0, 2)
	bi, ci, si := 0, 0, 0

	flushTo := func(index int) {
		if index > bi {
			out = append(out, base[bi:index]...)
			bi = index
		}
	}

	for ci < len(clientHunks) && si < len(serverHunks) {
		c, srv := clientHunks[ci], serverHunks[si]
		if !hunksOverlap(c, srv) {
			if hunkBefore(c, srv) {
				flushTo(c.start)
				out = append(out, c.lines...)
				bi = c.end
				ci++
			} else {
				flushTo(srv.start)
				out = append(out, srv.lines...)
				bi = srv.end
				si++
			}
			continue
		}
		// Conflict: both triggering hunks belong to the region, then every
		// further hunk of either side that still touches it. The server text is
		// what survives.
		start, end := c.start, c.end
		if srv.start < start {
			start = srv.start
		}
		if srv.end > end {
			end = srv.end
		}
		clientLines := append([]string(nil), c.lines...)
		serverLines := append([]string(nil), srv.lines...)
		ci++
		si++
		for ci < len(clientHunks) && regionOverlap(clientHunks[ci], start, end) {
			h := clientHunks[ci]
			if h.start < start {
				start = h.start
			}
			if h.end > end {
				end = h.end
			}
			clientLines = append(clientLines, h.lines...)
			ci++
		}
		for si < len(serverHunks) && regionOverlap(serverHunks[si], start, end) {
			h := serverHunks[si]
			if h.start < start {
				start = h.start
			}
			if h.end > end {
				end = h.end
			}
			serverLines = append(serverLines, h.lines...)
			si++
		}
		flushTo(start)
		out = append(out, serverLines...)
		bi = end
		conflicts = append(conflicts, MergeConflict{
			Paragraph: start,
			Base:      strings.Join(base[start:end], "\n"),
			Client:    strings.Join(clientLines, "\n"),
			Server:    strings.Join(serverLines, "\n"),
		})
	}
	for ; ci < len(clientHunks); ci++ {
		flushTo(clientHunks[ci].start)
		out = append(out, clientHunks[ci].lines...)
		bi = clientHunks[ci].end
	}
	for ; si < len(serverHunks); si++ {
		flushTo(serverHunks[si].start)
		out = append(out, serverHunks[si].lines...)
		bi = serverHunks[si].end
	}
	if bi < len(base) {
		out = append(out, base[bi:]...)
	}
	return strings.Join(out, "\n"), conflicts
}

// hunksOverlap reports whether two edit ranges rewrite overlapping base lines.
// Zero-width insertions conflict only when they insert at the same point.
func hunksOverlap(a, b hunk) bool {
	switch {
	case a.start == a.end && b.start == b.end:
		return a.start == b.start
	case a.start == a.end:
		return a.start > b.start && a.start < b.end
	case b.start == b.end:
		return b.start > a.start && b.start < a.end
	default:
		return a.start < b.end && b.start < a.end
	}
}

// regionOverlap reports whether a hunk touches the already open conflict
// region. Adjacent ranges (one ends where the next starts) do not touch, but a
// zero-width region is one insertion point and absorbs the insertions there.
func regionOverlap(h hunk, start, end int) bool {
	if start == end {
		return h.start == start && h.end == start
	}
	if h.start == h.end {
		return h.start > start && h.start < end
	}
	return h.start < end && h.end > start
}

// hunkBefore orders two non-overlapping hunks.
func hunkBefore(a, b hunk) bool {
	if a.start != b.start {
		return a.start < b.start
	}
	return a.end < b.end
}

// diffHunks returns the edits turning base into other, as replacement ranges
// of base lines.
func diffHunks(base, other []string) []hunk {
	prefix := 0
	for prefix < len(base) && prefix < len(other) && base[prefix] == other[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(base)-prefix && suffix < len(other)-prefix &&
		base[len(base)-1-suffix] == other[len(other)-1-suffix] {
		suffix++
	}
	if prefix == len(base) && prefix == len(other) {
		return nil
	}
	left := base[prefix : len(base)-suffix]
	right := other[prefix : len(other)-suffix]
	if len(left) == 0 && len(right) == 0 {
		return nil
	}
	if int64(len(left)+1)*int64(len(right)+1) > lcsBudgetCells {
		// Too large for the quadratic table: treat the differing middle as one
		// replacement instead of reporting a wrong fine-grained edit.
		return []hunk{{start: prefix, end: len(base) - suffix, lines: append([]string(nil), right...)}}
	}
	edits := lcsEdits(left, right)
	hunks := make([]hunk, 0, len(edits))
	bi, ei := 0, 0
	for ei < len(edits) {
		if edits[ei].equal {
			bi++
			ei++
			continue
		}
		start := bi
		var lines []string
		for ei < len(edits) && !edits[ei].equal {
			switch edits[ei].kind {
			case editDelete:
				bi++
			case editInsert:
				lines = append(lines, edits[ei].line)
			}
			ei++
		}
		hunks = append(hunks, hunk{start: prefix + start, end: prefix + bi, lines: lines})
	}
	return hunks
}

type editKind uint8

const (
	editEqual editKind = iota
	editDelete
	editInsert
)

type edit struct {
	kind  editKind
	equal bool
	line  string
}

// lcsEdits computes one shortest edit script between two line slices with a
// classic LCS table. The caller bounds the table size.
func lcsEdits(a, b []string) []edit {
	rows, cols := len(a)+1, len(b)+1
	table := make([]int32, rows*cols)
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				table[i*cols+j] = table[(i+1)*cols+j+1] + 1
				continue
			}
			down := table[(i+1)*cols+j]
			right := table[i*cols+j+1]
			if down >= right {
				table[i*cols+j] = down
			} else {
				table[i*cols+j] = right
			}
		}
	}
	edits := make([]edit, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			edits = append(edits, edit{kind: editEqual, equal: true, line: a[i]})
			i++
			j++
		case table[(i+1)*cols+j] >= table[i*cols+j+1]:
			edits = append(edits, edit{kind: editDelete, line: a[i]})
			i++
		default:
			edits = append(edits, edit{kind: editInsert, line: b[j]})
			j++
		}
	}
	for ; i < len(a); i++ {
		edits = append(edits, edit{kind: editDelete, line: a[i]})
	}
	for ; j < len(b); j++ {
		edits = append(edits, edit{kind: editInsert, line: b[j]})
	}
	return edits
}

// normalizeNewlines folds CRLF and lone CR into "\n" so a client on a platform
// that sends CRLF does not rewrite every paragraph.
func normalizeNewlines(text string) string {
	if !strings.ContainsRune(text, '\r') {
		return text
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

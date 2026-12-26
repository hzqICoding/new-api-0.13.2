package sensitive

import "strings"

const replacementText = "**###**"

type replacement struct {
	first   bool
	seen    [rawStrict + 1]bool
	tiers   []string
	written int
	output  strings.Builder
}

// Replace masks only violations. The returned labels are the distinct
// tiers encountered, never the underlying matches or surrounding text.
func (m *Matcher) Replace(text string, returnImmediately bool) (bool, []string, string) {
	r := replacement{first: returnImmediately}
	if !m.scan(text, &r).Blocked {
		return false, nil, text
	}
	r.output.WriteString(text[r.written:])
	return true, r.tiers, r.output.String()
}

// Different decision latencies can produce out-of-order violations. Store
// only the longest span per start, then flush in original byte order once
// no future decision can extend that slot.
func (r *replacement) mark(w *window, start, end int, t tier) {
	if !r.seen[t] {
		r.seen[t] = true
		r.tiers = append(r.tiers, t.name())
	}
	p := w.at(start)
	p.maskLen = max(p.maskLen, uint8(end-start))
	if r.first {
		r.flush(w, start)
	}
}

func (r *replacement) flush(w *window, start int) {
	size := int(w.at(start).maskLen)
	if size == 0 {
		return
	}
	a, b := w.bytePos(start), w.bytePos(start+size)
	if a >= r.written {
		r.output.WriteString(w.text[r.written:a])
		r.output.WriteString(replacementText)
	}
	r.written = max(r.written, b)
}

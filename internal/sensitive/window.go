package sensitive

import "unicode/utf8"

// For a contextual decision we need at most 120 left + 128 pattern +
// 128 delayed characters, plus one neighbor for boundary checks.
const windowSize = 512

type slot struct {
	offset       int // original byte start; next slot (or cursor) gives byte end
	r            rune
	out          int32 // first output in the terminal chain
	cues         cues
	exceptionLen uint8
	maskLen      uint8
}

type window struct {
	ring         [windowSize]slot
	text         string
	pos          int // exclusive rune cursor
	offset       int // exclusive byte cursor
	lastConflict int // last exclusive conflict cue endpoint, zero if absent
}

func (w *window) at(i int) *slot { return &w.ring[i&(windowSize-1)] }

func (w *window) char(i int) rune {
	if i < 0 {
		return 0
	}
	if i == w.pos {
		// An English cue ending exactly at the look-ahead limit still
		// needs a real right word boundary. Never invent a window edge.
		if w.offset == len(w.text) {
			return 0
		}
		r, _ := utf8.DecodeRuneInString(w.text[w.offset:])
		return normalize(r)
	}
	return w.at(i).r
}

func (w *window) bytePos(i int) int {
	if i == w.pos {
		return w.offset
	}
	return w.at(i).offset
}

type boundary uint8

const (
	ignore boundary = iota
	pending
	valid
)

func (w *window) boundary(start, end int) boundary {
	if alphaNum(w.char(start)) && identifier(w.char(start-1)) {
		return ignore
	}
	if !alphaNum(w.char(end - 1)) {
		return valid
	}
	if w.pos == end && w.offset < len(w.text) {
		return pending
	}
	if identifier(w.char(end)) {
		return ignore
	}
	// A shorter hex word inside a UUID always fails one of the two
	// identifier checks. Only a full four-character group can remain.
	if end-start != 4 || w.char(start-1) != '-' || w.char(end) != '-' {
		return valid
	}
	for _, delta := range [...]int{9, 14, 19} {
		base := start - delta
		if base < 0 {
			continue
		}
		i := 0
		for ; i < 36 && base+i < w.pos; i++ {
			dash := i == 8 || i == 13 || i == 18 || i == 23
			r := w.char(base + i)
			if dash && r != '-' || !dash && !hexDigit(r) {
				break
			}
		}
		if i == 36 {
			return ignore
		}
		if base+i == w.pos && w.offset < len(w.text) {
			return pending
		}
	}
	return valid
}

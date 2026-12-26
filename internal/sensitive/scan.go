package sensitive

import (
	"math/bits"
	"unicode/utf8"
)

// Scan treats text as a single isolated prompt segment. No state survives
// across calls, even if different segments share the same Matcher.
func (m *Matcher) Scan(text string) Result {
	return m.scan(text, nil)
}

type scanner struct {
	window
	result        Result
	replacement   *replacement
	strictPending uint32 // bit n: strict endpoint n characters behind cursor
}

func (s *scanner) block(t tier, reason string, start, end int) bool {
	s.result.Blocked = true
	s.result.BlockedHits++
	s.result.Tier = t.name()
	s.result.Reason = reason
	if s.replacement == nil {
		return true
	}
	s.replacement.mark(&s.window, start, end, t)
	return s.replacement.first
}

func (m *Matcher) scan(text string, replace *replacement) Result {
	if m.count == 0 || text == "" {
		return Result{}
	}
	s := scanner{window: window{text: text}, replacement: replace}
	var state int32
	for s.offset < len(text) {
		r, size := utf8.DecodeRuneInString(text[s.offset:])
		r = normalize(r)
		state = m.advance(state, r)
		n := &m.nodes[state]
		p := s.at(s.pos)
		*p = slot{r: r, offset: s.offset, cues: n.cues, out: state}
		s.pos++
		s.offset += size
		if n.cues[conflictCue] != 0 {
			s.lastConflict = s.pos
		}

		if n.tier == none {
			p.out = n.suffix
		}
		s.strictPending <<= 1
		for id := p.out; id != 0; {
			hit := &m.nodes[id]
			switch hit.tier {
			case rawStrict:
				if s.block(rawStrict, "strict_hit", s.pos-int(hit.length), s.pos) {
					return s.result
				}
			case strict:
				s.strictPending |= 1
			case exception:
				p.exceptionLen = max(p.exceptionLen, hit.length)
			}
			id = hit.suffix
		}
		if s.strictPending != 0 && s.checkStrict(m) {
			return s.result
		}
		end := s.pos - m.lookAhead
		if end > 0 {
			if s.at(end-1).out != 0 && s.checkContext(m, end) {
				return s.result
			}
			if replace != nil && end >= MaxRuleRunes {
				replace.flush(&s.window, end-MaxRuleRunes)
			}
		}
	}
	// At EOF all strict candidates have their complete available suffix.
	// Replay the last bounded set of contextual endpoints in sequence.
	for end := max(1, s.pos-m.lookAhead+1); end <= s.pos; end++ {
		if s.checkContext(m, end) {
			return s.result
		}
	}
	if replace != nil {
		for i := max(0, s.pos-m.lookAhead-MaxRuleRunes+1); i < s.pos; i++ {
			replace.flush(&s.window, i)
		}
	}
	return s.result
}

func (s *scanner) checkStrict(m *Matcher) bool {
	for mask := s.strictPending; mask != 0; mask &= mask - 1 {
		age := bits.TrailingZeros32(mask)
		end := s.pos - age
		bit := uint32(1) << age
		s.strictPending &^= bit
		for id := s.at(end - 1).out; id != 0; {
			n := &m.nodes[id]
			id = n.suffix
			// After the first neighbor only a four-digit UUID candidate
			// can still await a decision (at most 23 more characters).
			if n.tier != strict || age > 1 && n.length != 4 {
				continue
			}
			start := end - int(n.length)
			switch s.boundary(start, end) {
			case pending:
				s.strictPending |= bit
			case valid:
				if s.block(strict, "strict_hit", start, end) {
					return true
				}
			}
		}
	}
	return false
}

func (s *scanner) checkContext(m *Matcher, end int) bool {
	for id := s.at(end - 1).out; id != 0; {
		n := &m.nodes[id]
		id = n.suffix
		if n.tier != contextual {
			continue
		}
		start := end - int(n.length)
		if s.boundary(start, end) != valid {
			continue
		}
		block, reason := s.decision(start, end, m.maxException)
		if block {
			if s.block(contextual, reason, start, end) {
				return true
			}
		} else {
			s.result.ExemptHits++
			if !s.result.Blocked {
				s.result.Tier = contextual.name()
				s.result.Reason = reason
			}
		}
	}
	return false
}

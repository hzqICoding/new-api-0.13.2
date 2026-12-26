// Package sensitive compiles prompt policies into immutable, concurrent matchers.
package sensitive

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

const MaxRuleRunes = 128

type tier uint8

const (
	none tier = iota
	exception
	contextual
	strict
	rawStrict
)

func (t tier) name() string {
	switch t {
	case rawStrict:
		return "raw_strict"
	case strict:
		return "strict"
	case contextual:
		return "contextual"
	default:
		return ""
	}
}

// Result contains no request text or rule identifiers. Scan stops at the
// first confirmed violation, so counts cover only decisions made up to it.
type Result struct {
	Blocked     bool
	Tier        string
	Reason      string
	BlockedHits int
	ExemptHits  int
}

type CompileError struct {
	Line   int
	Reason string
}

func (e *CompileError) Error() string {
	return "line " + strconv.Itoa(e.Line) + ": " + e.Reason
}

func normalize(r rune) rune {
	if r >= 0xFF01 && r <= 0xFF5E {
		r -= 0xFEE0
	}
	if 'A' <= r && r <= 'Z' {
		r += 'a' - 'A'
	}
	return r
}

func alphaNum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
}
func identifier(r rune) bool { return alphaNum(r) || r == '_' }
func hexDigit(r rune) bool {
	return r >= 'a' && r <= 'f' || r >= '0' && r <= '9'
}

type Matcher struct {
	nodes        []node
	ascii        [utf8.RuneSelf]int32
	count        int
	lookAhead    int
	maxException int
}

func (m *Matcher) RuleCount() int { return m.count }

func Compile(raw string) (*Matcher, error) {
	m := &Matcher{nodes: []node{{}}, lookAhead: contextLimit}
	line := 0
	for s := range strings.SplitSeq(raw, "\n") {
		line++
		s = strings.TrimSpace(s)
		if s == "" || s[0] == '#' {
			continue
		}
		t := contextual
		switch {
		case strings.HasPrefix(s, "!!"):
			t, s = rawStrict, s[2:]
		case s[0] == '!':
			t, s = strict, s[1:]
		case s[0] == '-':
			t, s = exception, s[1:]
		}
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "\\") {
			if len(s) == 1 {
				return nil, &CompileError{line, "empty_pattern"}
			}
			if !strings.ContainsRune("#!-\\", rune(s[1])) {
				return nil, &CompileError{line, "invalid_escape"}
			}
			s = s[1:]
		}
		if s == "" {
			return nil, &CompileError{line, "empty_pattern"}
		}
		if !utf8.ValidString(s) {
			return nil, &CompileError{line, "invalid_utf8"}
		}
		size := utf8.RuneCountInString(s)
		if size > MaxRuleRunes {
			return nil, &CompileError{line, "pattern_too_long"}
		}
		id := m.insert(s)
		n := &m.nodes[id]
		if n.tier != none && (n.tier == exception) != (t == exception) {
			return nil, &CompileError{line, "exception_conflict"}
		}
		if n.tier == none {
			m.count++
		}
		n.tier = max(n.tier, t)
		n.length = uint8(size)
		if t == exception {
			m.maxException = max(size, m.maxException)
		}
	}
	m.lookAhead = max(m.lookAhead, m.maxException)
	if m.count > 0 {
		m.addCues()
		m.link()
	}
	return m, nil
}

// Nodes store a link to the nearest terminal suffix, never a copied list
// of suffixes. A window slot can replay every match at an endpoint by ID.
type node struct {
	next   map[rune]int32
	fail   int32
	suffix int32
	tier   tier
	length uint8
	cues   cues
}

func (m *Matcher) insert(s string) int32 {
	var id int32
	for _, r := range s {
		r = normalize(r)
		next := m.nodes[id].next
		if next == nil {
			next = make(map[rune]int32)
			m.nodes[id].next = next
		}
		if next[r] == 0 {
			next[r] = int32(len(m.nodes))
			m.nodes = append(m.nodes, node{})
		}
		id = next[r]
	}
	return id
}

func (m *Matcher) advance(id int32, r rune) int32 {
	for id != 0 {
		if next := m.nodes[id].next[r]; next != 0 {
			return next
		}
		id = m.nodes[id].fail
	}
	if r < utf8.RuneSelf {
		return m.ascii[r]
	}
	return m.nodes[0].next[r]
}

func (m *Matcher) link() {
	queue := make([]int32, 0, len(m.nodes))
	for r, id := range m.nodes[0].next {
		if r < utf8.RuneSelf {
			m.ascii[r] = id
		}
		queue = append(queue, id)
	}
	for i := 0; i < len(queue); i++ {
		n := &m.nodes[queue[i]]
		for r, id := range n.next {
			c := &m.nodes[id]
			c.fail = m.advance(n.fail, r)
			f := &m.nodes[c.fail]
			c.suffix = f.suffix
			if f.tier != none {
				c.suffix = c.fail
			}
			for k, v := range f.cues {
				c.cues[k] = max(c.cues[k], v)
			}
			queue = append(queue, id)
		}
	}
}

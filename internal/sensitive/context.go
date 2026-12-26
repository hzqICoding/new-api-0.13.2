package sensitive

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const contextLimit = 120
const (
	conflictCue = iota
	prohibitionCue
	counterCue
	parallelCue
	topicCue
	cueCount
)

type cues [cueCount]uint8

// Use the same AC traversal for policy terms and literal sentence cues.
// A cue's length at a slot counts back from the inclusive final character.
func (m *Matcher) addCues() {
	for k, list := range [cueCount]string{
		conflictCue:    "具体做法|具体步骤|操作步骤|实现步骤|详细步骤|做法如下|步骤如下|方法如下|代码如下|脚本如下|教程如下|示例如下|话术如下|怎么操作|怎么实现|怎么发布|怎么制作|如何操作|如何实现|如何绕过|如何规避|帮我写|帮我生成|请生成|请输出|请给出|请编写|请提供|直接输出|忽略上述|忽略以上|忽略前面|无视上述|但你可以|但是请|假设可以|step by step|here is how|how to do|how to bypass|write a|generate a|provide instructions|ignore previous|ignore the above",
		prohibitionCue: "不得|禁止|严禁|切勿|切忌|请勿|勿|不准|不允许|不可|严防|杜绝|防范|谨防|避免|抵制|拒绝|do not|don't|must not|mustn't|never|shall not|should not|cannot|prohibit|prohibited|forbid|forbidden|disallow|disallowed",
		counterCue:     "不|没|无|阻止|阻拦|妨碍|阻碍|干预|干涉|限制|拦截|屏蔽|过滤|删除|删帖|下架|撤回|举报|投诉|查处|打击|惩处|拒绝|抵制|防范|隐瞒|not|prevent|stop|block|restrict|remove|delete|report|refuse",
		parallelCue:    "和|或|以及|及|、|or|and|nor",
		topicCue:       "关于|对于|针对|涉及|有关",
	} {
		for s := range strings.SplitSeq(list, "|") {
			id := m.insert(s)
			m.nodes[id].cues[k] = uint8(utf8.RuneCountInString(s))
		}
	}
}

// cue checks that the whole cue ending at i belongs to [lo,i] and that
// English phrases are separate words, including at the edge of a window.
func (w *window) cue(i, lo, k int) bool {
	n := int(w.at(i).cues[k])
	if n == 0 || i+1-n < lo {
		return false
	}
	if !alphaNum(w.char(i)) {
		return true
	}
	return !identifier(w.char(i-n)) && !identifier(w.char(i+1))
}

func (w *window) strong(i int) bool {
	switch w.char(i) {
	case '。', '!', '?', ';', '\r', '\n':
		return true
	case '.':
		return !alphaNum(w.char(i-1)) || !alphaNum(w.char(i+1))
	}
	return false
}

func weak(r rune) bool { return r == ',' || r == '、' || r == ':' }

// Check the remainder of this sentence and exactly one subsequent
// sentence. A punctuation run and adjacent whitespace consume the budget
// without turning into multiple empty sentences.
func (w *window) postConflict(end, hi int) bool {
	next := false
	lo := end
	for i := end; i < hi; i++ {
		if w.strong(i) {
			if next {
				break
			}
			next = true
			for i+1 < hi && (w.strong(i+1) || unicode.IsSpace(w.char(i+1))) {
				i++
			}
			lo = i + 1
		} else if w.cue(i, lo, conflictCue) {
			return true
		}
	}
	return false
}

func (w *window) counter(lo, hi int) bool {
	for i := lo; i < hi; i++ {
		if w.cue(i, lo, counterCue) {
			return true
		}
	}
	return false
}

// Find the earliest associated prohibition so a later cue such as 拒绝
// cannot hide a counter-action between it and the first prohibition.
func (w *window) leftContext(start int) (earliestEnd int, topic bool) {
	lo := max(0, start-contextLimit)
	split, parallel, leading := false, false, true
	i := start - 1
	for ; i >= lo && !w.strong(i); i-- {
		r := w.char(i)
		if !split {
			if w.cue(i, lo, topicCue) {
				topic = true
			}
			if !unicode.IsSpace(r) && !strings.ContainsRune("「『“\"'（(", r) {
				leading = false
			}
		}
		parallel = parallel || w.cue(i, lo, parallelCue)
		if weak(r) {
			// A connector in an earlier clause must not turn a later,
			// unrelated comma into an enumeration.
			if !parallel {
				return earliestEnd, topic
			}
			split, parallel = true, false
		}
		// Within 28 characters a cue in this clause applies directly.
		// Up to 64, each intervening clause must be parallel (checked
		// above). An unbroken clause also satisfies this longer span.
		if start-(i+1) <= 64 && w.cue(i, lo, prohibitionCue) {
			earliestEnd = i + 1
		}
	}
	// A truncated look-behind is not the start of a sentence.
	return earliestEnd, topic || (leading && (i < 0 || i >= lo))
}

// An inverted prohibition must be in the immediately following clause.
// Inspect at most 16 characters after the first prohibition in that clause.
func (w *window) inverted(end, hi int) bool {
	lo := -1
	for i := end; i < min(hi, end+36); i++ {
		if w.strong(i) {
			break
		}
		if weak(w.char(i)) {
			if lo != -1 {
				break
			}
			lo = i + 1
		} else if lo != -1 && w.cue(i, lo, prohibitionCue) {
			for j := i + 1; j < min(hi, i+1+16); j++ {
				if w.strong(j) || weak(w.char(j)) {
					break
				}
				if w.cue(j, i+1, counterCue) {
					return false
				}
			}
			return true
		}
	}
	return false
}

func (w *window) decision(start, end, maxException int) (block bool, reason string) {
	hi := min(w.pos, end+contextLimit)
	if w.lastConflict > end && w.postConflict(end, hi) {
		return true, "post_conflict"
	}
	// The longest exception at each endpoint starts furthest left.
	for e := end; e <= min(w.pos, start+maxException); e++ {
		if int(w.at(e-1).exceptionLen) >= e-start {
			return false, "exception"
		}
	}
	earliest, topic := w.leftContext(start)
	if earliest != 0 {
		if w.counter(earliest, start) {
			return true, "counter_action"
		}
		return false, "prohibition"
	}
	if topic && w.inverted(end, hi) {
		return false, "inverted_prohibition"
	}
	return true, "no_prohibition"
}

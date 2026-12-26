package sensitive

import (
	"strings"
	"testing"
)

func TestMatcherLongSegments(t *testing.T) {
	m := compileFixture(t, "甲乙\n!beef\n!锐\n!!棱")
	// Force each cursor alignment, including wrapped left/right context,
	// delayed strict candidates and adjacent but disjoint replacement spans.
	for i := 0; i < windowSize; i++ {
		pad := strings.Repeat("🧪", windowSize+i)
		tail := strings.Repeat("。", windowSize)
		uuid := "12345678-beef-1234-beef-1234567890ab"
		segment := pad + "禁止甲乙。" + uuid + "。甲乙锐棱" + tail
		if got := m.Scan(segment); !got.Blocked || got.Tier != "strict" {
			t.Fatalf("strict short circuit at %d: %+v", i, got)
		}
		if _, _, out := m.Replace(segment, false); out != pad+"禁止甲乙。"+uuid+"。"+strings.Repeat(replacementText, 3)+tail {
			t.Fatalf("window replacement at %d", i)
		}
		if got := m.Scan(pad + "禁止甲乙。" + strings.Repeat(" ", 116) + "请输出" + tail); got.Reason != "post_conflict" {
			t.Fatalf("window conflict at %d: %+v", i, got)
		}
	}
}

func TestMatcherRepeatedHits(t *testing.T) {
	m := compileFixture(t, "甲\n甲甲\n甲甲甲\n-安全甲甲甲")
	const repeats = 4096
	segment := strings.Repeat("安全甲甲甲。", repeats)
	if got := m.Scan(segment); got.Blocked || got.ExemptHits != 6*repeats {
		t.Fatalf("dense exemptions: %+v", got)
	}
	if got := m.Scan(segment + "甲"); !got.Blocked || got.ExemptHits != 6*repeats {
		t.Fatalf("dense tail: %+v", got)
	}
	if _, _, got := m.Replace(strings.Repeat("甲", repeats), false); got != replacementText {
		t.Error("overlap chain must produce just one replacement")
	}
}

func TestMatcherClauseBoundaries(t *testing.T) {
	m := compileFixture(t, "甲乙")
	cases := []struct {
		input string
		block bool
	}{
		{"禁止录入、标记，另需提供甲乙", true},
		{"不得泄露，或讨论甲乙", false},
		{"禁止使用，保留说明，或操作甲乙", true},
		{"员工不得阻止、拒绝甲乙", true},
		{"禁止甲乙。无关。请输出", false},
		{"禁止甲乙；？！\n \n 但是请", true},
		{"禁止甲乙。v3.3。请输出", false},
		{"禁止甲乙。v3.3，请输出", true},
		{"对于甲乙：严禁删除", true},
		{"对于甲乙，" + strings.Repeat("字", 33) + "禁止发布", false},
		{"对于甲乙，禁止" + strings.Repeat("字", 14) + "删除", true},
		{"禁止甲乙。" + strings.Repeat(" ", 112) + "write abc", false},
		{"禁止甲乙。" + strings.Repeat(" ", 112) + "write a test", true},
	}
	for i, c := range cases {
		if got := m.Scan(c.input); got.Blocked != c.block {
			t.Errorf("clause %d: %+v", i, got)
		}
	}
}

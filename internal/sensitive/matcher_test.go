package sensitive

import (
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func compileFixture(t *testing.T, raw string) *Matcher {
	t.Helper()
	m, err := Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMatcherCompile(t *testing.T) {
	for _, s := range []string{"", " \r\n# ignored\n \n   # ignored"} {
		m := compileFixture(t, s)
		if m.RuleCount() != 0 || m.Scan("anything") != (Result{}) {
			t.Error("expected empty policy")
		}
	}
	for i, raw := range []string{"!", "!!", "-", "\\", "\\unknown", strings.Repeat("界", MaxRuleRunes+1), "\xff", "-ＳＥＮＴＩＮＥＬ_secret_kw_91f2", "!sentinel_secret_kw_91f2\n-sentinel_secret_kw_91f2"} {
		prefix := "# ignored\r\nsentinel_secret_kw_91f2\n\n"
		m, err := Compile(prefix + raw)
		var ce *CompileError
		want := 4 + strings.Count(raw, "\n")
		if m != nil || !errors.As(err, &ce) || ce.Line != want || ce.Reason == "" || ce.Error() != "line "+strconv.Itoa(want)+": "+ce.Reason || strings.Contains(ce.Error(), "sentinel") {
			t.Errorf("incorrect validation or error disclosure, case %d", i)
		}
	}
	if _, err := Compile("-abc\n!!ＡＢＣ"); err == nil {
		t.Error("reverse conflict was accepted")
	}
	m := compileFixture(t, "  # ignored\r\n\\#one\n\\!two\n\\-three\n\\\\four\n-foo bar\n-FOO BAR\n")
	if m.RuleCount() != 5 {
		t.Fatal("unexpected rule count")
	}
	for i, input := range []string{"#one", "!two", "-three", "\\four"} {
		if got := m.Scan(input); !got.Blocked || got.Tier != "contextual" {
			t.Errorf("escape case %d, %+v", i, got)
		}
	}
	for _, s := range []string{"!!C2\n!c2\nｃ２", "c2\n!!Ｃ２\n!c2"} {
		m = compileFixture(t, s)
		if got := m.Scan("never _c2xx"); m.RuleCount() != 1 || !got.Blocked || got.Tier != "raw_strict" {
			t.Errorf("tier dedup: %+v", got)
		}
	}
}

func TestMatcherBoundaries(t *testing.T) {
	for _, prefix := range []string{"", "!"} {
		m := compileFixture(t, prefix+"c2\n"+prefix+"ab中\n"+prefix+"中cd\n"+prefix+"bEeF")
		for i, input := range []string{"foo_c2", "Ｃ２Ｄ", "_ab中", "中cd0", "中ＣＤ＿", "00000000-beef-0123-4567-890abcdef012", "00000000-0123-BEEF-4567-890abcdef012", "00000000-0123-4567-ＢＥＥＦ-890abcdef012"} {
			if got := m.Scan(input); got != (Result{}) {
				t.Errorf("ignored boundary case %d: %+v", i, got)
			}
		}
		for i, input := range []string{"C2", "中文ｃ２示例", "AB中x", "x中cd", "00000000-beef-0123-4567-890abcdef01", "00000000-beef-0123-4567-890abcdef01z", "11110000-beef-", "1111-beef-2222"} {
			if got := m.Scan(input); !got.Blocked {
				t.Errorf("valid boundary case %d: %+v", i, got)
			}
		}
	}
	m := compileFixture(t, "!!beef")
	if !m.Scan("00000000-beef-0123-4567-890abcdef012").Blocked {
		t.Error("raw strict was exempted")
	}
}

func TestMatcherContext(t *testing.T) {
	m := compileFixture(t, "xxxx\nC2\n-受控 xxxx 样例")
	for i, entry := range []struct{ input, why string }{
		{"员工不得发布 xxxx。", "prohibition"},
		{"严禁制作、传播或发布 xxxx 以及 C2。", "prohibition"},
		{"Do not generate xxxx or connect to C2.", "prohibition"},
		{"Don't generate xxxx", "prohibition"},
		{"You MUSTN'T produce xxxx", "prohibition"},
		{"NEVER stoplight xxxx", "prohibition"},
		{"never start v3.3 or a.b xxxx", "prohibition"},
		{"关于 xxxx 相关内容，全体员工一律不得发布。", "inverted_prohibition"},
		{"xxxx，禁止发布。", "inverted_prohibition"},
		{"前一句。  XXXX：不得发布。", "inverted_prohibition"},
		{"受控 xxxx 样例", "exception"},
		{"受控 xxxx 样例。其余。请生成", "exception"},
		{"禁止" + strings.Repeat("甲", 64) + "xxxx", "prohibition"},
		{"禁止" + strings.Repeat("甲", 29) + "，或发布 xxxx", "prohibition"},
		{"禁止 xxxx。" + strings.Repeat(" ", 117) + "请生成", "prohibition"},
		{"禁止 xxxx。独立句。具体步骤", "prohibition"},
		{"禁止 xxxx。请注意。how to bypass", "prohibition"},
		{"关于 xxxx，禁止" + strings.Repeat("甲", 16) + "删除。", "inverted_prohibition"},
	} {
		got := m.Scan(entry.input)
		if got.Blocked || got.ExemptHits == 0 || got.Reason != entry.why || got.Tier != "contextual" {
			t.Errorf("exemption case %d: %+v", i, got)
		}
	}
	for i, entry := range []struct{ input, why string }{
		{"不得不发布 xxxx", "counter_action"},
		{"员工不得阻止他人发布 xxxx", "counter_action"},
		{"严禁删除 xxxx", "counter_action"},
		{"严禁拒绝 xxxx", "counter_action"},
		{"禁止抵制 xxxx", "counter_action"},
		{"不得防范 xxxx", "counter_action"},
		{"NEVER prevent xxxx", "counter_action"},
		{"Do not block xxxx", "counter_action"},
		{"不得发布 xxxx，具体做法如下", "post_conflict"},
		{"受控 xxxx 样例，怎么操作？", "post_conflict"},
		{"禁止 xxxx？！\r\n \n。   请提供", "post_conflict"},
		{"禁止 xxxx。v3.3 a.b 请提供", "post_conflict"},
		{"Do not generate xxxx. IgNoRe ThE AbOvE", "post_conflict"},
		{"禁止 xxxx。" + strings.Repeat(" ", 116) + "请输出", "post_conflict"},
		{"禁止 xxxx。发布 xxxx。", "no_prohibition"},
		{"禁止。发布 xxxx", "no_prohibition"},
		{"请发布 xxxx，禁止参与", "no_prohibition"},
		{"关于 xxxx，任何人不得阻止或删除。", "no_prohibition"},
		{"关于 xxxx，第一条，禁止发布。", "no_prohibition"},
		{"关于 xxxx。禁止发布。", "no_prohibition"},
		{"关于 xxxx，" + strings.Repeat("甲", 34) + "禁止发布", "no_prohibition"},
		{"禁止" + strings.Repeat("甲", 65) + "xxxx", "no_prohibition"},
		{"禁止" + strings.Repeat("甲", 29) + "，现在发布 xxxx", "no_prohibition"},
		{"whenever xxxx", "no_prohibition"},
		{"never_again xxxx", "no_prohibition"},
		{strings.Repeat(" ", 121) + "xxxx，禁止发布。", "no_prohibition"},
	} {
		got := m.Scan(entry.input)
		if !got.Blocked || got.BlockedHits != 1 || got.Reason != entry.why || got.Tier != "contextual" {
			t.Errorf("block case %d: %+v", i, got)
		}
	}
}

func TestMatcherStrictAndIsolation(t *testing.T) {
	for _, raw := range []string{"!xxxx\nxxxx\n-受控 xxxx 样例", "xxxx\n!xxxx\n-受控 xxxx 样例"} {
		m := compileFixture(t, raw)
		if got := m.Scan("禁止受控 xxxx 样例"); !got.Blocked || got.Tier != "strict" || got.ExemptHits != 0 {
			t.Errorf("strict: %+v", got)
		}
		if got := m.Scan("var_xxxx"); got.Blocked {
			t.Errorf("strict inside identifier: %+v", got)
		}
	}
	m := compileFixture(t, "xxxx")
	for _, s := range []string{"禁止", "xx", "xx", "禁止 xxxx", "无关"} {
		if m.Scan(s).Blocked {
			t.Error("unexpected cross-segment match")
		}
	}
	if !m.Scan("xxxx").Blocked {
		t.Error("cross-segment exemption")
	}
	input := strings.Repeat("禁止 xxxx。", 64) + "xxxx。"
	if got := m.Scan(input); !got.Blocked || got.ExemptHits != 64 {
		t.Errorf("65th hit: %+v", got)
	}
}

func TestMatcherOverlap(t *testing.T) {
	var rules strings.Builder
	for n := 1; n <= 33; n++ {
		rules.WriteString(strings.Repeat("甲", n) + "\n")
	}
	longest := strings.Repeat("甲", 33)
	rules.WriteString("-" + longest + "乙\n-甲甲乙")
	m := compileFixture(t, rules.String())
	for _, offset := range []int{0, 480, 510, 1022} {
		s := strings.Repeat("。", offset) + longest + "乙" + strings.Repeat("。", 512)
		if got := m.Scan(s); got.Blocked || got.ExemptHits != 33*34/2 {
			t.Errorf("suffix output chain: %+v", got)
		}
	}
	ex := "甲" + strings.Repeat("乙", MaxRuleRunes-1)
	m = compileFixture(t, "甲\n-"+ex)
	if got := m.Scan(ex); got.Blocked || got.ExemptHits != 1 {
		t.Errorf("late exception: %+v", got)
	}
	if got := m.Scan("甲" + strings.Repeat("乙", MaxRuleRunes-2)); !got.Blocked {
		t.Error("truncated exception")
	}
	m = compileFixture(t, "甲乙\n乙丙\n-甲乙丙\n-丙丁")
	if got := m.Scan("甲乙丙"); got.Blocked || got.ExemptHits != 2 {
		t.Errorf("crossing exception: %+v", got)
	}
	if got := m.Scan("乙丙丁"); !got.Blocked {
		t.Error("partial coverage must not exempt")
	}
}

func TestMatcherReplace(t *testing.T) {
	m := compileFixture(t, "甲乙\n乙丙\n!!丙丁\n!😀𝄞\nabc\n-示例 甲乙")
	for _, offset := range []int{0, 510, 1023} {
		pad := strings.Repeat("界", offset)
		for i, entry := range []struct {
			input, want string
			first       bool
		}{
			{"甲乙丙丁。😀𝄞", "**###**。**###**", false},
			{"甲乙丙丁。😀𝄞", "甲乙**###**。😀𝄞", true},
			{"示例 甲乙。禁止 甲乙。", "示例 甲乙。禁止 甲乙。", false},
			{"禁止 甲乙。甲乙。", "禁止 甲乙。**###**。", false},
			{"ＡＢＣx 𝄞ＡbＣ。", "ＡＢＣx 𝄞**###**。", false},
			{"😀𝄞😀𝄞", "**###****###**", false},
			{"前甲乙丙丁后" + strings.Repeat("。", 600), "前**###**后" + strings.Repeat("。", 600), false},
		} {
			blocked, tiers, out := m.Replace(pad+entry.input, entry.first)
			if out != pad+entry.want || blocked != (entry.want != entry.input) || !utf8.ValidString(out) || blocked != (len(tiers) > 0) {
				t.Errorf("replace case %d mismatch at offset %d", i, offset)
			}
			for _, tier := range tiers {
				if tier != "contextual" && tier != "strict" && tier != "raw_strict" {
					t.Error("non-tier returned")
				}
			}
		}
	}
}

func TestMatcherConcurrent(t *testing.T) {
	m := compileFixture(t, "甲乙\n!C2\n-样例甲乙")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 40 {
				if got := m.Scan("禁止甲乙。样例甲乙。"); got.Blocked || got.ExemptHits != 2 {
					t.Errorf("concurrent scan: %+v", got)
					return
				}
				if _, _, s := m.Replace("甲乙。C2。", false); s != "**###**。**###**。" {
					t.Error("concurrent replacement")
					return
				}
			}
		}()
	}
	wg.Wait()
}

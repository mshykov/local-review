package review

import (
	"regexp"
	"strings"
	"testing"
)

// realMergedReportWithMajorFinding is a real merged report (lightly
// trimmed) that a Major finding must trip the gate on. Pinned here so
// heuristic regressions can't silently let a real-world blocking review
// through.
const realMergedReportWithMajorFinding = `# Code Review — Consolidated Report

## Summary
- **Total unique findings**: 6
- **Recommendation**: REQUEST CHANGES

## Critical Issues

*None.*

## Major Issues

- ` + "`runner.go:198-219`" + ` — sectionHasContent is tightly coupled to bullet syntax

  The new implementation only counts a section as having content if it contains a Markdown list item.

  **Fix**: Be more permissive.

## Warnings

- ` + "`main.go:48-58`" + ` — Reintroduces golang.org/x/term

## Conclusion

The change has a major issue worth pushing on before merge.
`

func TestIsBlockingMarkdown_RealFixture(t *testing.T) {
	if !IsBlockingMarkdown(realMergedReportWithMajorFinding) {
		t.Error("real merged report with a Major finding must trigger the gate")
	}
}

func TestIsBlockingMarkdown(t *testing.T) {
	cases := []struct {
		name string
		md   string
		want bool
	}{
		{
			name: "empty",
			md:   "",
			want: false,
		},
		{
			name: "no critical or major sections",
			md:   "# Code Review\n\n## Summary\n\n- 0 findings\n",
			want: false,
		},
		{
			name: "critical section with placeholder only",
			md:   "## Critical Issues\n*(None)*\n\n## Major Issues\n*(None)*\n",
			want: false,
		},
		{
			name: "critical section with placeholder description only",
			md:   "## Critical Issues\n*(Block merge — will break production, lose data, or create security holes)*\n\n## Major Issues\n*(None)*\n",
			want: false,
		},
		{
			name: "critical section with a real finding",
			md:   "## Critical Issues\n\n- **runner.go:42** — buffer overflow when input is very large\n  Fix: bounds-check before write.\n",
			want: true,
		},
		{
			name: "major section with a real finding (critical empty)",
			md:   "## Critical Issues\n*(None)*\n\n## Major Issues\n\n- **runner.go:42** — pre-commit gate broken\n",
			want: true,
		},
		{
			name: "warning-only finding does not block",
			md:   "## Critical Issues\n*(None)*\n\n## Major Issues\n*(None)*\n\n## Warnings\n\n- nit on naming\n",
			want: false,
		},
		{
			name: "prose finding (no list bullet) still blocks",
			md:   "## Critical Issues\nThe code path X has a race condition under load.\n\n## Major Issues\n*(None)*\n",
			want: true,
		},
		{
			name: "numbered-list finding still blocks",
			md:   "## Critical Issues\n*(Block merge — ...)*\n\n1. file:42 — buffer overflow\n",
			want: true,
		},
		{
			name: "*None.* (italic, no parens) is treated as placeholder",
			md:   "## Critical Issues\n\n*None.*\n\n## Major Issues\n*(None)*\n",
			want: false,
		},
		{
			name: "bare 'None.' line is treated as placeholder",
			md:   "## Critical Issues\nNone.\n\n## Major Issues\n*(None)*\n",
			want: false,
		},
		{
			name: "Recommendation: BLOCK MERGE blocks even with empty sections",
			md:   "## Summary\n- **Recommendation**: BLOCK MERGE\n\n## Critical Issues\n*(None)*\n",
			want: true,
		},
		{
			name: "Recommendation: REQUEST CHANGES blocks too",
			md:   "## Summary\n**Recommendation**: REQUEST CHANGES\n\n## Critical Issues\n*(None)*\n",
			want: true,
		},
		{
			name: "Recommendation: APPROVE alone does not block",
			md:   "## Summary\n- **Recommendation**: APPROVE\n\n## Critical Issues\n*(None)*\n",
			want: false,
		},
		{
			name: "alternate heading 'Critical' (without 'Issues') with content blocks",
			md:   "## Critical\n- something is broken at file:42\n\n## Major\n*(None)*\n",
			want: true,
		},
		{
			name: "ALL-CAPS 'CRITICAL ISSUES' heading still blocks",
			md:   "## CRITICAL ISSUES\n- file:99 race condition\n",
			want: true,
		},
		// Whole-line "no findings" statements LLM reviewers write under an
		// empty heading. "None found." used to keep the gate at exit 2 on
		// reports with zero findings.
		{
			name: "'None found.' under both headings is a placeholder",
			md:   "## Critical Issues\n\nNone found.\n\n## Major Issues\n\nNone found.\n",
			want: false,
		},
		{
			name: "merge-template description line then 'None found.'",
			md:   "## Critical Issues\n*(Block merge — will break production)*\n\nNone found.\n\n## Major Issues\n*(Should fix before merge)*\n\nNone found.\n",
			want: false,
		},
		{
			name: "emphasis, bullet and phrasing variants are placeholders",
			md:   "## Critical Issues\n\n**None found.**\n\n## Major Issues\n\n- None.\n\n## Critical\n\n_No issues found._\n\n## Major\n\n*None*.\n\nNo major issues found!\n",
			want: false,
		},
		// Fail closed: anything beyond the bare phrase is content.
		{
			name: "'None found.' followed by text on the same line still blocks",
			md:   "## Critical Issues\nNone.\n\n## Major Issues\nNone found. However, `runner.go:42` panics on a nil config.\n",
			want: true,
		},
		{
			name: "commentary after a bare 'None.' still blocks (indistinguishable from a finding)",
			md:   "## Critical Issues\nNone.\n\n## Major Issues\nNone.\n\nI checked these call sites:\n- `runner.go:52` builds the provider list\n",
			want: true,
		},
		{
			name: "a finding on the line after a placeholder still blocks",
			md:   "## Critical Issues\nNone found.\n- **runner.go:42** — nil dereference on empty config\n",
			want: true,
		},
		{
			name: "a finding that merely starts with 'None' still blocks (exact match, not prefix)",
			md:   "## Major Issues\nNone of the callers check the returned error (runner.go:42).\n",
			want: true,
		},
		{
			name: "'No issues found in X, but Y' still blocks",
			md:   "## Critical Issues\nNo issues found in the parser, but the writer races at runner.go:88.\n",
			want: true,
		},
		{
			name: "prose-only commentary after a bare 'None.' still blocks",
			md:   "## Critical Issues\nNone.\n\n## Major Issues\nNone.\n\nThe retry loop in runner.go never terminates when the probe times out.\n",
			want: true,
		},
		{
			name: "text after a phrase and a delimiter still blocks",
			md:   "## Critical Issues\nNone, but runner.go:42 panics.\n\nNone: runner.go:42 panics.\n\nNone — runner.go:42 panics.\n\nNone (runner.go:42 panics).\n",
			want: true,
		},
		{
			name: "a finding that merely ends with a phrase still blocks (not a suffix match)",
			md:   "## Major Issues\nrunner.go:42 dereferences a nil config; tests covering it: none\n",
			want: true,
		},
		{
			name: "code-formatted and quoted None (as the prompts show it) is a placeholder",
			md:   "## Critical Issues\n`None.`\n\n## Major Issues\n\"None.\"\n\n## Critical\n“None.”\n",
			want: false,
		},
		{
			name: "every normalization step: bullet markers, nested emphasis, spacing",
			md:   "## Critical Issues\n+ None.\n\n* **None found.**\n\n_None_.\n\nNone .\n",
			want: false,
		},
		{
			name: "only one leading list marker is stripped",
			md:   "## Critical Issues\n- + None.\n",
			want: true,
		},
		// Every occurrence of a severity heading is read: a placeholder
		// under the first copy must not hide a finding under a later one.
		{
			name: "per-file sections: a finding under a repeated heading still blocks",
			md: "# Code Review\n\n## `internal/config/load.go`\n\n## Critical Issues\n\nNone found.\n\n## Major Issues\n\nNone found.\n\n" +
				"## `cmd/local-review/runner.go`\n\n## Critical Issues\n\n### 1. `runner.go:42`: nil dereference on an empty config\n\n## Major Issues\n\nNone.\n",
			want: true,
		},
		{
			name: "an example report quoted before the real one does not hide its findings",
			md: "## Summary\n\nAn empty report looks like this:\n\n```markdown\n## Critical Issues\nNone.\n## Major Issues\nNone.\n## Warnings\nNone.\n```\n\n" +
				"## Critical Issues\n\n- **`blocking.go:142`** — placeholder check swallows a real finding\n\n## Major Issues\n\nNone.\n",
			want: true,
		},
		// Decorated severity headings are still severity sections (the
		// heading shapes are pinned one per row in TestIsSeverityHeading),
		// and every "##" line is tried as a heading on its own.
		{
			name: "emoji and count around the name",
			md:   "## 🔴 Critical Issues (1)\n- **runner.go:42** — nil dereference\n",
			want: true,
		},
		{
			name: "bold name with a colon",
			md:   "## **Major Issues**:\n- **runner.go:42** — race on the cache map\n",
			want: true,
		},
		{
			name: "name on the line after a bare ## (the old pattern accepted it)",
			md:   "##\nCritical Issues\n- runner.go:42 panics\n",
			want: true,
		},
		{
			name: "a second bare ## before the name is not swallowed by the first",
			md:   "##\n##\nCritical Issues\n- runner.go:42 panics\n",
			want: true,
		},
		{
			name: "decorated heading with only a placeholder is empty",
			md:   "## 🔴 Critical Issues (0)\n\nNone.\n\n## **Major Issues**:\n\n*(None)*\n",
			want: false,
		},
		{
			name: "headings that merely mention critical / major are not severity sections",
			md:   "## Critical path notes\n- the parser is on it\n\n## Non-critical issues\n- a typo\n\n## Major refactor ideas\n- split runner.go\n",
			want: false,
		},
		{
			name: "notes under Info / Notes don't block a report with empty severity sections",
			md:   "## Critical Issues\nNone.\n\n## Major Issues\nNone.\n\n## Info / Notes\n- Checked `runner.go:52`: the provider list is built once.\n",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsBlockingMarkdown(tc.md); got != tc.want {
				t.Errorf("IsBlockingMarkdown: got %v, want %v", got, tc.want)
			}
		})
	}
}

// Heading shapes, one per row: the leading words decide, in any case and
// spacing and after any decoration; a heading that merely starts with a
// severity word is not a severity section.
func TestIsSeverityHeading(t *testing.T) {
	cases := []struct {
		heading string
		want    bool
	}{
		// Case and spacing.
		{"critical issues", true},
		{"mAjOr", true},
		{"Critical  Issues", true},
		{"Major\tIssues", true},
		// Singular names.
		{"Critical Issue (1)", true},
		{"major issue", true},
		// Decoration before and after the name.
		{"1. Critical Issues", true},
		{"🔴 Critical Issues (2)", true},
		{"**Major Issues**:", true},
		{"Major Issues — 1 finding", true},
		// "and" ends the name the way "&" does.
		{"Critical and Major Issues", true},
		{"Major and Minor Issues", true},
		{"Major & Minor Issues", true},
		// Not severity sections.
		{"Critical path notes", false},
		{"Critical\tpath notes", false},
		{"Non-critical issues", false},
		{"Major refactor ideas", false},
		{"Warnings", false},
		{"Info / Notes", false},
		{"Summary", false},
	}
	for _, tc := range cases {
		if got := isSeverityHeading(tc.heading); got != tc.want {
			t.Errorf("isSeverityHeading(%q) = %v, want %v", tc.heading, got, tc.want)
		}
	}
}

// fixedHeadingNames are the eight spellings the gate read before it
// recognized decorated headings, each through its own pattern.
var fixedHeadingNames = []string{
	"Critical Issues", "Critical issues", "CRITICAL ISSUES", "Critical",
	"Major Issues", "Major issues", "MAJOR ISSUES", "Major",
}

var fixedHeadingPatterns = func() []*regexp.Regexp {
	var res []*regexp.Regexp
	for _, name := range fixedHeadingNames {
		res = append(res, regexp.MustCompile(`(?m)^##\s+`+regexp.QuoteMeta(name)+`\s*$`))
	}
	return res
}()

// fixedSpellingsGate is a frozen copy of that previous heading scan, kept
// so the superset property below has something to check against. It
// shares isNonePlaceholder: the property is about which headings are
// read, not about what counts as an empty section.
func fixedSpellingsGate(markdown string) bool {
	for _, re := range fixedHeadingPatterns {
		for _, loc := range re.FindAllStringIndex(markdown, -1) {
			body := markdown[loc[1]:]
			if next := strings.Index(body, "\n## "); next >= 0 {
				body = body[:next]
			}
			for _, line := range strings.Split(body, "\n") {
				if line = strings.TrimSpace(line); line != "" && !isNonePlaceholder(line) {
					return true
				}
			}
		}
	}
	return false
}

// Reading every heading through isSeverityHeading must not stop the gate
// blocking anything the eight fixed spellings blocked: every heading they
// matched must still be read, whatever surrounds it. Each spelling is
// checked directly; then every report of up to four lines built from the
// shapes that matter here (two of the spellings as headings, one as a
// bare name, bare "##" lines, which can put the name on the next line,
// another heading, content, a blank line), with LF and CRLF.
func TestIsBlockingMarkdown_StillBlocksWhatTheFixedSpellingsBlocked(t *testing.T) {
	for _, name := range fixedHeadingNames {
		if !IsBlockingMarkdown("## " + name + "\n- runner.go:42 panics\n") {
			t.Errorf("a finding under %q must block", "## "+name)
		}
	}

	lines := []string{
		"##", "## Critical Issues", "## Major", "Critical", "## Warnings", "- runner.go:42 panics", "",
	}
	blocked := 0
	var walk func(lf, crlf string, depth int)
	walk = func(lf, crlf string, depth int) {
		for _, md := range []string{lf, crlf} {
			if fixedSpellingsGate(md) {
				blocked++
				if !IsBlockingMarkdown(md) {
					t.Errorf("the fixed spellings block %q, IsBlockingMarkdown doesn't", md)
				}
			}
		}
		if depth == 4 {
			return
		}
		for _, line := range lines {
			if depth == 0 {
				walk(line, line, 1)
			} else {
				walk(lf+"\n"+line, crlf+"\r\n"+line, depth+1)
			}
		}
	}
	walk("", "", 0)
	if blocked == 0 {
		t.Fatal("no generated report blocks under the fixed spellings: the check is vacuous")
	}
}

// The closed set of whole-line "no findings" phrases, pinned literally:
// each one, alone on its line and in the shapes LLMs write it, is an
// empty-section placeholder, and the same phrase followed by anything else
// is content. Adding or removing a phrase must be a deliberate change to
// this list too — the set is what decides whether a section reads empty.
func TestIsBlockingMarkdown_EveryNoFindingsPhrase(t *testing.T) {
	phrases := []string{
		"none", "none found", "none identified",
		"no issues", "no issues found", "no issues identified",
		"no findings", "nothing found",
		"no critical issues", "no critical issues found",
		"no major issues", "no major issues found",
	}
	if len(noFindingsPhrases) != len(phrases) {
		t.Fatalf("noFindingsPhrases has %d entries, this test pins %d: review the closed set and update both", len(noFindingsPhrases), len(phrases))
	}
	for _, phrase := range phrases {
		capitalized := strings.ToUpper(phrase[:1]) + phrase[1:]
		for _, line := range []string{phrase, capitalized + ".", "**" + capitalized + ".**", "- " + capitalized + "!"} {
			if IsBlockingMarkdown("## Critical Issues\n" + line + "\n") {
				t.Errorf("%q should be an empty-section placeholder", line)
			}
		}
		if !IsBlockingMarkdown("## Major Issues\n" + capitalized + " — but runner.go:42 panics.\n") {
			t.Errorf("%q followed by a finding must still block", phrase)
		}
	}
}

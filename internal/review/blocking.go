package review

import (
	"regexp"
	"strings"
	"unicode"
)

// IsBlockingMarkdown reports whether a review report (markdown) indicates
// blocking findings — the heuristic the exit-gate consults to decide
// between exit 0 (clean) and exit 2 (major/critical present, which
// pre-commit hooks act on). It is applied in two places by the runner:
// against the consolidated merged report (the primary signal) and against
// each per-LLM output before merge-time truncation (a backstop, so a
// finding past the truncation cutoff can't silently disable the gate).
//
// Two independent signals are used so LLM drift on one output shape
// doesn't quietly disable the gate:
//
//  1. The Recommendation line in the Summary block. The merge prompt
//     pins this to "BLOCK MERGE" / "REQUEST CHANGES" / "APPROVE" — the
//     first two count as blocking. Strongest signal: it's an explicit
//     decision the merger already made.
//  2. Any non-placeholder content under a Critical / Major section
//     heading, decorated or not (isSeverityHeading). Backstop for when
//     the LLM omits the Recommendation line but still lists findings.
//
// Either signal independently trips the gate. False positives are
// preferred to false negatives — this is a security gate: the cost of
// over-blocking is a re-run, the cost of under-blocking is a shipped bug.
func IsBlockingMarkdown(markdown string) bool {
	if markdown == "" {
		return false
	}
	if recommendationIsBlocking(markdown) {
		return true
	}
	return severitySectionHasContent(markdown)
}

// recommendationRE matches the "**Recommendation**: <verdict>" line the
// merge prompt emits in the Summary block. Pre-compiled at package level
// so callers don't pay regexp.MustCompile on every per-LLM output (one
// call per reviewer, but adds up in tests and on big PRs).
var recommendationRE = regexp.MustCompile(`(?im)^\s*-?\s*\**Recommendation\**\s*:\s*(.+?)\s*$`)

// recommendationIsBlocking parses the "**Recommendation**: <verdict>"
// line the merge prompt emits in the Summary block. Returns true when
// the verdict is BLOCK MERGE or REQUEST CHANGES (case-insensitive).
// APPROVE / unrecognized verdicts return false — the section-content
// backstop in IsBlockingMarkdown still runs.
func recommendationIsBlocking(markdown string) bool {
	m := recommendationRE.FindStringSubmatch(markdown)
	if m == nil {
		return false
	}
	verdict := strings.ToUpper(strings.Trim(m[1], "* `"))
	return strings.Contains(verdict, "BLOCK MERGE") || strings.Contains(verdict, "REQUEST CHANGES")
}

// headingStartRE finds every line that can open a "## " heading. Each one
// is matched on its own with levelTwoHeadingRE rather than in a single
// FindAll pass: FindAll's matches can't overlap, and a bare "##" line's
// match runs onto the next line, so it would swallow a second bare "##"
// there and hide the heading that one opens ("##\n##\nCritical").
var headingStartRE = regexp.MustCompile(`(?m)^##\s`)

// levelTwoHeadingRE matches the "## " heading at the start of its input
// and captures its text. `\s+` (not `[ \t]+`) on purpose: the fixed-name
// patterns it replaced accepted a name on the line after a bare "##", and
// every heading they matched must still match.
var levelTwoHeadingRE = regexp.MustCompile(`(?m)\A##\s+(.+?)\s*$`)

// severitySectionHasContent returns true when ANY Critical / Major
// section (isSeverityHeading) has real content before the next "## "
// heading. We skip blank lines and the empty-section placeholders
// isNonePlaceholder recognizes (the merge template's italic `*(...)*`
// descriptions and whole-line "no findings" statements such as `None.`
// or `None found.`).
//
// Every severity heading is checked, not just the first: a report can
// repeat one (per-file sections, or an example report quoted before the
// real one), and a placeholder under the first copy must not hide a
// finding under a later one.
//
// This is a security gate — false negatives let blocking findings through
// silently — so we lean toward false positives. If the LLM emits findings
// as bullets, prose, numbered lists, or tables, they all count.
func severitySectionHasContent(markdown string) bool {
	for _, start := range headingStartRE.FindAllStringIndex(markdown, -1) {
		rest := markdown[start[0]:]
		m := levelTwoHeadingRE.FindStringSubmatchIndex(rest)
		if m == nil || !isSeverityHeading(rest[m[2]:m[3]]) {
			continue
		}
		body := rest[m[1]:]
		if next := strings.Index(body, "\n## "); next >= 0 {
			body = body[:next]
		}
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || isNonePlaceholder(line) {
				continue
			}
			return true
		}
	}
	return false
}

// severityHeadingNames are the Critical / Major section names, lowercase.
// The singular forms are what a "(1)" count tends to come with.
var severityHeadingNames = map[string]bool{
	"critical":        true,
	"critical issue":  true,
	"critical issues": true,
	"major":           true,
	"major issue":     true,
	"major issues":    true,
}

// isSeverityHeading reports whether a "## " heading's text names a
// Critical or Major section. Its leading run of words — letters and
// spaces, after any leading emoji, symbols, numbering or emphasis
// ("🔴 ", "1. ", "**") — must be one of severityHeadingNames, in any case.
// The run ends at the first other character or at the word "and", and
// whatever follows is ignored: a count "(2)", a colon, " — 1 finding",
// closing "**", "& Major Issues", "and Major Issues". So "## 🟠 Major
// Issues (1)" is a severity section, but "## Critical path notes" and
// "## Non-critical issues" are not. A hyphen ends the run too, so
// "## Critical-path notes" does count: a false positive the gate accepts.
//
// More lenient than internal/multi/validate.go on purpose: that file only
// counts finding bullets under the template's own section names (any
// case) for its consistency warnings, so a decorated heading changes at
// most which warnings it prints; here it would hide a finding.
func isSeverityHeading(text string) bool {
	s := strings.TrimLeftFunc(text, func(r rune) bool { return !unicode.IsLetter(r) })
	end := len(s)
	for i, r := range s {
		if !unicode.IsLetter(r) && r != ' ' && r != '\t' {
			end = i
			break
		}
	}
	words := strings.Fields(strings.ToLower(s[:end]))
	for i, w := range words {
		if w == "and" {
			words = words[:i]
			break
		}
	}
	return severityHeadingNames[strings.Join(words, " ")]
}

// isNonePlaceholder recognizes the empty-section markers the merge prompt
// template emits or that LLMs commonly substitute: the template's italic
// `*(...)*` lines (section descriptions, `*(None)*`), and lines whose
// WHOLE text, once normalizePlaceholder strips the wrapping, is one of
// noFindingsPhrases. Kept narrow on purpose — too lenient and it swallows
// real one-line findings: "None found." is a placeholder; "None found.
// However, runner.go:42 panics" is content, and so is commentary on the
// lines after a "None." (what the reviewer checked) — the gate cannot
// tell such commentary from a finding, so it keeps blocking.
func isNonePlaceholder(line string) bool {
	// `*(...)*` — italic parenthetical (section description or *(None)*)
	if strings.HasPrefix(line, "*(") && strings.HasSuffix(line, ")*") {
		return true
	}
	return noFindingsPhrases[normalizePlaceholder(line)]
}

// noFindingsPhrases are the whole-line "this section is empty" statements
// LLM reviewers write under a heading with nothing in it (observed:
// "None found." left the exit gate at 2 on reports with zero findings).
// A closed set, matched exactly — never as a prefix.
var noFindingsPhrases = map[string]bool{
	"none":                     true,
	"none found":               true,
	"none identified":          true,
	"no issues":                true,
	"no issues found":          true,
	"no issues identified":     true,
	"no findings":              true,
	"nothing found":            true,
	"no critical issues":       true,
	"no critical issues found": true,
	"no major issues":          true,
	"no major issues found":    true,
}

// placeholderWrapping is what LLMs wrap a bare "None" in: emphasis (*, _),
// inline code (`) and quotes (" “ ”). The prompts themselves show the word
// as `None.` and "None.", so a model that copies that formatting must
// still match.
const placeholderWrapping = "*_`\"“”"

// normalizePlaceholder lowercases line and strips the wrapping around a
// bare phrase: a leading list marker ("- ", "* ", "+ "), surrounding
// placeholderWrapping characters and trailing "." / "!" — in either
// nesting order, so "*None.*", "*None*.", "**None found.**" and "`None.`"
// all reduce to the bare phrase. (Trimming "*" also absorbs a second "* "
// marker; harmless, since what remains must still be a whole phrase.)
func normalizePlaceholder(line string) string {
	s := strings.TrimSpace(line)
	for _, marker := range []string{"- ", "* ", "+ "} {
		if strings.HasPrefix(s, marker) {
			s = strings.TrimSpace(s[len(marker):])
			break
		}
	}
	s = strings.Trim(s, placeholderWrapping)
	s = strings.TrimRight(s, ".!")
	s = strings.Trim(s, placeholderWrapping)
	return strings.ToLower(strings.TrimSpace(s))
}

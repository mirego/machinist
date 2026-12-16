package controlplane

import (
	"strings"
	"testing"
)

// reviewFixture has the shape of a daily review that a script writes for a
// gate: a title, label lines, numbered findings with indented follow-up lines,
// a checklist, a table and free text from an agent. The content is made up.
const reviewFixture = `# Daily review — 2026-12-15 — item #1234

Window: 2026-12-14 08:00 → 2026-12-15 08:00
Item: https://dev.example.com/items/1234

Summary: two findings, one needs an investigation.

## Decision: 2 finding(s)

1. [Investigate] Failed sign-ins on the admin console
   → 🎫 New investigation item
   Why: 40 failures from one address in 5 minutes.
2. [Note] Dependency alert closed upstream
   → 📝 Note in the review, no item

## Check before approving

- [ ] Confirm the backup job ran
- [x] Ingestion is current

## Detail by ` + "`section`" + `

| Source | Signals |
| --- | --- |
| Monitor | 3 |

## Agent notes (unverified)

- <script>alert(1)</script> [click](javascript:alert(1)) ![pixel](https://tracker.example.com/p.gif)
`

func TestRenderGateDetailsSplitsSectionsAtLevelTwoHeadings(t *testing.T) {
	view := renderGateDetails(reviewFixture)
	if view == nil {
		t.Fatal("renderGateDetails() = nil")
	}
	var titles []string
	for _, section := range view.Sections {
		titles = append(titles, section.Title)
	}
	want := []string{"Decision: 2 finding(s)", "Check before approving", "Detail by section", "Agent notes (unverified)"}
	if strings.Join(titles, "|") != strings.Join(want, "|") {
		t.Fatalf("titles = %q, want %q", titles, want)
	}
	if !strings.Contains(view.Intro, "<h1>Daily review") || strings.Contains(view.Intro, "Decision") {
		t.Fatalf("intro = %q, want the title and summary only", view.Intro)
	}
}

func TestRenderGateDetailsKeepsLineBreaksAndLinksBareURLs(t *testing.T) {
	view := renderGateDetails(reviewFixture)
	if !strings.Contains(view.Intro, "08:00<br>\nItem:") {
		t.Fatalf("intro = %q, want label lines kept apart", view.Intro)
	}
	if !strings.Contains(view.Intro, `<a href="https://dev.example.com/items/1234" target="_blank" rel="noopener noreferrer nofollow">https://dev.example.com/items/1234</a>`) {
		t.Fatalf("intro = %q, want the bare URL linked", view.Intro)
	}
	decision := view.Sections[0].HTML
	if !strings.Contains(decision, "<ol>") || !strings.Contains(decision, "admin console<br>\n→ 🎫 New investigation item<br>") {
		t.Fatalf("decision = %q, want a numbered list with each finding's lines", decision)
	}
	if checks := view.Sections[1].HTML; !strings.Contains(checks, `<input disabled="" type="checkbox">`) || !strings.Contains(checks, `<input checked="" disabled="" type="checkbox">`) {
		t.Fatalf("checks = %q, want disabled task list boxes", checks)
	}
	if detail := view.Sections[2].HTML; !strings.Contains(detail, "<table>") {
		t.Fatalf("detail = %q, want a table", detail)
	}
}

func TestRenderGateDetailsNeutralizesUntrustedMarkup(t *testing.T) {
	cases := map[string]struct {
		markdown string
		want     string
	}{
		"raw html":           {"<script>alert(1)</script>", "<!-- raw HTML omitted -->"},
		"inline html":        {"a <img src=x onerror=alert(1)> b", "a <!-- raw HTML omitted --> b"},
		"javascript link":    {"[click](javascript:alert(1))", "<p>click</p>"},
		"mixed case scheme":  {"[click](JaVaScRiPt:alert(1))", "<p>click</p>"},
		"data link":          {"[click](data:text/html,<b>x</b>)", "<p>click</p>"},
		"relative link":      {"[cancel](/api/v1/tickets/x/cancel)", "<p>cancel</p>"},
		"protocol relative":  {"[x](//evil.example.com)", "<p>x</p>"},
		"remote image":       {"![pixel](https://tracker.example.com/p.gif)", `<a href="https://tracker.example.com/p.gif" target="_blank" rel="noopener noreferrer nofollow">pixel</a>`},
		"same origin image":  {"![x](/api/v1/me)", "<p>x</p>"},
		"image without alt":  {"![](javascript:alert(1))", "<p>javascript:alert(1)</p>"},
		"quote in url":       {`[x](https://a.example.com/"onmouseover="alert(1))`, `href="https://a.example.com/%22onmouseover=%22alert%281%29"`},
		"autolink":           {"<javascript:alert(1)>", "<p>javascript:alert(1)</p>"},
		"email":              {"Write to ops@example.com", `<a href="mailto:ops@example.com" target="_blank" rel="noopener noreferrer nofollow">ops@example.com</a>`},
		"escaped label":      {"[<b>x</b>](https://a.example.com)", `rel="noopener noreferrer nofollow"><!-- raw HTML omitted -->x<!-- raw HTML omitted --></a>`},
		"encoded percent":    {"[x](https://a.example.com/a%20b)", `href="https://a.example.com/a%20b"`},
		"link title dropped": {`[x](https://a.example.com "t\" onclick=\"alert(1)")`, `<a href="https://a.example.com" target="_blank" rel="noopener noreferrer nofollow">x</a>`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			view := renderGateDetails(tc.markdown)
			if !strings.Contains(view.Intro, tc.want) {
				t.Fatalf("intro = %q, want it to contain %q", view.Intro, tc.want)
			}
			lower := strings.ToLower(view.Intro)
			for _, forbidden := range []string{"<script", "<img", "javascript:alert(1)\"", "onerror=", " onclick=", "href=\"/", "href=\"data:"} {
				if strings.Contains(lower, forbidden) {
					t.Fatalf("intro = %q contains %q", view.Intro, forbidden)
				}
			}
		})
	}
}

func TestRenderGateDetailsBlankIsNil(t *testing.T) {
	if view := renderGateDetails(" \n\t"); view != nil {
		t.Fatalf("renderGateDetails(blank) = %+v, want nil", view)
	}
}

// BenchmarkRenderGateDetails renders a details file at the 64 KiB limit the
// runner enforces, as every poll of a waiting job's page does.
func BenchmarkRenderGateDetails(b *testing.B) {
	details := strings.Repeat(reviewFixture, 64*1024/len(reviewFixture))
	b.SetBytes(int64(len(details)))
	for b.Loop() {
		renderGateDetails(details)
	}
}

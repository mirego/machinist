package controlplane

import (
	"fmt"
	"strings"
	"testing"
	"time"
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
		"reference link":     {"[x][r]\n\n[r]: javascript:alert(1)", "<p>x</p>"},
		"entity scheme":      {"[x](&#106;avascript:alert(1))", "<p>x</p>"},
		"entity autolink":    {"<&#106;avascript:alert(1)>", "<p>&lt;javascript:alert(1)&gt;</p>"},
		"html in table":      {"| a |\n| - |\n| <img src=x onerror=alert(1)> |", "<td><!-- raw HTML omitted --></td>"},
		"www link":           {"see www.example.com", `<a href="http://www.example.com" target="_blank" rel="noopener noreferrer nofollow">www.example.com</a>`},
		"ipv6 host":          {"[x](http://[::1]:8080/a)", `href="http://[::1]:8080/a"`},
		"linked image":       {"[![badge](https://a.example.com/b.svg)](https://a.example.com)", `<a href="https://a.example.com" target="_blank" rel="noopener noreferrer nofollow">badge</a>`},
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

func TestRenderGateDetailsDecodesSectionTitles(t *testing.T) {
	view := renderGateDetails("## Q&amp;A \\* <b>x</b> https://a.example.com\n\nbody\n\n## [Link](javascript:alert(1)) &#169;")
	got := []string{view.Sections[0].Title, view.Sections[1].Title}
	want := []string{"Q&A * x https://a.example.com", "Link ©"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("titles = %q, want %q", got, want)
	}
	if image := renderGateDetails("![R&amp;D](https://a.example.com/i.png)"); !strings.Contains(image.Intro, ">R&amp;D</a>") {
		t.Fatalf("intro = %q, want the alt text escaped once", image.Intro)
	}
}

// A step can write Markdown that goldmark takes over a second to render, and
// the job page asks for a waiting job every two seconds: the text is rendered
// once.
func TestRenderGateDetailsRendersEachTextOnce(t *testing.T) {
	slow := strings.Repeat("[a](", 16*1024)
	first := renderGateDetails(slow)
	start := time.Now()
	second := renderGateDetails(slow)
	if first != second {
		t.Fatal("the same details were rendered twice")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("cached render took %v", elapsed)
	}
	for i := range gateDetailsCacheSize + 1 {
		renderGateDetails(fmt.Sprintf("entry %d", i))
	}
	gateDetailsCache.Lock()
	size := len(gateDetailsCache.views)
	gateDetailsCache.Unlock()
	if size > gateDetailsCacheSize {
		t.Fatalf("cache holds %d views, want at most %d", size, gateDetailsCacheSize)
	}
}

func TestRenderGateDetailsBlankIsNil(t *testing.T) {
	if view := renderGateDetails(" \n\t"); view != nil {
		t.Fatalf("renderGateDetails(blank) = %+v, want nil", view)
	}
}

// BenchmarkRenderGateDetails renders details files at the 64 KiB limit the
// runner enforces: a long review, and input that is slow to parse. Polls of a
// waiting job's page reuse the first rendering.
func BenchmarkRenderGateDetails(b *testing.B) {
	review := strings.Repeat(reviewFixture, 64*1024/len(reviewFixture))
	for name, details := range map[string]string{
		"review":       review,
		"nested-links": strings.Repeat("[a](", 16*1024),
		"quotes":       strings.Repeat("> ", 32*1024),
	} {
		b.Run(name+"/first", func(b *testing.B) {
			b.SetBytes(int64(len(details)))
			for b.Loop() {
				renderGateMarkdown(details)
			}
		})
		b.Run(name+"/poll", func(b *testing.B) {
			renderGateDetails(details)
			for b.Loop() {
				renderGateDetails(details)
			}
		})
	}
}

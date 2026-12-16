package controlplane

import (
	"bytes"
	"crypto/sha256"
	"net/url"
	"strings"
	"sync"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// gateDetailsView is a gate's details file rendered for the job page: the
// text before the first level-two heading, then one section per such heading
// so a long review can be outlined and folded. Every HTML field is safe to
// insert as markup; Title is plain text.
type gateDetailsView struct {
	Intro    string               `json:"intro,omitempty"`
	Sections []gateDetailsSection `json:"sections,omitempty"`
}

type gateDetailsSection struct {
	Title string `json:"title"`
	HTML  string `json:"html"`
}

// gateMarkdown renders GitHub Flavored Markdown written by a pipeline step,
// which Machinist does not trust. Raw HTML is omitted (goldmark's default),
// links open only http, https and mailto targets, and images become links so
// that the page never fetches a URL the step chose. Single line breaks are
// kept, as a script writing "Label: value" lines expects.
var gateMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithRendererOptions(
		html.WithHardWraps(),
		renderer.WithNodeRenderers(util.Prioritized(safeLinkRenderer{}, 100)),
	),
)

// gateDetailsCacheSize bounds the rendered details kept in memory: a few
// dozen jobs waiting at once, each up to the 64 KiB the runner allows.
const gateDetailsCacheSize = 64

// gateDetailsCache keeps rendered details by the SHA-256 of their text. The
// job page asks for a waiting job every two seconds, and some 64 KiB inputs
// take goldmark over a second, so each text is rendered once. A view is never
// modified after it is stored.
var gateDetailsCache = struct {
	sync.Mutex
	views map[[sha256.Size]byte]*gateDetailsView
}{views: map[[sha256.Size]byte]*gateDetailsView{}}

// renderGateDetails splits details at its top-level "##" headings and renders
// each part, reusing an earlier rendering of the same text. It returns nil for
// blank details.
func renderGateDetails(details string) *gateDetailsView {
	if strings.TrimSpace(details) == "" {
		return nil
	}
	key := sha256.Sum256([]byte(details))
	gateDetailsCache.Lock()
	view, ok := gateDetailsCache.views[key]
	gateDetailsCache.Unlock()
	if ok {
		return view
	}
	view = renderGateMarkdown(details)
	gateDetailsCache.Lock()
	if len(gateDetailsCache.views) >= gateDetailsCacheSize {
		clear(gateDetailsCache.views)
	}
	gateDetailsCache.views[key] = view
	gateDetailsCache.Unlock()
	return view
}

func renderGateMarkdown(details string) *gateDetailsView {
	source := []byte(details)
	doc := gateMarkdown.Parser().Parse(text.NewReader(source))
	view := &gateDetailsView{}
	var intro, body bytes.Buffer
	current := -1
	flush := func() {
		if current >= 0 {
			view.Sections[current].HTML = body.String()
			body.Reset()
		}
	}
	for node := doc.FirstChild(); node != nil; node = node.NextSibling() {
		if heading, ok := node.(*ast.Heading); ok && heading.Level == 2 {
			flush()
			view.Sections = append(view.Sections, gateDetailsSection{Title: plainText(heading, source)})
			current = len(view.Sections) - 1
			continue
		}
		target := &intro
		if current >= 0 {
			target = &body
		}
		// Rendering a bytes.Buffer only fails on a renderer bug; keep what rendered.
		_ = gateMarkdown.Renderer().Render(target, source, node)
	}
	flush()
	view.Intro = intro.String()
	return view
}

// plainText is the visible text of an inline tree, such as a heading, with
// backslash escapes and character references decoded.
func plainText(node ast.Node, source []byte) string {
	var b strings.Builder
	_ = ast.Walk(node, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Text:
			value := n.Segment.Value(source)
			if !n.IsRaw() {
				value = util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(value)))
			}
			b.Write(value)
			if n.SoftLineBreak() || n.HardLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.String:
			b.Write(n.Value)
		case *ast.AutoLink:
			b.Write(n.Label(source))
		}
		return ast.WalkContinue, nil
	})
	return strings.TrimSpace(b.String())
}

// safeLinkRenderer replaces goldmark's link, autolink and image rendering.
type safeLinkRenderer struct{}

func (safeLinkRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindLink, renderLink)
	reg.Register(ast.KindAutoLink, renderAutoLink)
	reg.Register(ast.KindImage, renderImage)
}

// safeHref returns the escaped href for an http, https or mailto destination,
// or "" for anything else (javascript:, data:, relative paths, fragments).
func safeHref(destination []byte) string {
	parsed, err := url.Parse(strings.TrimSpace(string(destination)))
	if err != nil {
		return ""
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		if parsed.Host == "" {
			return ""
		}
	case "mailto":
		if parsed.Opaque == "" {
			return ""
		}
	default:
		return ""
	}
	// String percent-encodes what the URL syntax needs, keeping IPv6 brackets.
	return string(util.EscapeHTML([]byte(parsed.String())))
}

func openLink(w util.BufWriter, href string) {
	_, _ = w.WriteString(`<a href="` + href + `" target="_blank" rel="noopener noreferrer nofollow">`)
}

// renderLink keeps the label of a link with an unsafe destination as text.
func renderLink(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	href := safeHref(node.(*ast.Link).Destination)
	if href == "" {
		return ast.WalkContinue, nil
	}
	if entering {
		openLink(w, href)
	} else {
		_, _ = w.WriteString("</a>")
	}
	return ast.WalkContinue, nil
}

func renderAutoLink(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	link := node.(*ast.AutoLink)
	label := util.EscapeHTML(link.Label(source))
	destination := link.URL(source)
	if link.AutoLinkType == ast.AutoLinkEmail && !bytes.HasPrefix(bytes.ToLower(destination), []byte("mailto:")) {
		destination = append([]byte("mailto:"), destination...)
	}
	if href := safeHref(destination); href != "" {
		openLink(w, href)
		_, _ = w.Write(label)
		_, _ = w.WriteString("</a>")
	} else {
		_, _ = w.Write(label)
	}
	return ast.WalkSkipChildren, nil
}

// renderImage shows an image as a link to it, labelled with its alt text (or
// its URL when it has none), so viewing the gate never loads a remote URL.
func renderImage(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	image := node.(*ast.Image)
	label := plainText(image, source)
	if label == "" {
		label = string(image.Destination)
	}
	escaped := util.EscapeHTML([]byte(label))
	// Inside a link, the label alone keeps anchors from nesting.
	if href := safeHref(image.Destination); href != "" && !insideLink(node) {
		openLink(w, href)
		_, _ = w.Write(escaped)
		_, _ = w.WriteString("</a>")
	} else {
		_, _ = w.Write(escaped)
	}
	return ast.WalkSkipChildren, nil
}

func insideLink(node ast.Node) bool {
	for parent := node.Parent(); parent != nil; parent = parent.Parent() {
		if parent.Kind() == ast.KindLink {
			return true
		}
	}
	return false
}

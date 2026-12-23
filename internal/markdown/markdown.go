// Package markdown turns the answer of a model into HTML. The text is not
// trusted: it could have been steered by a web page or a file the model read.
// The result contains no raw HTML, no scripts, no inline styles and nothing
// that a browser would load by itself.
package markdown

import (
	"bytes"
	"errors"
	"html"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer"
	goldmarkhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/util"
)

// highlightTime limits the highlighting per answer. Hostile code can keep the
// regular expressions of a language busy for minutes. The rest stays plain.
const highlightTime = 2 * time.Second

// A few kilobytes of text must not become gigabytes. In a table every row gets
// as many cells as the header has, and a short reference can stand for a long
// address any number of times.
const (
	maxCells = 200_000
	maxLinks = 1 << 20 // bytes of all addresses
)

var formatter = chromahtml.New(chromahtml.WithClasses(true), chromahtml.PreventSurroundingPre(true))

// HTML renders the answer of a model.
func HTML(src string) (out string) {
	// The input decides what the parsers do. Should one of them give up, the
	// text still has to arrive and the program must go on.
	defer func() {
		if recover() != nil {
			out = Plain(src)
		}
	}()
	extensions := []goldmark.Extender{extension.Strikethrough, extension.Linkify, extension.TaskList}
	if cells(src) <= maxCells {
		// The default alignment uses inline styles, which the page forbids.
		extensions = append(extensions, extension.NewTable(extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute)))
	}
	md := goldmark.New(
		goldmark.WithExtensions(extensions...),
		goldmark.WithRendererOptions(
			goldmarkhtml.WithHardWraps(), // models do not wrap text, their line breaks are meant
			renderer.WithNodeRenderers(util.Prioritized(&safe{until: time.Now().Add(highlightTime)}, 1))),
	)
	var b bytes.Buffer
	if err := md.Convert([]byte(src), &b); err != nil {
		return Plain(src)
	}
	return b.String()
}

// cells is the most that the tables of src can have.
func cells(src string) int {
	lines, widest := 0, 0
	for l := range strings.Lines(src) {
		lines++
		widest = max(widest, strings.Count(l, "|"))
	}
	return lines * widest
}

// Plain keeps the text exactly as it is.
func Plain(src string) string {
	return "<p>" + strings.ReplaceAll(html.EscapeString(src), "\n", "<br>") + "</p>"
}

// CSS returns the colours of highlighted code for light and dark systems.
var CSS = sync.OnceValue(func() string {
	var b strings.Builder
	// Both sides are limited: a rule that only one style has must not leak.
	for _, s := range [][2]string{{"light", "github"}, {"dark", "github-dark"}} {
		b.WriteString("@media (prefers-color-scheme: " + s[0] + ") {\n")
		formatter.WriteCSS(&b, styles.Get(s[1]))
		b.WriteString("}\n")
	}
	return b.String()
})

// safe replaces the renderers for everything that could be dangerous.
type safe struct {
	until time.Time // no more highlighting after that
	links int       // bytes of all addresses so far
}

func (s *safe) RegisterFuncs(r renderer.NodeRendererFuncRegisterer) {
	r.Register(ast.KindFencedCodeBlock, s.code)
	r.Register(ast.KindCodeBlock, s.code)
	r.Register(ast.KindLink, s.link)
	r.Register(ast.KindAutoLink, s.autoLink)
	r.Register(ast.KindImage, s.image)
	r.Register(ast.KindHTMLBlock, rawBlock)
	r.Register(ast.KindRawHTML, rawInline)
	r.Register(ast.KindLinkReferenceDefinition, rawBlock) // often a list of sources
}

var breakRe = regexp.MustCompile(`(?i)&lt;br\s*/?&gt;`)

// raw shows HTML as text. Often it is none, like List<String>, and leaving it
// out would change the answer without a trace. Only line breaks are what they
// look like, because the cells of a table know no other way.
func raw(text string) string {
	return breakRe.ReplaceAllString(html.EscapeString(text), "<br>")
}

func rawInline(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		w.WriteString(raw(string(n.(*ast.RawHTML).Segments.Value(src))))
	}
	return ast.WalkSkipChildren, nil
}

func rawBlock(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		text := string(n.Lines().Value(src))
		if b, ok := n.(*ast.HTMLBlock); ok && b.HasClosure() {
			text += string(b.ClosureLine.Value(src))
		}
		w.WriteString("<p>" + strings.ReplaceAll(raw(strings.TrimSpace(text)), "\n", "<br>") + "</p>\n")
	}
	return ast.WalkSkipChildren, nil
}

func (s *safe) code(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	info := ""
	if f, ok := n.(*ast.FencedCodeBlock); ok && f.Info != nil {
		info = string(f.Info.Value(src))
	}
	// Finding a language by its name can take milliseconds, and there may be
	// thousands of blocks.
	var above string
	inTime := time.Now().Before(s.until)
	if inTime {
		above = lineAbove(n, src)
	}
	lang, file := Label(info, above)
	w.WriteString(`<pre class="chroma"`)
	if lang != "" {
		w.WriteString(` data-lang="` + html.EscapeString(lang) + `"`)
	}
	if file != "" {
		w.WriteString(` data-file="` + html.EscapeString(file) + `"`)
	}
	w.WriteString("><code>")
	var l chroma.Lexer
	if inTime {
		l = lexer(lang, file)
	}
	s.highlight(w, l, string(n.Lines().Value(src)))
	w.WriteString("</code></pre>\n")
	return ast.WalkSkipChildren, nil
}

func lineAbove(n ast.Node, src []byte) string {
	p := n.PreviousSibling()
	if p == nil || p.Kind() != ast.KindParagraph && p.Kind() != ast.KindTextBlock && p.Kind() != ast.KindHeading {
		return ""
	}
	if l := p.Lines().Len(); l > 0 {
		s := p.Lines().At(l - 1)
		return string(s.Value(src))
	}
	return ""
}

func (s *safe) highlight(w util.BufWriter, l chroma.Lexer, code string) {
	if l == nil {
		w.WriteString(html.EscapeString(code))
		return
	}
	if code != "" && !strings.HasSuffix(code, "\n") {
		code += "\n" // many languages only recognise complete lines
	}
	next, err := l.Tokenise(&chroma.TokeniseOptions{State: "root"}, code)
	if err != nil {
		w.WriteString(html.EscapeString(code))
		return
	}
	// Some languages get stuck in broken code and yield empty tokens forever.
	// chroma.Coalesce would wait for the end of them, so the merging is done here.
	var tokens []chroma.Token
	for t := next(); t != chroma.EOF && time.Now().Before(s.until); t = next() {
		if t.Type == chroma.Error { // shortened examples are normal, not wrong
			t.Type = chroma.Text
		}
		if last := len(tokens) - 1; last >= 0 && tokens[last].Type == t.Type && len(tokens[last].Value) < 8192 {
			tokens[last].Value += t.Value
		} else if t.Value != "" {
			tokens = append(tokens, t)
		}
	}
	rest, ok := strings.CutPrefix(code, chroma.Stringify(tokens...))
	if ok { // otherwise the language has changed the text
		formatter.Format(w, styles.Fallback, chroma.Literator(tokens...))
	}
	w.WriteString(html.EscapeString(rest))
}

// openLink starts a link if its target is harmless. A page that would run code
// or lead back into RigPool is not, so only these addresses are.
func openLink(w util.BufWriter, n ast.Node, url string) bool {
	if !linkable(n, url) {
		return false
	}
	w.WriteString(`<a href="`)
	w.Write(util.EscapeHTML(util.URLEscape([]byte(url), true)))
	w.WriteString(`" target="_blank" rel="noopener noreferrer nofollow">`)
	return true
}

func linkable(n ast.Node, url string) bool {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if p.Kind() == ast.KindLink || p.Kind() == ast.KindImage {
			return false // links cannot contain links
		}
	}
	url = strings.ToLower(url)
	return strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "mailto:")
}

// count adds an address. Beyond the limit the whole text is shown as it is.
func (s *safe) count(url string) error {
	if s.links += len(url); s.links > maxLinks {
		return errors.New("too many long links")
	}
	return nil
}

func (s *safe) link(w util.BufWriter, _ []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	url := string(n.(*ast.Link).Destination)
	if err := s.count(url); err != nil {
		return ast.WalkStop, err
	}
	if entering {
		openLink(w, n, url)
	} else if linkable(n, url) {
		w.WriteString("</a>")
	}
	return ast.WalkContinue, nil
}

func (s *safe) autoLink(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	a := n.(*ast.AutoLink)
	url := string(a.URL(src))
	if a.AutoLinkType == ast.AutoLinkEmail && !strings.HasPrefix(strings.ToLower(url), "mailto:") {
		url = "mailto:" + url
	}
	open := openLink(w, n, url)
	w.Write(util.EscapeHTML(a.Label(src)))
	if open {
		w.WriteString("</a>")
	}
	return ast.WalkContinue, nil
}

// image shows a link instead of the picture. Loading it would tell a foreign
// server about the chat, and its address could carry parts of it.
func (s *safe) image(w util.BufWriter, _ []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	url := string(n.(*ast.Image).Destination)
	if err := s.count(url); err != nil {
		return ast.WalkStop, err
	}
	if !entering {
		if linkable(n, url) {
			w.WriteString("</a>")
		}
		return ast.WalkContinue, nil
	}
	openLink(w, n, url)
	w.WriteString("Bild")
	if n.HasChildren() {
		w.WriteString(": ")
	}
	return ast.WalkContinue, nil
}

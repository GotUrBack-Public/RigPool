package markdown

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestLabel(t *testing.T) {
	for _, c := range []struct{ info, above, lang, file string }{
		{"", "", "", ""},
		{"python", "", "python", ""},
		{" c++ ", "", "c++", ""},
		{"js{1,3}", "", "js", ""},
		{"{.haskell .numberLines}", "", "haskell", ""},
		{"main.py", "", "", "main.py"},
		{"python main.py", "", "python", "main.py"},
		{"python:src/main.py", "", "python", "src/main.py"},
		{`tsx title="app/page.tsx" {3}`, "", "tsx", "app/page.tsx"},
		{"js filename='a.js'", "", "js", "a.js"},
		{"python", "**main.py**", "python", "main.py"},
		{"python", "### `src/main.py`:", "python", "src/main.py"},
		{"python", "2. **Datei: main.py**", "python", "main.py"},
		{"", "Dateiname: übung.py", "", "übung.py"},
		{"python", "__init__.py", "python", "__init__.py"},
		{"", "Dockerfile", "", "Dockerfile"},
		{"bash", ".env", "bash", ".env"},
		{"cpp", `C:\proj\main.cpp`, "cpp", `C:\proj\main.cpp`},
		{"python", "Lege `main.py` mit diesem Inhalt an:", "python", "main.py"},
		{"py", "Ändere **main.py** so (Zeile `3`):", "py", "main.py"},
		// Named in passing, but not what the block shows.
		{"bash", "Danach `package.json` prüfen und starten:", "bash", ""},
		{"python", "Aus `a.py` und `b.py` wird:", "python", ""},
		{"", "Ausgabe von `main.py`:", "", ""},
		{"js", "Beispiel für Node.js, z.B.:", "js", ""},
		{"python", "Mit Version 3.11:", "python", ""},
		{"<script>", "", "", ""},
		{"python", strings.Repeat("a", 200) + ".py", "python", ""},
	} {
		if lang, file := Label(c.info, c.above); lang != c.lang || file != c.file {
			t.Errorf("%q under %q: got %q %q, want %q %q", c.info, c.above, lang, file, c.lang, c.file)
		}
	}
}

func TestFormatting(t *testing.T) {
	got := HTML("# Titel\n\n`main.py`:\n\n```python\nprint(\"<b>\")\n```\n\n```unbekannt1\n<x>\n```\n\n    eingerückt <y>\n\n" +
		"| a | b |\n|--:|---|\n| 1 | 2 |\n\n- [x] fertig\n\neins\nzwei\n\n~~weg~~ https://example.com/?a=1&b=2")
	for _, want := range []string{
		"<h1>Titel</h1>",
		`<pre class="chroma" data-lang="python" data-file="main.py"><code><span class="nb">print</span>`,
		`&#34;&lt;b&gt;&#34;`,
		`<pre class="chroma" data-lang="unbekannt1"><code>&lt;x&gt;` + "\n</code></pre>",
		`<pre class="chroma"><code>eingerückt &lt;y&gt;`,
		`<td align="right">1</td>`,
		`type="checkbox"`,
		"<p>eins<br>\nzwei</p>",
		"<del>weg</del>",
		`<a href="https://example.com/?a=1&amp;b=2" target="_blank" rel="noopener noreferrer nofollow">`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
	if strings.Contains(got, "style=") {
		t.Errorf("the page forbids inline styles:\n%s", got)
	}
}

func TestCodeArrivesUnchanged(t *testing.T) {
	tags := regexp.MustCompile("<[^>]*>")
	for _, code := range []string{"", "a\n\n", "\tif x {\n\t}\n", "ünï\r\nx\n", "$ ls | grep 'x' && echo \"\\n\"\n", "\x00\n"} {
		for _, lang := range []string{"", "go", "python", "bash", "json", "html", "diff", "console", "php", "yaml"} {
			got := HTML("~~~" + lang + "\n" + code + "~~~")
			got = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&", "&#34;", `"`, "&#39;", "'").Replace(tags.ReplaceAllString(got, ""))
			if strings.TrimRight(got, "\r\n") != strings.TrimRight(code, "\r\n") {
				t.Errorf("%s: %q became %q", lang, code, got)
			}
		}
	}
}

// What looks like HTML is often just text, and nobody would see it missing.
func TestNothingDisappears(t *testing.T) {
	for src, want := range map[string]string{
		"Ersetze <name> durch deinen Namen.":                         "<p>Ersetze &lt;name&gt; durch deinen Namen.</p>\n",
		"Der Typ List<String> speichert Texte":                       "<p>Der Typ List&lt;String&gt; speichert Texte</p>\n",
		"|a|\n|-|\n|rot<br>grün<BR />blau|":                          "<td>rot<br>grün<br>blau</td>",
		"<details><summary>Mehr</summary>\nInhalt\n</details>":       "<p>&lt;details&gt;&lt;summary&gt;Mehr&lt;/summary&gt;<br>Inhalt<br>&lt;/details&gt;</p>\n",
		"<!-- eins\n\nzwei --> drei\nvier":                           "<p>&lt;!-- eins<br><br>zwei --&gt; drei</p>\n<p>vier</p>\n",
		"Quellen:\n\n[1]: https://a.example\n[2]: https://b.example": "<p>[1]: https://a.example</p>\n<p>[2]: https://b.example</p>\n",
	} {
		if got := HTML(src); !strings.Contains(got, want) {
			t.Errorf("%q: got\n%s\nwant\n%s", src, got, want)
		}
	}
}

// Code in which the highlighter gets stuck or needs very long.
func TestHighlightingEnds(t *testing.T) {
	for name, src := range map[string]string{
		"jsonata":   "```jsonata\n\"\n```",
		"jungle":    "```jungle\n<\n```",
		"squidconf": "```squidconf\na::;] a=a\n```",
		"ansible":   "```ansible\n" + strings.Repeat("'", 32000) + "\n```",
		"unknown":   strings.Repeat("`a.b` x\n```zz\na\n```\n", 2000),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			done := make(chan string, 1)
			go func() { done <- HTML(src) }()
			select {
			case got := <-done:
				if !strings.HasPrefix(got, "<p") {
					t.Error(got)
				}
			case <-time.After(5 * highlightTime):
				t.Error("still at it")
			}
		})
	}
}

func TestShortTextStaysShort(t *testing.T) {
	for name, src := range map[string]string{
		"table":      strings.Repeat("|", 2001) + "\n" + strings.Repeat("|-", 2000) + "|\n" + strings.Repeat(".\n", 3000),
		"references": "[a]: http://a.b/" + strings.Repeat("&", 12000) + "\n\n" + strings.Repeat("[a]", 4000),
		"images":     "[a]: http://a.b/" + strings.Repeat("&", 12000) + "\n\n" + strings.Repeat("![a]", 3000),
	} {
		if got := HTML(src); len(got) > 10*len(src) || !strings.Contains(got, src[:3]) {
			t.Errorf("%s: %d bytes became %d", name, len(src), len(got))
		}
	}
}

func TestHostileText(t *testing.T) {
	allowed := regexp.MustCompile(`^</?(p|a|br|h[1-6]|pre|code|span|em|strong|del|ul|ol|li|blockquote|table|thead|tbody|tr|t[hd]|hr|input)( [^<>]*)?/?>$`)
	attr := regexp.MustCompile(` ([a-z-]+)="([^"]*)"`)
	for _, src := range []string{
		"<script>alert(1)</script>", "a <img src=x onerror=alert(1)> b", "<svg/onload=alert(1)>", "<!-- --><b onclick=x>",
		"<style>*{}</style>", "<iframe src=//evil.example>", "<a href=javascript:alert(1)>x</a>", "<base href=//evil.example>",
		"[x](javascript:alert(1))", "[x](JaVaScRiPt:alert(1))", "[x](java\tscript:alert(1))", "[x](\x01javascript:alert(1))",
		"[x](&#106;avascript:alert(1))", "[x](data:text/html;base64,PHNjcmlwdD4=)", "[x](vbscript:x)", "[x](file:///etc/passwd)",
		"[x](/rigpool/chats)", "[x](//evil.example)", "[x](blob:x)", "<javascript:alert(1)>", "[x]: javascript:alert(1)\n[x]",
		`[x](https://a.example/"onmouseover="alert(1))`, `[x](https://a.example 'x" onclick="alert(1)')`, "[x](https://a.example/<b>)",
		"![x](https://evil.example/?q=geheim)", "![x](//evil.example/a.png)", "![x](data:image/svg+xml,<svg/onload=alert(1)>)",
		`![" onerror="alert(1)](https://evil.example)`, "![a ![b](http://c.example) [d](http://e.example)](http://f.example)",
		"[![x](http://a.example)](http://b.example)", "![](https://evil.example)",
		"```\"><script>alert(1)</script>\nx\n```", "```a data-x=\"</pre><script>\nx\n```", "```html\n</code></pre><script>alert(1)</script>\n```",
		"**x\"><script>.py**\n```python\nx\n```", "|a|\n|-|\n|<script>alert(1)</script>|", "# <script>alert(1)</script>",
		"https://a.example/\"><script>alert(1)</script>", "www.a.example/'onclick='x", "a@b.example\"onclick=\"x",
	} {
		got := HTML(src)
		links := 0
		for _, tag := range regexp.MustCompile("<[^>]*>?").FindAllString(got, -1) {
			if !allowed.MatchString(tag) {
				t.Errorf("%q: forbidden tag %q in %s", src, tag, got)
			}
			for _, a := range attr.FindAllStringSubmatch(tag, -1) {
				switch a[1] {
				case "class", "data-lang", "data-file", "align", "type", "checked", "disabled", "start":
				case "target", "rel":
				case "href":
					if !regexp.MustCompile("^(https?://|mailto:)").MatchString(a[2]) || !strings.Contains(tag, `rel="noopener noreferrer nofollow"`) || !strings.Contains(tag, `target="_blank"`) {
						t.Errorf("%q: dangerous link %s", src, tag)
					}
				default:
					t.Errorf("%q: forbidden attribute in %s", src, tag)
				}
			}
			switch {
			case strings.HasPrefix(tag, "<a"):
				if links++; links > 1 {
					t.Errorf("%q: link inside a link: %s", src, got)
				}
			case tag == "</a>":
				links--
			}
		}
		if links != 0 {
			t.Errorf("%q: link not closed: %s", src, got)
		}
	}
}

func TestStylesheet(t *testing.T) {
	css := CSS()
	light, dark, ok := strings.Cut(css, "@media (prefers-color-scheme: dark) {")
	if !ok || !strings.Contains(light, ".chroma .k") || !strings.Contains(dark, ".chroma .k") || strings.Count(css, "{") != strings.Count(css, "}") {
		t.Fatal(css)
	}
}

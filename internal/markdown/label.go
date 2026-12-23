package markdown

import (
	"regexp"
	"strings"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
)

const name = `(?:[A-Za-z]:)?(?:[\p{L}\p{N}_.@+~-]*[/\\])*(?:[\p{L}\p{N}_.@+~-]*\.[A-Za-z][A-Za-z0-9]{0,11}|Dockerfile|Makefile)`

var (
	nameRe = regexp.MustCompile(`^` + name + `$`)
	// aloneRe matches a line that is nothing but a file name, like
	// "### `main.py`" or "**Datei: main.py**".
	aloneRe = regexp.MustCompile("^[\\s#>*_`\\d.)-]*?(?:(?i:datei|dateiname|file|filename)\\s*:[\\s*_`]*)?(" + name + ")[\\s*_`:]*$")
	// markedRe matches words set in bold or as code.
	markedRe = regexp.MustCompile("[`*]+([^`*\\s]+)[`*]+")
	langRe   = regexp.MustCompile(`^[{.]*([\p{L}\p{N}_+#.-]{1,30})`)
)

const maxName = 100

func isName(s string) bool { return len(s) <= maxName && nameRe.MatchString(s) }

// Label finds out what a code block is called: its language, and the file if
// the info string of the fence or the line above it names one.
func Label(info, above string) (lang, file string) {
	first, rest, _ := strings.Cut(strings.TrimSpace(info), " ")
	if l, f, ok := strings.Cut(first, ":"); ok && isName(f) { // python:main.py
		first, file = l, f
	} else if isName(first) {
		first, file = "", first
	}
	if m := langRe.FindStringSubmatch(first); m != nil {
		lang = m[1]
	}
	if strings.HasPrefix(first, "{") { // {.python .numberLines}
		rest = ""
	}
	for _, f := range strings.Fields(rest) { // python main.py, python title="main.py"
		f = strings.Trim(f[strings.LastIndexByte(f, '=')+1:], `"'{}`)
		if file == "" && isName(f) {
			file = f
		}
	}
	if file == "" {
		file = nameIn(strings.TrimSpace(above), lang)
	}
	return lang, file
}

// nameIn looks for a file name in the line above a code block. In the middle
// of a sentence it only counts if it fits the language: a shell command under
// "`package.json` anpassen" does not show that file.
func nameIn(line, lang string) string {
	if m := aloneRe.FindStringSubmatch(line); m != nil && len(m[1]) <= maxName {
		return m[1]
	}
	found := ""
	for _, m := range markedRe.FindAllStringSubmatch(line, -1) {
		if isName(m[1]) && m[1] != found {
			if found != "" {
				return ""
			}
			found = m[1]
		}
	}
	if found == "" {
		return ""
	}
	a, b := lexer("", found), lexer(lang, "")
	if a == nil || b == nil || a.Config().Name != b.Config().Name {
		return ""
	}
	return found
}

func lexer(lang, file string) chroma.Lexer {
	if lang != "" {
		return lexers.Get(lang)
	}
	if file != "" {
		return lexers.Match(file)
	}
	return nil
}

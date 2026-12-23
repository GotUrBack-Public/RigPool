package chat

import (
	"cmp"
	"strings"

	"github.com/GotUrBack-Public/RigPool/internal/markdown"
)

// maxLine is how much of a line is kept. Fences and file names are shorter.
const maxLine = 500

// fence reads the answer as it streams in and tells prose from code blocks. It
// decides about a line as soon as that is possible, so a fence may arrive in
// any number of pieces.
type fence struct {
	line  []byte // the line so far
	above string // last line of prose that is not empty
	prose bool   // the current line is certainly prose

	// The open code block. mark is 0 outside of one.
	mark   byte
	width  int
	indent int
	quoted bool
	label  string
}

// add reports what the text is, every time anew: the runner may have shown
// something else in between.
func (f *fence) add(delta string, status func(Status, string)) {
	for {
		part, rest, complete := strings.Cut(delta, "\n")
		f.line = append(f.line, part[:min(len(part), maxLine-len(f.line))]...)
		f.look(complete, status)
		if !complete {
			return
		}
		f.line, f.prose, delta = f.line[:0], false, rest
	}
}

func (f *fence) look(complete bool, status func(Status, string)) {
	if f.prose && !complete {
		status(Writing, "")
		return
	}
	line := strings.TrimRight(string(f.line), "\r")
	if f.mark != 0 {
		if complete && len(f.line) < maxLine && f.closedBy(line) {
			f.mark, f.above = 0, ""
			return
		}
		status(Coding, f.label)
		return
	}
	text := skipContainers(line)
	if text == "" {
		return
	}
	if width := len(text) - len(strings.TrimLeft(text, text[:1])); text[0] == '`' || text[0] == '~' {
		info := text[width:]
		// Three backticks with more of them behind are inline code.
		opens := width >= 3 && (text[0] == '~' || !strings.Contains(info, "`"))
		if !complete && (opens || info == "") {
			return // the info string or the fence itself may go on
		}
		if opens {
			f.mark, f.width, f.indent = text[0], width, len(line)-len(text)
			f.quoted = strings.Contains(line[:f.indent], ">")
			lang, file := markdown.Label(info, f.above)
			f.label = cmp.Or(file, lang)
			status(Coding, f.label)
			return
		}
	}
	f.prose = true
	if complete {
		f.above = line
	}
	status(Writing, "")
}

func (f *fence) closedBy(line string) bool {
	blank := " \t"
	if f.quoted {
		blank += ">"
	}
	text := strings.TrimLeft(line, blank)
	// Code can contain fences of its own, further to the right or shorter.
	return len(line)-len(text) <= f.indent+3 && len(text) >= f.width &&
		strings.Trim(strings.TrimRight(text, " \t"), string(f.mark)) == ""
}

// skipContainers removes what may stand before a block: indentation, quote
// marks and list markers.
func skipContainers(line string) string {
	for {
		line = strings.TrimLeft(line, " \t>")
		rest := strings.TrimLeft(line, "0123456789")
		if len(rest) < 2 || rest[1] != ' ' {
			return line
		}
		if list := len(rest) == len(line) && strings.Contains("-*+", rest[:1]) ||
			len(rest) < len(line) && strings.Contains(".)", rest[:1]); !list {
			return line
		}
		line = rest[2:]
	}
}

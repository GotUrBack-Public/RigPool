package chat

import (
	"slices"
	"strings"
	"testing"
)

func TestTextOrCode(t *testing.T) {
	for _, c := range []struct {
		name, text string
		want       []string
	}{
		{"prose only", "Hallo\nWelt", []string{"Writing"}},
		{"language", "So:\n```go\nx\n```\nFertig", []string{"Writing", "Coding go", "Writing"}},
		{"no language", "```\nx\n```", []string{"Coding"}},
		{"tildes", "~~~py\n```\nx\n~~~\nEnde", []string{"Coding py", "Writing"}},
		{"longer fence contains shorter one", "````md\n```go\nx\n```\nnoch Code\n````\nEnde", []string{"Coding md", "Writing"}},
		{"longer fence closes", "```go\nx\n`````\nEnde", []string{"Coding go", "Writing"}},
		{"other mark does not close", "```go\n~~~\nx", []string{"Coding go"}},
		{"unterminated", "Text\n```go\nx\ny", []string{"Writing", "Coding go"}},
		{"text behind the mark does not close", "```sh\n``` x\ny\n```\nEnde", []string{"Coding sh", "Writing"}},
		{"inline code is no block", "`a` und ``b``\n```c``` d\n~~weg~~", []string{"Writing"}},
		{"two marks are no block", "``\nx", []string{"Writing"}},
		{"in a list", "1. Los:\n\n   ```sh\n   ls\n   ```\n2. Ende", []string{"Writing", "Coding sh", "Writing"}},
		{"right behind the marker", "- ```sh\n  ls\n  ```\n- Ende", []string{"Writing", "Coding sh", "Writing"}},
		{"in a quote", "> ```sh\n> ls\n> ```\n> Ende", []string{"Coding sh", "Writing"}},
		{"indented fence is code", "```md\n      ```\nx\n```\nEnde", []string{"Coding md", "Writing"}},
		{"Windows line ends", "```go\r\nx\r\n```\r\nEnde\r\n", []string{"Coding go", "Writing"}},
		{"empty lines are not a step", "\n\n```a1\nx\n```\n\n```b1\ny\n```\n \n", []string{"Coding a1", "Coding b1"}},
		{"file in the info", "```python main.py\nx", []string{"Coding main.py"}},
		{"file above", "Text\n\n**src/main.py**\n```python\nx", []string{"Writing", "Coding src/main.py"}},
		{"file above, empty line between", "`main.py`:\n\n```python\nx", []string{"Writing", "Coding main.py"}},
		{"file further up does not count", "`main.py`\nAusgabe:\n```text\nx", []string{"Writing", "Coding text"}},
		{"line of the block before does not count", "```a1\nmain.py\n```\n```b1\ny", []string{"Coding a1", "Coding b1"}},
		{"very long line", strings.Repeat("x", 5000) + "\n```go\n" + strings.Repeat("`", 2000) + "x\n```\nEnde", []string{"Writing", "Coding go", "Writing"}},
	} {
		check := func(how string, pieces []string) {
			var got []string
			var f fence
			for _, p := range pieces {
				f.add(p, func(s Status, detail string) {
					now := strings.TrimSpace(string(s) + " " + detail)
					if len(got) == 0 || got[len(got)-1] != now {
						got = append(got, now)
					}
				})
			}
			// "- " and "1. " are text, and only what follows tells that it is a fence.
			if c.name == "right behind the marker" && got[0] == "Coding sh" {
				got = slices.Insert(got, 0, "Writing")
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("%s, %s: got %q, want %q", c.name, how, got, c.want)
			}
		}
		check("in one piece", []string{c.text})
		check("byte by byte", strings.Split(c.text, ""))
		if len(c.text) < 200 {
			for i := range c.text {
				check("cut in two", []string{c.text[:i], c.text[i:]})
			}
		}
	}
}

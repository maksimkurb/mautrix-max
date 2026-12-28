package connector

import (
	"strings"
	"testing"

	"maunium.net/go/mautrix/event"

	"github.com/maksimkurb/mautrix-max/pkg/maxgo"
)

func TestToHTML(t *testing.T) {
	for _, test := range []struct {
		text     string
		elements []maxgo.Element
		want     string
	}{
		{"просто текст", nil, ""},
		{"👍 жирный", []maxgo.Element{{Type: "STRONG", From: 3, Length: 6}}, "👍 <strong>жирный</strong>"},
		{"abcd", []maxgo.Element{{Type: "STRONG", From: 0, Length: 3}, {Type: "EMPHASIZED", From: 1, Length: 3}},
			"<strong>a<em>bc</em></strong><em>d</em>"},
		{"<script>", []maxgo.Element{{Type: "STRONG", From: 0, Length: 8}}, "<strong>&lt;script&gt;</strong>"},
		{"link", []maxgo.Element{{Type: "LINK", From: 0, Length: 4, URL: `https://a.b/"><img>`}},
			`<a href="https://a.b/&#34;&gt;&lt;img&gt;">link</a>`},
		{"bad", []maxgo.Element{{Type: "LINK", From: 0, Length: 3, URL: "javascript:alert(1)"}}, ""},
		{"abc", []maxgo.Element{{Type: "STRONG", From: 1, Length: int(^uint(0) >> 1)}, {Type: "STRONG", From: -1, Length: 2}}, ""},
	} {
		if got := toHTML(test.text, test.elements); got != test.want {
			t.Errorf("%q: got %q, want %q", test.text, got, test.want)
		}
	}
}

func TestFromMatrix(t *testing.T) {
	text, elements := fromMatrix(&event.MessageEventContent{
		Body: "fallback", Format: event.FormatHTML,
		FormattedBody: "👍 <strong>a<em>b</em></strong> <a href=\"https://a.b\">c</a>\uE005",
	})
	want := []maxgo.Element{
		{Type: "EMPHASIZED", From: 4, Length: 1},
		{Type: "STRONG", From: 3, Length: 2},
		{Type: "LINK", From: 6, Length: 1, URL: "https://a.b"},
	}
	if text != "👍 ab c" || len(elements) != len(want) {
		t.Fatalf("got %q %+v", text, elements)
	}
	for i := range want {
		if elements[i] != want[i] {
			t.Errorf("element %d: got %+v, want %+v", i, elements[i], want[i])
		}
	}
}

func FuzzFormatting(f *testing.F) {
	f.Add("👍 a\nb", "STRONG", 1, 5, "https://a.b")
	f.Fuzz(func(_ *testing.T, text, elType string, from, length int, link string) {
		formatted := toHTML(text, []maxgo.Element{{Type: elType, From: from, Length: length, URL: link}, {Type: "LINK", Length: 1, URL: link}})
		fromMatrix(&event.MessageEventContent{Format: event.FormatHTML, FormattedBody: formatted})
	})
}

func TestCleanFileName(t *testing.T) {
	for name, want := range map[string]string{
		"отчёт.pdf": "отчёт.pdf", "../../etc/passwd": "passwd", `C:\a\b.txt`: "b.txt", "": "file", "..": "file",
		"a\u202egpj.exe": "agpj.exe", "a\r\nb": "ab",
	} {
		if got := cleanFileName(name); got != want {
			t.Errorf("%q: got %q, want %q", name, got, want)
		}
	}
}

func TestParseMaxLink(t *testing.T) {
	for link, want := range map[string]string{
		"max.ru/channel":                  "https://max.ru/channel",
		"https://max.ru/join/abc?x=1":     "https://max.ru/join/abc",
		"https://max.ru.evil.com/channel": "",
		"https://evil.com/max.ru":         "",
		"https://max.ru/":                 "",
	} {
		if got, _ := parseMaxLink(link); got != want {
			t.Errorf("%q: got %q, want %q", link, got, want)
		}
	}
}

func TestToHTMLSizeIsLimited(t *testing.T) {
	elements := make([]maxgo.Element, 8000)
	for i := range elements {
		elements[i] = maxgo.Element{Type: "STRONG", From: i % 2000, Length: 2000}
	}
	if size := len(toHTML(strings.Repeat("a", 4000), elements)); size > 1<<20 {
		t.Fatalf("output has %d bytes", size)
	}
}

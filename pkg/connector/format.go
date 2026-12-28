package connector

import (
	"context"
	"fmt"
	"html"
	"net/url"
	"slices"
	"strings"
	"unicode/utf16"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"

	"github.com/maksimkurb/mautrix-max/pkg/maxgo"
)

// The order also defines the nesting: tags that are listed first are the outer ones.
var elementTags = []struct{ element, open, close string }{
	{"QUOTE", "<blockquote>", "</blockquote>"},
	{"CODE", "<pre><code>", "</code></pre>"},
	{"LINK", "", "</a>"},
	{"HEADING", "<strong>", "</strong>"},
	{"STRONG", "<strong>", "</strong>"},
	{"EMPHASIZED", "<em>", "</em>"},
	{"ITALIC", "<em>", "</em>"},
	{"UNDERLINE", "<u>", "</u>"},
	{"STRIKETHROUGH", "<del>", "</del>"},
	{"MONOSPACED", "<code>", "</code>"},
}

const maxElements = 200

// safeLink returns the link if it may be shown to the user.
func safeLink(link string) string {
	parsed, err := url.Parse(link)
	if err != nil {
		return ""
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "mailto", "tel":
		return link
	case "":
		return "https://" + link
	default:
		return ""
	}
}

// toHTML converts formatted text from MAX. It returns an empty string if there's no formatting.
func toHTML(text string, elements []maxgo.Element) string {
	units := utf16.Encode([]rune(text))
	// Overlapping ranges are repeated in the output, so without a limit its size would be quadratic.
	elements = elements[:min(len(elements), maxElements)]
	type span struct {
		from, to, order int
		open, close     string
	}
	var spans []span
	bounds := []int{0, len(units)}
	for _, el := range elements {
		// Comparing this way can't overflow.
		if el.From < 0 || el.Length <= 0 || el.From >= len(units) || el.Length > len(units)-el.From {
			continue
		}
		for order, tag := range elementTags {
			if tag.element != el.Type {
				continue
			}
			open := tag.open
			if el.Type == "LINK" {
				link := safeLink(el.URL)
				if link == "" {
					break
				}
				open = fmt.Sprintf(`<a href="%s">`, html.EscapeString(link))
			}
			spans = append(spans, span{el.From, el.From + el.Length, order, open, tag.close})
			bounds = append(bounds, el.From, el.From+el.Length)
			break
		}
	}
	if len(spans) == 0 {
		return ""
	}
	slices.SortStableFunc(spans, func(a, b span) int { return a.order - b.order })
	slices.Sort(bounds)
	bounds = slices.Compact(bounds)

	// Ranges may overlap in any way, so the text is split into pieces that have the same set of tags.
	var out strings.Builder
	var active []span
	for i := 0; i+1 < len(bounds); i++ {
		var next []span
		for _, s := range spans {
			if s.from <= bounds[i] && s.to >= bounds[i+1] {
				next = append(next, s)
			}
		}
		common := 0
		for common < len(active) && common < len(next) && active[common] == next[common] {
			common++
		}
		for j := len(active) - 1; j >= common; j-- {
			out.WriteString(active[j].close)
		}
		for _, s := range next[common:] {
			out.WriteString(s.open)
		}
		active = next
		piece := html.EscapeString(string(utf16.Decode(units[bounds[i]:bounds[i+1]])))
		if !slices.ContainsFunc(active, func(s span) bool { return strings.HasPrefix(s.open, "<pre>") }) {
			piece = strings.ReplaceAll(piece, "\n", "<br>")
		}
		out.WriteString(piece)
	}
	for _, s := range slices.Backward(active) {
		out.WriteString(s.close)
	}
	return out.String()
}

// Formatting from Matrix is first marked with characters from the private use area and then turned into ranges.
const (
	markEnd   = '\uE000'
	markFirst = '\uE001'
)

func isMark(r rune) bool {
	return r >= '\uE000' && r <= '\uF8FF'
}

func stripMarks(text string) string {
	return strings.Map(func(r rune) rune {
		if isMark(r) {
			return -1
		}
		return r
	}, text)
}

// fromMatrix converts a Matrix message to text and formatting for MAX.
func fromMatrix(content *event.MessageEventContent) (string, []maxgo.Element) {
	if content.Format != event.FormatHTML || content.FormattedBody == "" {
		return content.Body, nil
	}
	var found []maxgo.Element
	mark := func(elType, link, text string) string {
		if text == "" || len(found) >= '\uF8FF'-markFirst {
			return text
		}
		found = append(found, maxgo.Element{Type: elType, URL: link})
		return string(rune(markFirst+len(found)-1)) + text + string(markEnd)
	}
	simple := func(elType string) format.TextConverter {
		return func(text string, _ format.Context) string { return mark(elType, "", text) }
	}
	parser := &format.HTMLParser{
		TabsToSpaces:           4,
		Newline:                "\n",
		HorizontalLine:         "\n---\n",
		PillConverter:          format.DefaultPillConverter,
		BoldConverter:          simple("STRONG"),
		ItalicConverter:        simple("EMPHASIZED"),
		UnderlineConverter:     simple("UNDERLINE"),
		StrikethroughConverter: simple("STRIKETHROUGH"),
		MonospaceConverter:     simple("MONOSPACED"),
		MonospaceBlockConverter: func(code, _ string, _ format.Context) string {
			return mark("CODE", "", strings.TrimSuffix(code, "\n"))
		},
		LinkConverter: func(text, href string, _ format.Context) string {
			if text == href || strings.TrimPrefix(href, "mailto:") == text {
				return text
			}
			return mark("LINK", href, text)
		},
	}
	marked := parser.Parse(stripMarks(content.FormattedBody), format.NewContext(context.TODO()))

	var out strings.Builder
	var open []int
	var elements []maxgo.Element
	pos := 0
	for _, r := range marked {
		switch {
		case r == markEnd && len(open) > 0:
			el := found[open[len(open)-1]]
			open = open[:len(open)-1]
			if el.Length = pos - el.From; el.Length > 0 {
				elements = append(elements, el)
			}
		case isMark(r):
			if i := int(r - markFirst); i >= 0 && i < len(found) {
				found[i].From = pos
				open = append(open, i)
			}
		default:
			out.WriteRune(r)
			pos += utf16.RuneLen(r)
		}
	}
	return out.String(), elements
}

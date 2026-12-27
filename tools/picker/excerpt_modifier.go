package picker

import (
	"errors"
	"strings"
	"unicode"

	"github.com/spf13/cast"
	"golang.org/x/net/html"
)

func init() {
	Modifiers["excerpt"] = func(args ...string) (Modifier, error) {
		return newExcerptModifier(args...)
	}
}

var excludeTags = map[string]struct{}{
	"head": {}, "style": {}, "script": {}, "iframe": {}, "embed": {}, "applet": {}, "object": {},
	"svg": {}, "img": {}, "picture": {}, "dialog": {}, "template": {}, "button": {}, "form": {},
	"textarea": {}, "input": {}, "select": {}, "option": {},
}

var inlineTags = map[string]struct{}{
	"a": {}, "abbr": {}, "acronym": {}, "b": {}, "bdo": {}, "big": {}, "br": {}, "button": {},
	"cite": {}, "code": {}, "em": {}, "i": {}, "label": {}, "q": {}, "small": {}, "span": {},
	"strong": {}, "strike": {}, "sub": {}, "sup": {}, "time": {},
}

var _ Modifier = (*excerptModifier)(nil)

type excerptModifier struct {
	max          int  // approximate max excerpt length
	withEllipsis bool // if enabled will add ellipsis when the plain text length > max
}

// newExcerptModifier validates the specified raw string arguments and
// initializes a new excerptModifier.
//
// This method is usually invoked in initModifer().
func newExcerptModifier(args ...string) (*excerptModifier, error) {
	totalArgs := len(args)

	if totalArgs == 0 {
		return nil, errors.New("max argument is required - expected (max, withEllipsis?)")
	}

	if totalArgs > 2 {
		return nil, errors.New("too many arguments - expected (max, withEllipsis?)")
	}

	max := cast.ToInt(args[0])
	if max == 0 {
		return nil, errors.New("max argument must be > 0")
	}

	var withEllipsis bool
	if totalArgs > 1 {
		withEllipsis = cast.ToBool(args[1])
	}

	return &excerptModifier{max, withEllipsis}, nil
}

func appendCollapsedWhitespace(builder *strings.Builder, s string, hasPrevSpace bool) bool {
	inSpace := hasPrevSpace
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				builder.WriteByte(' ')
				inSpace = true
			}
		} else {
			builder.WriteRune(r)
			inSpace = false
		}
	}
	return inSpace
}

// Modify implements the [Modifier.Modify] interface method.
//
// It returns a plain text excerpt/short-description from a formatted
// html string (non-string values are kept untouched).
func (m *excerptModifier) Modify(value any) (any, error) {
	strValue, ok := value.(string)
	if !ok {
		// not a string -> return as it is without applying the modifier
		// (we don't throw an error because the modifier could be applied for a missing expand field)
		return value, nil
	}

	var result string

	// fast path for plain text without HTML tags or entities
	if !strings.ContainsAny(strValue, "<&") {
		var builder strings.Builder
		builder.Grow(min(len(strValue), m.max+4))
		appendCollapsedWhitespace(&builder, strValue, true)
		result = strings.TrimSpace(builder.String())
	} else {
		var builder strings.Builder

		doc, err := html.Parse(strings.NewReader(strValue))
		if err != nil {
			return "", err
		}

		var hasPrevSpace bool

		// for all node types and more details check
		// https://pkg.go.dev/golang.org/x/net/html#Parse
		var stripTags func(*html.Node)
		stripTags = func(n *html.Node) {
			switch n.Type {
			case html.TextNode:
				hasPrevSpace = appendCollapsedWhitespace(&builder, n.Data, hasPrevSpace)
			}

			// excerpt max has been reached => no need to further iterate
			// (+2 for the extra whitespace suffix/prefix that will be trimmed later)
			if builder.Len() > m.max+2 {
				return
			}

			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode {
					if _, excluded := excludeTags[c.Data]; excluded {
						continue
					}
					_, isInline := inlineTags[c.Data]
					isBlock := !isInline

					if isBlock && !hasPrevSpace {
						builder.WriteByte(' ')
						hasPrevSpace = true
					}

					stripTags(c)

					if isBlock && !hasPrevSpace {
						builder.WriteByte(' ')
						hasPrevSpace = true
					}
				} else {
					stripTags(c)
				}
			}
		}
		stripTags(doc)

		result = strings.TrimSpace(builder.String())
	}

	if len(result) > m.max {
		// note: casted to []rune to properly account for multi-byte chars
		runes := []rune(result)
		if len(runes) > m.max {
			result = string(runes[:m.max])
			result = strings.TrimSpace(result)
			if m.withEllipsis {
				result += "..."
			}
		}
	}

	return result, nil
}

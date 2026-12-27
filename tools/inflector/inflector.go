package inflector

import (
	"regexp"
	"strings"
	"unicode"
)

// UcFirst converts the first character of a string into uppercase.
func UcFirst(str string) string {
	if str == "" {
		return ""
	}

	s := []rune(str)

	return string(unicode.ToUpper(s[0])) + string(s[1:])
}

// Columnify strips invalid db identifier characters.
func Columnify(str string) string {
	for i := 0; i < len(str); i++ {
		if !isColumnifyChar(str[i]) {
			buf := make([]byte, i, len(str))
			copy(buf, str[:i])
			for j := i + 1; j < len(str); j++ {
				if isColumnifyChar(str[j]) {
					buf = append(buf, str[j])
				}
			}
			return string(buf)
		}
	}
	return str
}

func isColumnifyChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '.' || b == '*' || b == '-' || b == '@' || b == '#'
}

// Sentenize converts and normalizes string into a sentence.
func Sentenize(str string) string {
	str = strings.TrimSpace(str)
	if str == "" {
		return ""
	}

	str = UcFirst(str)

	lastChar := str[len(str)-1:]
	if lastChar != "." && lastChar != "?" && lastChar != "!" {
		return str + "."
	}

	return str
}

// Sanitize sanitizes `str` by removing all characters satisfying `removePattern`.
// Returns an error if the pattern is not valid regex string.
func Sanitize(str string, removePattern string) (string, error) {
	exp, err := regexp.Compile(removePattern)
	if err != nil {
		return "", err
	}

	return exp.ReplaceAllString(str, ""), nil
}

// Snakecase removes all non word characters and converts any english text into a snakecase.
// "ABBREVIATIONS" are preserved, eg. "myTestDB" will become "my_test_db".
func Snakecase(str string) string {
	if str == "" {
		return ""
	}

	// fast path: already valid lowercase snakecase (e.g. "x_org_id")
	alreadyClean := true
	prevUnderscore := true
	for i := 0; i < len(str); i++ {
		b := str[i]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
			prevUnderscore = false
			continue
		}
		if b == '_' && !prevUnderscore && i+1 < len(str) {
			prevUnderscore = true
			continue
		}
		alreadyClean = false
		break
	}
	if alreadyClean && !prevUnderscore {
		return str
	}

	var stackBuf [64]byte
	var buf []byte
	if len(str)*2 <= len(stackBuf) {
		buf = stackBuf[:0]
	} else {
		buf = make([]byte, 0, len(str)+4)
	}

	inWord := false
	prevUpper := false
	for i := 0; i < len(str); i++ {
		b := str[i]
		isUpper := b >= 'A' && b <= 'Z'
		isLower := b >= 'a' && b <= 'z'
		isDigit := b >= '0' && b <= '9'
		if !isUpper && !isLower && !isDigit {
			inWord = false
			prevUpper = false
			continue
		}

		if !inWord {
			if len(buf) > 0 {
				buf = append(buf, '_')
			}
			inWord = true
		} else if isUpper && !prevUpper {
			buf = append(buf, '_')
		}

		if isUpper {
			buf = append(buf, b+('a'-'A'))
		} else {
			buf = append(buf, b)
		}
		prevUpper = isUpper
	}

	return string(buf)
}

// Camelize converts the provided string to its "CamelCased" version
// (non alphanumeric characters are removed).
//
// For example:
//
//	inflector.Camelize("send_email") // "SendEmail"
func Camelize(str string) string {
	var result strings.Builder

	var isPrevSpecial bool

	for _, c := range str {
		if !unicode.IsLetter(c) && !unicode.IsNumber(c) {
			isPrevSpecial = true
			continue
		}

		if isPrevSpecial || result.Len() == 0 {
			isPrevSpecial = false
			result.WriteRune(unicode.ToUpper(c))
		} else {
			result.WriteRune(c)
		}
	}

	return result.String()
}

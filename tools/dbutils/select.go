package dbutils

// AliasOrIdentifier returns the alias from a column or table identifier.
// Returns the identifier unmodified if no alias was found.
//
// Equivalent to matching `(?i:\s+as\s+|\s+)([\w\-_\.]+)$` without regex overhead.
func AliasOrIdentifier(columnOrTableIdentifier string) string {
	n := len(columnOrTableIdentifier)
	if n == 0 {
		return columnOrTableIdentifier
	}

	i := n - 1
	for i >= 0 && isAliasIdentByte(columnOrTableIdentifier[i]) {
		i--
	}

	// must have matched at least one identifier byte and be preceded by ASCII whitespace
	if i == n-1 || i < 0 || !isASCIIWhitespace(columnOrTableIdentifier[i]) {
		return columnOrTableIdentifier
	}

	return columnOrTableIdentifier[i+1:]
}

func isAliasIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '-' || b == '.'
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
}

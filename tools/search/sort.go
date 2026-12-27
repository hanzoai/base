package search

import (
	"fmt"
	"strings"
)

const (
	randomSortKey string = "@random"
	rowidSortKey  string = "@rowid"
)

// sort field directions
const (
	SortAsc  string = "ASC"
	SortDesc string = "DESC"
)

// SortField defines a single search sort field.
type SortField struct {
	Name      string `json:"name"`
	Direction string `json:"direction"`
}

// BuildExpr resolves the sort field into a valid db sort expression.
func (s *SortField) BuildExpr(fieldResolver FieldResolver) (string, error) {
	// special case for random sort
	if s.Name == randomSortKey {
		return "RANDOM()", nil
	}

	// special case for the engine's insertion-order column, where it has one
	if s.Name == rowidSortKey {
		if row := fieldResolver.Dialect().Row(); row != "" {
			return fmt.Sprintf("[[%s]] %s", row, s.Direction), nil
		}
	}

	result, err := fieldResolver.Resolve(s.Name)

	// invalidate empty fields and non-column identifiers
	if err != nil || len(result.Params) > 0 || result.Identifier == "" || strings.ToLower(result.Identifier) == "null" {
		return "", fmt.Errorf("invalid sort field %q", s.Name)
	}

	return result.Identifier + " " + s.Direction, nil
}

// ParseSortFromString parses the provided string expression
// into a slice of SortFields.
//
// Example:
//
//	fields := search.ParseSortFromString("-name,+created")
func ParseSortFromString(str string) (fields []SortField) {
	fields = make([]SortField, 0, strings.Count(str, ",")+1)

	for {
		var field string
		idx := strings.IndexByte(str, ',')
		if idx < 0 {
			field = str
		} else {
			field = str[:idx]
		}

		// trim whitespaces
		field = strings.TrimSpace(field)
		if strings.HasPrefix(field, "-") {
			fields = append(fields, SortField{field[1:], SortDesc})
		} else if strings.HasPrefix(field, "+") {
			fields = append(fields, SortField{field[1:], SortAsc})
		} else {
			fields = append(fields, SortField{field, SortAsc})
		}

		if idx < 0 {
			break
		}
		str = str[idx+1:]
	}

	return
}

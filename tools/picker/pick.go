package picker

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"

	"hanzo.ai/base/tools/search"
	"hanzo.ai/base/tools/tokenizer"
)

type pickNode struct {
	children    map[string]*pickNode
	hasWildcard bool
	wildcardMod Modifier
	leaf        bool
	mod         Modifier
}

var (
	parsedFieldsCache      sync.Map
	parsedFieldsCacheCount atomic.Int64
)

// Pick converts data into a []any, map[string]any, etc. (using json marshal->unmarshal)
// containing only the fields from the parsed rawFields expression.
//
// rawFields is a comma separated string of the fields to include.
// Nested fields should be listed with dot-notation.
// Fields value modifiers are also supported using the `:modifier(args)` format (see Modifiers).
//
// Example:
//
//	data := map[string]any{"a": 1, "b": 2, "c": map[string]any{"c1": 11, "c2": 22}}
//	Pick(data, "a,c.c1") // map[string]any{"a": 1, "c": map[string]any{"c1": 11}}
func Pick(data any, rawFields string) (any, error) {
	parsedFields, err := parseFieldsTree(rawFields)
	if err != nil {
		return nil, err
	}

	// marshalize the provided data to ensure that the related json.Marshaler
	// implementations are invoked, and then convert it back to a plain
	// json value that we can further operate on.
	//
	// @todo research other approaches to avoid the double serialization
	// ---
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}

	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, err
	}
	// ---

	// special cases to preserve the same fields format when used with single item or search results data.
	var isSearchResult bool
	switch data.(type) {
	case search.Result, *search.Result:
		isSearchResult = true
	}

	if isSearchResult {
		if decodedMap, ok := decoded.(map[string]any); ok {
			if err := pickParsedFields(decodedMap["items"], parsedFields); err != nil {
				return nil, err
			}
		}
	} else {
		if err := pickParsedFields(decoded, parsedFields); err != nil {
			return nil, err
		}
	}

	return decoded, nil
}

func parseFieldsTree(rawFields string) (*pickNode, error) {
	if cached, ok := parsedFieldsCache.Load(rawFields); ok {
		return cached.(*pickNode), nil
	}

	t := tokenizer.NewFromString(rawFields)

	fields, err := t.ScanAll()
	if err != nil {
		return nil, err
	}

	root := &pickNode{}

	for _, f := range fields {
		trimmed := strings.TrimSpace(f)
		path, rawMod, hasMod := strings.Cut(trimmed, ":")

		var mod Modifier
		if hasMod {
			mod, err = initModifer(rawMod)
			if err != nil {
				return nil, err
			}
		}

		curr := root
		rest := path
		for {
			seg, next, hasDot := strings.Cut(rest, ".")
			if !hasDot {
				if seg == "*" {
					curr.hasWildcard = true
					curr.wildcardMod = mod
				} else {
					if curr.children == nil {
						curr.children = make(map[string]*pickNode, 4)
					}
					child := curr.children[seg]
					if child == nil {
						child = &pickNode{}
						curr.children[seg] = child
					}
					child.leaf = true
					child.mod = mod
				}
				break
			}

			if curr.children == nil {
				curr.children = make(map[string]*pickNode, 4)
			}
			child := curr.children[seg]
			if child == nil {
				child = &pickNode{}
				curr.children[seg] = child
			}
			curr = child
			rest = next
		}
	}

	if parsedFieldsCacheCount.Load() < 500 {
		if _, loaded := parsedFieldsCache.LoadOrStore(rawFields, root); !loaded {
			parsedFieldsCacheCount.Add(1)
		}
	}

	return root, nil
}

func pickParsedFields(data any, node *pickNode) error {
	if node == nil || (len(node.children) == 0 && !node.hasWildcard) {
		return nil // nothing to pick
	}
	if len(node.children) == 0 && node.hasWildcard && node.wildcardMod == nil {
		return nil // wildcard without modifier keeps everything untouched
	}

	switch v := data.(type) {
	case map[string]any:
		return pickMapFields(v, node)
	case []map[string]any:
		for _, item := range v {
			if err := pickMapFields(item, node); err != nil {
				return err
			}
		}
	case []any:
		if len(v) == 0 {
			return nil // nothing to pick
		}

		if _, ok := v[0].(map[string]any); !ok {
			return nil // for now ignore non-map values
		}

		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if err := pickMapFields(m, node); err != nil {
					return nil
				}
			}
		}
	}

	return nil
}

func pickMapFields(data map[string]any, node *pickNode) error {
	for k, val := range data {
		child := node.children[k]
		if child == nil {
			if !node.hasWildcard {
				delete(data, k)
				continue
			}
			if node.wildcardMod != nil {
				modified, err := node.wildcardMod.Modify(val)
				if err != nil {
					return err
				}
				data[k] = modified
			}
			continue
		}

		if child.leaf {
			if child.mod != nil {
				modified, err := child.mod.Modify(val)
				if err != nil {
					return err
				}
				data[k] = modified
			}
			continue
		}

		if err := pickParsedFields(val, child); err != nil {
			return err
		}
	}

	return nil
}

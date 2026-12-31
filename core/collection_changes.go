package core

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/spf13/cast"
)

// CollectionChanges sorts import documents into those that add a collection and
// those that describe one app already has, and reports what each of the latter
// would change in it: a rule, an index or an option by its name, a field as
// `field "x"` (different or new) or `field "x" dropped`. A collection a
// document describes exactly as it is appears in neither result.
//
// A document that states no `fields` drops none. One that states them lists the
// collection's fields; only Base's system fields may be left out.
//
// Ask it inside the transaction that imports, so the answer is about the
// collections the import writes.
func CollectionChanges(app App, docs []map[string]any) (added []map[string]any, changed map[string][]string, err error) {
	changed = map[string][]string{}

	for _, doc := range docs {
		have, err := importTarget(app, doc)
		if err != nil {
			return nil, nil, err
		}
		if have == nil {
			added = append(added, doc)
			continue
		}

		// a second copy to lay the document over
		want, err := app.FindCollectionByNameOrId(have.Id)
		if err != nil {
			return nil, nil, err
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal(raw, want); err != nil {
			return nil, nil, fmt.Errorf("collection %q: %w", have.Name, err)
		}

		diff, err := collectionDiff(have, want, doc["fields"] != nil)
		if err != nil {
			return nil, nil, err
		}
		if len(diff) > 0 {
			changed[have.Name] = append(changed[have.Name], diff...)
		}
	}

	return added, changed, nil
}

// importTarget is the collection an import document describes, nil when app has
// none: the one with its id, else the one with its name.
func importTarget(app App, doc map[string]any) (*Collection, error) {
	for _, identifier := range []string{cast.ToString(doc["id"]), cast.ToString(doc["name"])} {
		if identifier == "" {
			continue
		}
		c, err := app.FindCollectionByNameOrId(identifier)
		if err == nil {
			return c, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return nil, nil
}

func collectionDiff(have, want *Collection, statesFields bool) ([]string, error) {
	a, err := jsonObject(have)
	if err != nil {
		return nil, err
	}
	b, err := jsonObject(want)
	if err != nil {
		return nil, err
	}
	for _, skip := range []string{"created", "updated", "fields"} {
		delete(a, skip)
		delete(b, skip)
	}

	var diff []string
	for k, v := range a {
		if !reflect.DeepEqual(v, b[k]) {
			diff = append(diff, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			diff = append(diff, k)
		}
	}

	if statesFields {
		fields, err := fieldsDiff(have, want)
		if err != nil {
			return nil, err
		}
		diff = append(diff, fields...)
	}

	slices.Sort(diff)
	return diff, nil
}

// fieldsDiff compares two field lists by name. Ids are left out: the import
// keeps a field's id when a document gives another for the same name.
func fieldsDiff(have, want *Collection) ([]string, error) {
	var diff []string

	for _, w := range want.Fields {
		h := have.Fields.GetByName(w.GetName())
		if h == nil {
			diff = append(diff, fmt.Sprintf("field %q", w.GetName()))
			continue
		}
		a, err := jsonObject(h)
		if err != nil {
			return nil, err
		}
		b, err := jsonObject(w)
		if err != nil {
			return nil, err
		}
		delete(a, "id")
		delete(b, "id")
		a["type"], b["type"] = h.Type(), w.Type()
		if !reflect.DeepEqual(a, b) {
			diff = append(diff, fmt.Sprintf("field %q", w.GetName()))
		}
	}

	for _, h := range have.Fields {
		if !h.GetSystem() && !slices.ContainsFunc(want.Fields, func(w Field) bool { return strings.EqualFold(w.GetName(), h.GetName()) }) {
			diff = append(diff, fmt.Sprintf("field %q dropped", h.GetName()))
		}
	}

	return diff, nil
}

func jsonObject(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

package core_test

import (
	"context"
	"testing"

	"hanzo.ai/base/core"
	"hanzo.ai/base/tests"
	"hanzo.ai/base/tools/types"
)

// JSON is stored as written, so an object naming a field twice is refused: a
// rule reads the first and a client the last.
func TestJSONFieldRefusesANameSaidTwice(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	field := &core.JSONField{Name: "data"}
	record := core.NewRecord(core.NewBaseCollection("x"))
	for raw, ok := range map[string]bool{
		`{"actor":"a"}`:                 true,
		`[{"actor":"a"},{"actor":"b"}]`: true,
		`{"a":{"actor":1},"actor":2}`:   true,
		`{"actor":"a","actor":"b"}`:     false,
		`{"a":[{"b":1,"b":2}]}`:         false,
		`{"actor":1,"\u0061ctor":2}`:    false,
	} {
		record.SetRaw("data", types.JSONRaw(raw))
		if err := field.ValidateValue(context.Background(), app, record); (err == nil) != ok {
			t.Errorf("%s: %v, want accepted=%v", raw, err, ok)
		}
	}
}

package core

import "errors"

// ErrAppendOnly is the refusal to remove records from a collection marked
// append-only.
var ErrAppendOnly = errors.New("the collection is append-only: its records are never removed")

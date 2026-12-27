package hook

import "testing"

func BenchmarkHookTrigger_ZeroHandlers_OneOff(b *testing.B) {
	h := &Hook[*Event]{}
	action := func(e *Event) error { return nil }
	ev := &Event{}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := h.Trigger(ev, action); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHookTrigger_5Handlers_OneOff(b *testing.B) {
	h := &Hook[*Event]{}
	for range 5 {
		h.BindFunc(func(e *Event) error {
			return e.Next()
		})
	}
	action := func(e *Event) error { return nil }
	ev := &Event{}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := h.Trigger(ev, action); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHookTrigger_Parallel(b *testing.B) {
	h := &Hook[*Event]{}
	for range 5 {
		h.BindFunc(func(e *Event) error {
			return e.Next()
		})
	}
	action := func(e *Event) error { return nil }

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		ev := &Event{}
		for pb.Next() {
			if err := h.Trigger(ev, action); err != nil {
				b.Fatal(err)
			}
		}
	})
}

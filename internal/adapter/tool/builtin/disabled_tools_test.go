package builtin

import "testing"

func TestRegistryDisableAndUnregisterCaseInsensitive(t *testing.T) {
	r := Default()
	if _, ok := r.Get("todowrite"); !ok {
		t.Fatal("setup: todowrite must be in Default()")
	}
	if _, ok := r.Get("websearch"); !ok {
		t.Fatal("setup: websearch must be in Default()")
	}

	r.Disable([]string{"TodoWrite", "  WEBSEARCH  ", "", "nonexistent_tool"})

	for _, gone := range []string{"todowrite", "websearch"} {
		if _, ok := r.Get(gone); ok {
			t.Errorf("%q must not be retrievable after Disable", gone)
		}
		for _, tool := range r.List() {
			if tool.Name() == gone {
				t.Errorf("%q must not appear in List() after Disable", gone)
			}
		}
	}
	if _, ok := r.Get("read"); !ok {
		t.Error("unrelated built-in tool read should remain registered")
	}
	if !KnownNames()["todowrite"] {
		t.Error("KnownNames should still recognise todowrite")
	}
}

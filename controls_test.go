package main

import (
	"errors"
	"testing"
)

// Only Tau's code says a worker is too old; its wording doesn't.
func TestListNote(t *testing.T) {
	const old = "This Tau worker can't report plugins yet. Update Tau and restart the instance."
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"worker too old", tauError{"unknown_command", "unknown command type: get_plugins"}, old},
		{"session without plugins", tauError{"not_supported", "this session doesn't support plugins"}, "this session doesn't support plugins"},
		{"other failure that mentions support", tauError{"error", `server "docs": legacy SSE transport is not supported`}, ""},
		{"plain error", errors.New("unknown command"), ""},
		{"no error", nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := listNote(test.err, old); got != test.want {
				t.Errorf("listNote = %q, want %q", got, test.want)
			}
		})
	}
}

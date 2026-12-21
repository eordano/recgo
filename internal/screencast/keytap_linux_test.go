package screencast

import "testing"

func TestKeyFilterCountsTypingNotShortcuts(t *testing.T) {
	const keyA, keyC = 30, 46
	down := func(code uint16) inputEvent { return inputEvent{Type: evKey, Code: code, Value: 1} }
	up := func(code uint16) inputEvent { return inputEvent{Type: evKey, Code: code, Value: 0} }
	steps := []struct {
		name string
		ev   inputEvent
		want bool
	}{
		{"a letter", down(keyA), true},
		{"its release", up(keyA), false},
		{"auto-repeat", inputEvent{Type: evKey, Code: keyA, Value: 2}, false},
		{"shift alone", down(keyLeftShift), false},
		{"a capital", down(keyA), true},
		{"shift up", up(keyLeftShift), false},
		{"ctrl down", down(keyLeftCtrl), false},
		{"ctrl+c", down(keyC), false},
		{"ctrl up", up(keyLeftCtrl), false},
		{"after the shortcut", down(keyC), true},
		{"altgr picks a character", down(keyRightAlt), false},
		{"altgr+a", down(keyA), true},
		{"a mouse button", down(btnLeft), false},
		{"a non-key event", inputEvent{Type: 2, Code: keyA, Value: 1}, false},
	}
	var f keyFilter
	for _, s := range steps {
		if got := f.typed(s.ev); got != s.want {
			t.Errorf("%s: typed = %v, want %v", s.name, got, s.want)
		}
	}
}

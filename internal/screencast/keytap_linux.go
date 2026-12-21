package screencast

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/eordano/recgo/internal/logging"
)

// Key codes from linux/input-event-codes.h. Keyboard keys sit below
// BTN_MISC (0x100); everything from there up is a button.
const (
	keyLeftCtrl   = 29
	keyLeftShift  = 42
	keyRightShift = 54
	keyLeftAlt    = 56
	keyRightCtrl  = 97
	keyRightAlt   = 100
	keyLeftMeta   = 125
	keyRightMeta  = 126
	btnMisc       = 0x100
)

// keyFilter decides which key events are typing. It keeps which of Ctrl,
// Alt and Meta are down and nothing else: the code of a counted key is
// dropped here and never leaves this file.
type keyFilter struct {
	held map[uint16]bool
}

// typed reports a key going down that is neither a modifier nor part of a
// shortcut (Ctrl, Alt or Meta held). Auto-repeat does not count.
func (k *keyFilter) typed(ev inputEvent) bool {
	if ev.Type != evKey || ev.Code >= btnMisc {
		return false
	}
	switch ev.Code {
	case keyLeftCtrl, keyRightCtrl, keyLeftAlt, keyLeftMeta, keyRightMeta:
		if k.held == nil {
			k.held = map[uint16]bool{}
		}
		if ev.Value == 0 {
			delete(k.held, ev.Code)
		} else {
			k.held[ev.Code] = true
		}
		return false
	case keyLeftShift, keyRightShift, keyRightAlt:
		// Shift and AltGr pick a character; they are not shortcuts.
		return false
	}
	return ev.Value == 1 && len(k.held) == 0
}

// keyboardDevices resolves the *-event-kbd links udev keeps; without them
// every event node is a candidate and the key filter does the rest.
func keyboardDevices() []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if r, err := filepath.EvalSymlinks(p); err == nil && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	for _, dir := range []string{"/dev/input/by-id", "/dev/input/by-path"} {
		links, _ := filepath.Glob(filepath.Join(dir, "*-event-kbd"))
		for _, l := range links {
			add(l)
		}
	}
	if len(out) == 0 {
		nodes, _ := filepath.Glob("/dev/input/event*")
		for _, n := range nodes {
			add(n)
		}
	}
	sort.Strings(out)
	return out
}

// StartKeyTap calls onKey for every typed key (see keyFilter.typed). It
// says that a key went down, never which one.
func StartKeyTap(onKey func()) (func(), error) {
	devs := keyboardDevices()
	if len(devs) == 0 {
		return nil, fmt.Errorf("typing detection: no /dev/input devices found")
	}
	var files []*os.File
	var lastErr error
	for _, d := range devs {
		f, err := os.Open(d)
		if err != nil {
			lastErr = err
			continue
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("typing detection needs read access to /dev/input (add your user to the input group and log in again): %v", lastErr)
	}
	logging.Log("keytap: reading %d evdev device(s)", len(files))

	var wg sync.WaitGroup
	for _, f := range files {
		wg.Add(1)
		go func(f *os.File) {
			defer wg.Done()
			var filter keyFilter
			buf := make([]byte, inputEventSize*16)
			for {
				n, err := f.Read(buf)
				if err != nil {
					if !errors.Is(err, os.ErrClosed) && !errors.Is(err, io.EOF) {
						logging.Log("keytap: %s: %v", f.Name(), err)
					}
					return
				}
				for off := 0; off+inputEventSize <= n; off += inputEventSize {
					if ev, _ := parseInputEvent(buf[off : off+inputEventSize]); filter.typed(ev) {
						onKey()
					}
				}
			}
		}(f)
	}
	return func() {
		for _, f := range files {
			f.Close()
		}
		wg.Wait()
	}, nil
}

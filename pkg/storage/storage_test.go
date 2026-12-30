package storage

import "testing"

// A name from the cluster that turns text around or holds a control character is shown escaped, never as it would
// render; an ordinary name, also with letters of any script, is shown as it is.
func TestShownEscapesWhatChangesHowTextReads(t *testing.T) {
	for in, want := range map[string]string{
		"vm-100-disk-0":      "vm-100-disk-0",
		"фото-2026":          "фото-2026",
		"photo\u202Egpj.exe": `photo\u{202E}gpj.exe`,
		"a\u2066b\u2069":     `a\u{2066}b\u{2069}`,
		"line\nbreak":        `line\u{000A}break`,
		"zero\u200Bwidth":    `zero\u{200B}width`,
		"bad\xffbyte":        `bad\u{FFFD}byte`,
		"acme$bob":           "acme$bob",
	} {
		if got := Shown(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// The shown form is one-to-one: a backslash of the name is escaped too, so that a name that holds the text of an
// escape is not shown as the name whose character it escapes.
func TestShownIsOneToOne(t *testing.T) {
	if a, b := Shown("vm\x07"), Shown(`vm\u{0007}`); a == b {
		t.Fatalf("%q and %q are shown alike", a, b)
	}
	if got := Shown(`a\b`); got != `a\\b` {
		t.Errorf("%q", got)
	}
}

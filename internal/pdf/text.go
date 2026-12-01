package pdf

import (
	"strings"
	"unicode"
)

// The core PDF fonts (Helvetica) only cover Windows-1252. Text is first
// normalized to runes cp1252 can show (cleanText, kept as UTF-8 so the
// plain-text summary matches what is printed), then encoded byte-for-byte
// for fpdf (encode1252).

var cp1252High = map[rune]byte{
	'€': 0x80, '‚': 0x82, 'ƒ': 0x83, '„': 0x84, '…': 0x85, '†': 0x86, '‡': 0x87,
	'ˆ': 0x88, '‰': 0x89, 'Š': 0x8A, '‹': 0x8B, 'Œ': 0x8C, 'Ž': 0x8E,
	'‘': 0x91, '’': 0x92, '“': 0x93, '”': 0x94, '•': 0x95, '–': 0x96, '—': 0x97,
	'˜': 0x98, '™': 0x99, 'š': 0x9A, '›': 0x9B, 'œ': 0x9C, 'ž': 0x9E, 'Ÿ': 0x9F,
}

var replacements = strings.NewReplacer(
	"→", "->", "←", "<-", "⇒", "=>", "↔", "<->",
	"✓", "x", "✔", "x", "✗", "x", "☐", "[ ]", "☑", "[x]",
	"≤", "<=", "≥", ">=", "≈", "~", "≠", "!=", "∅", "Ø", "⌀", "Ø",
	" ", " ", " ", " ", " ", " ", "​", "",
	"‐", "-", "‑", "-", "‒", "-", "−", "-",
	"\t", " ",
)

func representable(r rune) bool {
	if r >= 0x20 && r < 0x7f {
		return true
	}
	if r >= 0xA0 && r <= 0xFF {
		return true
	}
	_, ok := cp1252High[r]
	return ok
}

// cleanText returns s with only cp1252-printable runes, newlines kept.
func cleanText(s string) string {
	s = replacements.Replace(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteRune(r)
		case r == '\r':
		case representable(r):
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// oneLine collapses whitespace and newlines.
func oneLine(s string) string {
	return strings.Join(strings.Fields(cleanText(s)), " ")
}

// encode1252 converts already-cleaned UTF-8 to cp1252 bytes.
func encode1252(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r < 0x80:
			b.WriteByte(byte(r))
		case r >= 0xA0 && r <= 0xFF:
			b.WriteByte(byte(r))
		default:
			if c, ok := cp1252High[r]; ok {
				b.WriteByte(c)
			}
		}
	}
	return b.String()
}

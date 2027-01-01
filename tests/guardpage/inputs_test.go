//go:build darwin || linux

package guardpage

import (
	"strconv"
	"strings"
)

// lengths covers every tail residue of the 64-byte scanner twice, and the
// 4 KiB boundary the encoder's page-crossing check tests against.
func lengths() []int {
	var out []int
	for n := 0; n <= 130; n++ {
		out = append(out, n)
	}
	return append(out, 4095, 4096, 4097)
}

type shape struct {
	name string
	make func(n int) string
}

// fit repeats unit between open and end to exactly n bytes, truncating the
// whole when n is shorter than the frame.
func fit(open, unit, end string, n int) string {
	room := n - len(open) - len(end)
	if room < 0 {
		return (open + end)[:n]
	}
	return open + strings.Repeat(unit, room/len(unit)+1)[:room] + end
}

// jsonShapes builds documents of an exact length whose last bytes are the
// hard part: the scanners and copy loops meet the padding there.
var jsonShapes = []shape{
	{"string", func(n int) string { return fit(`"`, "a", `"`, n) }},
	{"string-open", func(n int) string { return fit(`"`, "a", "", n) }},
	{"string-escapes", func(n int) string { return fit(`"`, `\n`, `"`, n) }},
	{"string-u", func(n int) string { return fit(`"`, `\u00e9`, `"`, n) }},
	{"string-u-cut", func(n int) string { return fit(`"`, "a", `\u00"`, n) }},
	{"string-surrogate-cut", func(n int) string { return fit(`"`, "a", `\ud83d\u"`, n) }},
	{"string-backslash-end", func(n int) string { return fit(`"`, "a", `\`, n) }},
	{"string-backslash-quote", func(n int) string { return fit(`"`, "a", `\"`, n) }},
	{"utf8", func(n int) string { return fit(`"`, "é", `"`, n) }},
	{"utf8-cut2", func(n int) string { return fit(`"`, "a", "\xc3\"", n) }},
	{"utf8-cut3", func(n int) string { return fit(`"`, "a", "\xe4\xb8\"", n) }},
	{"utf8-cut4", func(n int) string { return fit(`"`, "a", "\xf0\x9f\x98", n) }},
	{"digits", func(n int) string { return fit("", "9", "", n) }},
	{"fraction", func(n int) string { return fit("-0.", "123456789", "", n) }},
	{"exponent", func(n int) string { return fit("", "1", "e-30", n) }},
	{"exponent-cut", func(n int) string { return fit("", "1", "e+", n) }},
	{"arrays-open", func(n int) string { return fit("", "[", "", n) }},
	{"arrays", func(n int) string { return strings.Repeat("[", n/2) + strings.Repeat("]", n-n/2) }},
	{"objects-open", func(n int) string { return fit("", `{"a":`, "", n) }},
	{"commas", func(n int) string { return fit("[", "1,", "2]", n) }},
	{"object", func(n int) string { return fit(`{"s":"`, "x", `"}`, n) }},
	{"object-long-key", func(n int) string { return fit(`{"`, "k", `":1}`, n) }},
	{"object-key-open", func(n int) string { return fit(`{"s":1,"`, "k", "", n) }},
	{"object-colon-end", func(n int) string { return fit(`{"`, "k", `":`, n) }},
	{"space", func(n int) string { return fit("", " \n\t\r", "1", n) }},
	{"keyword-cut", func(n int) string { return fit("[", "true,", "fals", n) }},
}

// mixedDoc reaches every destination kind of doc, and is swept truncated at
// each byte.
const mixedDoc = `{"s":"plain","s2":"esc\n\u00e9\ud83d\ude00","i":-9223372036854775808,"u":255,` +
	`"f":2.2250738585072011e-308,"f32":3.4028235e38,"b":true,"p":{"s":"in"},"any":[1,"x",null,{"k":[]}],` +
	`"raw":{"r":[1,2,{"q":"\\"}]},"num":-1.25e+10,"list":[{"i":1},{"s":"é"}],"arr":[1,2,3],"by":"AQIDBA==",` +
	`"m":{"a":1,"bb":2},"q":"42","kind":"c1","name":"bob","unknown":{"deep":[1,[2,[3]]]},"tail":"中文"}`

func itoa(n int) string { return strconv.Itoa(n) }

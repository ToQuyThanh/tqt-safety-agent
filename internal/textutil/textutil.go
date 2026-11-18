// Package textutil holds small text helpers shared by the orchestrator and the CLI.
package textutil

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// NotUTF8Hint explains what to do about input that is not valid UTF-8 (issue #21).
const NotUTF8Hint = "contains bytes that are not valid UTF-8 (usually a console that is not " +
	"UTF-8, e.g. Windows cp1252/cp1258); switch it to UTF-8 (`chcp 65001`) and try again"

var unsafeChars = regexp.MustCompile(`["\\\x00-\x1f\x7f]+`)

// Plain returns one line without quotes, backslashes or control characters, at most
// limit runes: progress lines must stay readable on any terminal.
func Plain(s string, limit int) string {
	return Truncate(strings.TrimSpace(unsafeChars.ReplaceAllString(s, " ")), limit)
}

// Truncate cuts s to at most limit runes.
func Truncate(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	return string(r[:limit])
}

// Tokens renders a token count: 950, 1.2k.
func Tokens(n float64) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", n/1000)
	}
	return Num(n)
}

// Num renders a JSON number the way Python's str() would: 3, not 3.000000.
func Num(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// Str renders any decoded JSON value like Python's f-string would (None, True, 3).
func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		return Num(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return fmt.Sprint(x)
	}
}

// Duration renders seconds as 42s or 3m 07s.
func Duration(seconds float64) string {
	s := int(math.Round(seconds))
	if s >= 60 {
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	}
	return fmt.Sprintf("%ds", s)
}

// Round rounds to the given number of decimals.
func Round(v float64, decimals int) float64 {
	p := math.Pow(10, float64(decimals))
	return math.Round(v*p) / p
}

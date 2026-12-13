package main

// Python standard-library helpers whose exact output the tool depends on:
// html.escape, urllib.parse quoting, shlex, round, statistics.

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// HTMLEscape is html.escape(s, quote=True): & < > " ' become
// &amp; &lt; &gt; &quot; &#x27;.
func HTMLEscape(s string) string {
	return htmlEscaper.Replace(s)
}

// HTMLEscapeNoQuote is html.escape(s, quote=False).
func HTMLEscapeNoQuote(s string) string {
	return htmlEscaperNoQuote.Replace(s)
}

var (
	htmlEscaper        = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#x27;")
	htmlEscaperNoQuote = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
)

// URLQuote is urllib.parse.quote(s, safe=safe) (default safe "/").
func URLQuote(s, safe string) string {
	const always = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.-~"
	var b strings.Builder
	for _, c := range []byte(s) {
		if strings.IndexByte(always, c) >= 0 || strings.IndexByte(safe, c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// URLQuotePlus is urllib.parse.quote_plus(s) (safe="").
func URLQuotePlus(s string) string {
	return strings.ReplaceAll(URLQuote(strings.ReplaceAll(s, " ", "\x00"), ""), "%00", "+")
}

// URLEncode is urllib.parse.urlencode(pairs) for string-ish values, in order.
func URLEncode(pairs ...[2]any) string {
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = URLQuotePlus(PyStr(p[0])) + "=" + URLQuotePlus(PyStr(p[1]))
	}
	return strings.Join(parts, "&")
}

// URLEncodeMap is urlencode(dict) preserving the Map's order.
func URLEncodeMap(m *Map) string {
	pairs := make([][2]any, 0, m.Len())
	for _, k := range m.Keys() {
		pairs = append(pairs, [2]any{k, m.Get(k)})
	}
	return URLEncode(pairs...)
}

// ParseQS is urllib.parse.parse_qs(s) (blank values dropped).
func ParseQS(s string) map[string][]string {
	out := map[string][]string{}
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == '&' || r == ';' }) {
		k, v, ok := strings.Cut(part, "=")
		if !ok || v == "" {
			continue
		}
		k, _ = url.QueryUnescape(k)
		v, _ = url.QueryUnescape(v)
		out[k] = append(out[k], v)
	}
	return out
}

var shlexUnsafe = regexp.MustCompile(`[^\w@%+=:,./-]`)

// ShlexQuote is shlex.quote.
func ShlexQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !shlexUnsafe.MatchString(s) && isASCII(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 0x7f {
			return false
		}
	}
	return true
}

// ShlexJoin is shlex.join.
func ShlexJoin(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = ShlexQuote(a)
	}
	return strings.Join(parts, " ")
}

// ShlexSplit is shlex.split (POSIX mode, comments disabled).
func ShlexSplit(s string) []string {
	var out []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			inWord = true
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				panic(ValueError("No closing quotation"))
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
		case c == '"':
			inWord = true
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\\\"$`\n", s[i+1]) >= 0 {
					i++
				}
				cur.WriteByte(s[i])
			}
			if i >= len(s) {
				panic(ValueError("No closing quotation"))
			}
		case c == '\\':
			inWord = true
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			} else {
				panic(ValueError("No escaped character"))
			}
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			inWord = true
			cur.WriteByte(c)
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out
}

// PyRound is round(x, ndigits) with Python's round-half-even on the decimal
// value Python would print (correctly rounded, like float.__round__).
func PyRound(x float64, ndigits int) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	// Python rounds the exact binary value; formatting with 'f' and the
	// requested precision does the same (round-half-even on exact ties).
	s := strconv.FormatFloat(x, 'f', ndigits, 64)
	if ndigits < 0 {
		p := math.Pow(10, float64(-ndigits))
		return math.RoundToEven(x/p) * p
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// PyRoundInt is round(x) (no ndigits): nearest int, ties to even.
func PyRoundInt(x float64) int { return int(math.RoundToEven(x)) }

// Median is statistics.median.
func Median(values []float64) float64 {
	if len(values) == 0 {
		panic(&PyErr{Type: "StatisticsError", Msg: "no median for empty data"})
	}
	v := append([]float64(nil), values...)
	sort.Float64s(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

// Quantiles is statistics.quantiles(data, n=n) with the default
// "exclusive" method.
func Quantiles(values []float64, n int) []float64 {
	if n < 1 {
		panic(&PyErr{Type: "StatisticsError", Msg: "n must be at least 1"})
	}
	data := append([]float64(nil), values...)
	sort.Float64s(data)
	ld := len(data)
	if ld < 2 {
		if ld == 1 {
			out := make([]float64, n-1)
			for i := range out {
				out[i] = data[0]
			}
			return out
		}
		panic(&PyErr{Type: "StatisticsError", Msg: "must have at least one data point"})
	}
	m := ld + 1
	out := make([]float64, 0, n-1)
	for i := 1; i < n; i++ {
		j := i * m / n
		if j < 1 {
			j = 1
		} else if j > ld-1 {
			j = ld - 1
		}
		delta := i*m - j*n
		out = append(out, (data[j-1]*float64(n-delta)+data[j]*float64(delta))/float64(n))
	}
	return out
}

// Thousands formats an int like f"{n:,}".
func Thousands(n int) string {
	s := strconv.Itoa(n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// FormatFloat is f"{x:.Nf}".
func FormatFloat(x float64, n int) string { return strconv.FormatFloat(x, 'f', n, 64) }

// PyInt is int(s) for a decimal string (surrounding whitespace allowed);
// raises ValueError like Python.
func PyInt(s string) int {
	n, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(s), "_", ""))
	if err != nil {
		panic(ValueError(fmt.Sprintf("invalid literal for int() with base 10: %s", pyStrRepr(s))))
	}
	return n
}

// PyFloat is float(s).
func PyFloat(s string) float64 {
	t := strings.ToLower(strings.TrimSpace(s))
	switch t {
	case "inf", "+inf", "infinity", "+infinity":
		return math.Inf(1)
	case "-inf", "-infinity":
		return math.Inf(-1)
	case "nan", "+nan", "-nan":
		return math.NaN()
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(t, "_", ""), 64)
	if err != nil {
		panic(ValueError(fmt.Sprintf("could not convert string to float: %s", pyStrRepr(s))))
	}
	return f
}

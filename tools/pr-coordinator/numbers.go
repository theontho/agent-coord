package prcoord

// Number formatting and statistics helpers, and URL query encoding.

import (
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// roundTo rounds x to ndigits decimal places, ties to even.
func roundTo(x float64, ndigits int) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	s := strconv.FormatFloat(x, 'f', ndigits, 64)
	if ndigits < 0 {
		p := math.Pow(10, float64(-ndigits))
		return math.RoundToEven(x/p) * p
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// roundInt rounds x to the nearest int, ties to even.
func roundInt(x float64) int { return int(math.RoundToEven(x)) }

// Median is the median of values; 0 when there are none.
func Median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	v := append([]float64(nil), values...)
	return medianInPlace(v)
}

// medianInPlace sorts values in place and returns its median.
func medianInPlace(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	slices.Sort(values)
	n := len(values)
	if n%2 == 1 {
		return values[n/2]
	}
	return (values[n/2-1] + values[n/2]) / 2
}

// Thousands formats n with comma thousands separators.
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

// FormatFloat formats x with n decimals.
func FormatFloat(x float64, n int) string { return strconv.FormatFloat(x, 'f', n, 64) }

// queryString encodes key/value pairs, in order, as a URL query.
func queryString(pairs ...[2]string) string {
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = url.QueryEscape(p[0]) + "=" + url.QueryEscape(p[1])
	}
	return strings.Join(parts, "&")
}

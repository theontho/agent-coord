package main

// Number formatting and statistics helpers, and URL query encoding.

import (
	"fmt"
	"math"
	"net/url"
	"sort"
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

// Median is the median of values (which must not be empty).
func Median(values []float64) float64 {
	if len(values) == 0 {
		panic(ValueError("no median for empty data"))
	}
	v := append([]float64(nil), values...)
	sort.Float64s(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

// Quantiles returns the n-1 cut points dividing values into n intervals
// (the "exclusive" method).
func Quantiles(values []float64, n int) []float64 {
	if n < 1 {
		panic(ValueError("n must be at least 1"))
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
		panic(ValueError("quantiles need at least one data point"))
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

// parseInt parses a decimal integer (surrounding space allowed).
func parseInt(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		panic(ValueError(fmt.Sprintf("invalid integer %q", s)))
	}
	return n
}

// parseFloat parses a decimal number (surrounding space allowed).
func parseFloat(s string) float64 {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		panic(ValueError(fmt.Sprintf("invalid number %q", s)))
	}
	return f
}

// queryString encodes key/value pairs, in order, as a URL query.
func queryString(pairs ...[2]any) string {
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = url.QueryEscape(Str(p[0])) + "=" + url.QueryEscape(Str(p[1]))
	}
	return strings.Join(parts, "&")
}

package main

import (
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

var refLabelVariable = regexp.MustCompile(`(?i)\b[0-9a-f]*[0-9][0-9a-f]{6,}\b|\b[0-9a-f]{6,}[0-9][0-9a-f]*\b|[0-9]+`)

func refLabelKind(label string) string {
	kind := refLabelVariable.ReplaceAllString(label, "#")
	if strings.Trim(kind, "#-_:./ ") == "" {
		return label
	}
	return kind
}

func TestLabelKindMatchesReference(t *testing.T) {
	cases := []string{
		"",
		" ",
		"#",
		"###",
		"---",
		"#-_:./ ",
		"go test",
		"queued job",
		"hold job",
		"deadbeef",
		"DEADBEEF",
		"deadbee0",
		"0deadbee",
		"3f9c2ab",
		"3F9C2AB",
		"a1bcdef",  // len 7, digit at index 1: neither alt matches -> a#bcdef
		"abcde1f",  // len 7, digit at index 5: neither alt matches -> abcde#f
		"ab12cdef", // len 8, digits at 2..3: neither alt matches -> ab#cdef
		"a1bcdef0", // len 8, digit at 7 -> #
		"012345",   // len 6 digits
		"abcdef",   // len 6 alpha hex
		"abcde0",   // len 6 hex+digit
		"0abcde",   // len 6 digit+hex
		"0123456",  // len 7 digits
		"01234567", // len 8 digits
		"0123456789abcdef0123456789abcdef01234567", // len 40 sha1
		"a1b2c3d4e5f60718293a4b5c6d7e8f9012345678",
		"bench 3f9c2ab",
		"bench deadbeef",
		"bench deadbee0",
		"bench 012345",
		"bench 0123456",
		"bench 01234567",
		"bench 0123456789abcdef0123456789abcdef01234567",
		"PR 2750 linux cert",
		"wt-12-r3",
		"wt_12_r3",
		"foo_deadbee0",
		"deadbee0_bar",
		"foo_0123456_bar",
		"job-3f9c2ab-test",
		"job.3f9c2ab.test",
		"job/3f9c2ab/test",
		"job:3f9c2ab:test",
		"123-456/789:012.345_678",
		"123#456",
		"tag#123",
		"café 3f9c2ab",
		"café3f9c2ab",
		"3f9c2abé",
		"日本語 12345 3f9c2ab",
		"run α3f9c2abβ",
		"long label exceeding stack buffer 12345 " + strings.Repeat("abcd ", 30) + "3f9c2ab tail 99",
	}
	for _, label := range cases {
		got := labelKind(label)
		want := refLabelKind(label)
		if got != want {
			t.Errorf("labelKind(%q) = %q, want %q", label, got, want)
		}
	}

	// Deterministic fuzz corpus across tricky ASCII/Unicode/hex boundary mixes.
	rng := rand.New(rand.NewSource(42))
	alphabet := []string{"0", "1", "9", "a", "f", "F", "g", "z", "_", "-", ".", "/", ":", " ", "#", "é", "日"}
	for i := 0; i < 5000; i++ {
		n := rng.Intn(40)
		var b strings.Builder
		for j := 0; j < n; j++ {
			b.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		s := b.String()
		got := labelKind(s)
		want := refLabelKind(s)
		if got != want {
			t.Fatalf("fuzz labelKind(%q) = %q, want %q", s, got, want)
		}
	}
}

func TestLearnedFromLazyMatchesOriginal(t *testing.T) {
	samples := map[runKey][]int{
		agentKey("a", "PR 1 cert"): {1, 2},
		anyKey("PR 1 cert"):        {1, 2, 3, 4},
		anyKey("PR # cert"):        {10, 20, 30, 40, 50},
		anyKey("plain"):            {7},
		agentKey("a", "enough"):    {1, 2, 3},
		anyKey("tie"):              {1, 2},
		agentKey("a", "tie"):       {3, 4},
	}

	// Agent hit >= enough
	got, from := learnedFrom(samples, "a", "enough", 3)
	if len(got) != 3 || from != "label" {
		t.Fatalf("agent hit = (%v, %q), want len=3 label", got, from)
	}
	// Any-agent exact hit >= enough (should beat similar)
	got, from = learnedFrom(samples, "b", "PR 1 cert", 3)
	if len(got) != 4 || from != "label" {
		t.Fatalf("any hit = (%v, %q), want len=4 label", got, from)
	}
	// Fallback to similar when exact counts < enough
	got, from = learnedFrom(samples, "a", "PR 1 cert", 5)
	if len(got) != 5 || from != "similar" {
		t.Fatalf("similar hit = (%v, %q), want len=5 similar", got, from)
	}
	// Fallback to longest partial when nothing reaches enough
	got, from = learnedFrom(samples, "a", "tie", 5)
	if len(got) != 2 || got[0] != 3 || from != "label" {
		t.Fatalf("partial tie = (%v, %q), want [3 4] label", got, from)
	}
	// Label equal to its kind: no "similar" misattribution
	got, from = learnedFrom(samples, "a", "plain", 5)
	if len(got) != 1 || from != "label" {
		t.Fatalf("plain partial = (%v, %q), want [7] label", got, from)
	}
	// Nothing found
	got, from = learnedFrom(samples, "a", "missing", 3)
	if len(got) != 0 || from != "" {
		t.Fatalf("missing = (%v, %q), want empty", got, from)
	}
}

func BenchmarkLabelKind(b *testing.B) {
	for _, tc := range []struct {
		name  string
		label string
	}{
		{"plain", "queued job"},
		{"pr", "PR 2750 linux cert"},
		{"hash", "bench 3f9c2ab"},
		{"sha1", "cert 0123456789abcdef0123456789abcdef01234567 linux"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_ = labelKind(tc.label)
			}
		})
	}
}

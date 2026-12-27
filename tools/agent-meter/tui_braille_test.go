package meter

import (
	"math"
	"math/bits"
	"strings"
	"testing"
)

func TestGradRGBAndInterpolation(t *testing.T) {
	c := tuiRGB{R: 0x5f, G: 0xd3, B: 0xa0}
	if got, want := c.FG(), "\x1b[38;2;95;211;160m"; got != want {
		t.Fatalf("FG() = %q, want %q", got, want)
	}
	if got, want := c.BoldFG(), "\x1b[1;38;2;95;211;160m"; got != want {
		t.Fatalf("BoldFG() = %q, want %q", got, want)
	}

	g := tuiGrad{
		Start: tuiRGB{0, 100, 200},
		Mid:   tuiRGB{100, 200, 100},
		End:   tuiRGB{200, 0, 0},
	}
	cases := []struct {
		frac float64
		want tuiRGB
	}{
		{math.NaN(), g.Start},
		{math.Inf(-1), g.Start},
		{-2.5, g.Start},
		{0.0, g.Start},
		{0.25, tuiRGB{50, 150, 150}},
		{0.5, g.Mid},
		{0.75, tuiRGB{150, 100, 50}},
		{1.0, g.End},
		{3.0, g.End},
		{math.Inf(1), g.End},
	}
	for _, tc := range cases {
		if got := g.At(tc.frac); got != tc.want {
			t.Errorf("At(%v) = %+v, want %+v", tc.frac, got, tc.want)
		}
	}

	// Verify predefined bedside-inspired gradients hit their exact endpoints and midpoints.
	for name, gr := range map[string]tuiGrad{
		"cpu":      tuiGradCPU,
		"mem":      tuiGradMem,
		"power":    tuiGradPower,
		"gpu":      tuiGradGPU,
		"trend":    tuiGradTrend,
		"quotaRem": tuiGradQuotaRem,
	} {
		if got := gr.At(0); got != gr.Start {
			t.Errorf("%s.At(0) = %+v, want %+v", name, got, gr.Start)
		}
		if got := gr.At(0.5); got != gr.Mid {
			t.Errorf("%s.At(0.5) = %+v, want %+v", name, got, gr.Mid)
		}
		if got := gr.At(1); got != gr.End {
			t.Errorf("%s.At(1) = %+v, want %+v", name, got, gr.End)
		}
	}

	// Verify chrome palette constants are non-empty truecolor SGR codes.
	for name, col := range map[string]tuiRGB{
		"border": tuiColorBorder,
		"muted":  tuiColorMuted,
		"amber":  tuiColorAmber,
		"track":  tuiColorTrack,
	} {
		if !strings.HasPrefix(col.FG(), "\x1b[38;2;") {
			t.Errorf("%s.FG() = %q, expected truecolor prefix", name, col.FG())
		}
	}
}

func TestBrailleCellUp(t *testing.T) {
	t.Parallel()
	// Zero cell MUST return ASCII space, not U+2800.
	if got := brailleCellUp(0, 0); got != ' ' {
		t.Fatalf("brailleCellUp(0, 0) = %U, want space ' '", got)
	}

	exact := []struct {
		l, r int
		want rune
	}{
		{4, 4, '\u28ff'},
		{1, 0, '\u2840'},
		{0, 1, '\u2880'},
		{1, 1, '\u28c0'},
		{4, 0, '\u2847'},
		{0, 4, '\u28b8'},
		{2, 3, '\u28f4'},
		// Out-of-range clamping.
		{-2, -1, ' '},
		{9, 9, '\u28ff'},
		{-1, 1, '\u2880'},
		{1, 7, '\u28f8'},
	}
	for _, tc := range exact {
		if got := brailleCellUp(tc.l, tc.r); got != tc.want {
			t.Errorf("brailleCellUp(%d, %d) = %U (%q), want %U (%q)", tc.l, tc.r, got, got, tc.want, tc.want)
		}
	}

	// Exhaustive dot-count invariant across all 25 valid combinations.
	for l := 0; l <= 4; l++ {
		for r := 0; r <= 4; r++ {
			ch := brailleCellUp(l, r)
			if l == 0 && r == 0 {
				if ch != ' ' {
					t.Errorf("(0,0) = %U, want space", ch)
				}
				continue
			}
			if ch < 0x2801 || ch > 0x28ff {
				t.Errorf("(%d,%d) = %U out of braille range", l, r, ch)
			}
			if gotDots := bits.OnesCount(uint(ch - 0x2800)); gotDots != l+r {
				t.Errorf("(%d,%d) popcount = %d, want %d", l, r, gotDots, l+r)
			}
		}
	}
}

func TestBrailleResampleSeries(t *testing.T) {
	t.Parallel()
	if got := ResampleSeries([]float64{1, 2, 3}, 0); len(got) != 0 {
		t.Fatalf("targetLen=0 returned len %d, want 0", len(got))
	}
	if got := ResampleSeries(nil, 4); len(got) != 4 || got[0] != 0 || got[3] != 0 {
		t.Fatalf("empty samples returned %v, want 4 zeros", got)
	}

	// Single sample repeats cleanly; single NaN becomes zeros.
	single := ResampleSeries([]float64{42}, 3)
	if len(single) != 3 || single[0] != 42 || single[1] != 42 || single[2] != 42 {
		t.Fatalf("single sample = %v, want [42 42 42]", single)
	}
	singleNaN := ResampleSeries([]float64{math.NaN()}, 3)
	for i, v := range singleNaN {
		if v != 0 || math.IsNaN(v) {
			t.Fatalf("singleNaN[%d] = %v, want 0", i, v)
		}
	}

	// Equal length replaces NaN without mutating input.
	eqIn := []float64{10, math.NaN(), 30}
	eqOut := ResampleSeries(eqIn, 3)
	if eqOut[0] != 10 || eqOut[1] != 0 || eqOut[2] != 30 {
		t.Fatalf("equal length = %v, want [10 0 30]", eqOut)
	}
	if !math.IsNaN(eqIn[1]) {
		t.Fatalf("ResampleSeries mutated input slice")
	}

	// Downsampling preserves peaks and ignores NaN inside buckets.
	downIn := []float64{1, 95, math.NaN(), 2, math.NaN(), 50, math.NaN(), math.NaN()}
	downOut := ResampleSeries(downIn, 4)
	wantDown := []float64{95, 2, 50, 0}
	if len(downOut) != len(wantDown) {
		t.Fatalf("down len = %d, want %d", len(downOut), len(wantDown))
	}
	for i, w := range wantDown {
		if downOut[i] != w {
			t.Errorf("downOut[%d] = %v, want %v", i, downOut[i], w)
		}
	}

	// Upsampling interpolates smoothly and preserves trailing zero gap.
	upZero := ResampleSeries([]float64{10, 20, 0, 0}, 7)
	if len(upZero) != 7 {
		t.Fatalf("upZero len = %d, want 7", len(upZero))
	}
	if upZero[0] != 10 || upZero[2] != 20 || upZero[4] != 0 || upZero[5] != 0 || upZero[6] != 0 {
		t.Errorf("upZero = %v, expected exact endpoints and preserved trailing zeros", upZero)
	}
	if math.Abs(upZero[1]-15) > 1e-9 || math.Abs(upZero[3]-10) > 1e-9 {
		t.Errorf("upZero midpoints = (%v, %v), want (15, 10)", upZero[1], upZero[3])
	}

	// Upsampling preserves trailing NaN gap cleanly without smearing last value.
	upNaN := ResampleSeries([]float64{10, 20, math.NaN(), math.NaN()}, 8)
	if len(upNaN) != 8 {
		t.Fatalf("upNaN len = %d, want 8", len(upNaN))
	}
	if upNaN[0] != 10 {
		t.Errorf("upNaN[0] = %v, want 10", upNaN[0])
	}
	for _, idx := range []int{5, 6, 7} {
		if upNaN[idx] != 0 || math.IsNaN(upNaN[idx]) {
			t.Errorf("upNaN[%d] = %v, want 0 (preserved trailing gap)", idx, upNaN[idx])
		}
	}
}

func TestBrailleRenderGraph(t *testing.T) {
	// Edge dimensions.
	if got := RenderBrailleGraph([]float64{1, 2}, 10, 10, 0, tuiGradCPU, true); got != nil {
		t.Fatalf("height=0 returned %v, want nil", got)
	}
	zeroW := RenderBrailleGraph([]float64{1, 2}, 10, 0, 3, tuiGradCPU, true)
	if len(zeroW) != 3 {
		t.Fatalf("width=0 len = %d, want 3", len(zeroW))
	}

	// Exact cell geometry matching bedside/src/tui/graph.rs test.
	vals := []float64{0, 25, 50, 100, math.NaN(), 75}
	plain := RenderBrailleGraph(vals, 100, 3, 2, tuiGradCPU, false)
	if len(plain) != 2 {
		t.Fatalf("len = %d, want 2", len(plain))
	}
	wantTop := string([]rune{' ', brailleCellUp(0, 4), brailleCellUp(0, 2)})
	wantBot := string([]rune{brailleCellUp(0, 2), brailleCellUp(4, 4), brailleCellUp(0, 4)})
	if plain[0] != wantTop {
		t.Errorf("top row = %q, want %q", plain[0], wantTop)
	}
	if plain[1] != wantBot {
		t.Errorf("bot row = %q, want %q", plain[1], wantBot)
	}
	for i, line := range plain {
		if strings.Contains(line, "\x1b") {
			t.Errorf("plain row %d contains ANSI escape: %q", i, line)
		}
		if w := tuiVisibleWidth(line); w != 3 {
			t.Errorf("plain row %d visible width = %d, want 3", i, w)
		}
	}

	// Any positive non-zero sample gets at least 1 dot.
	tiny := RenderBrailleGraph([]float64{0.001, 0}, 100, 1, 2, tuiGradMem, false)
	if tiny[0] != " " {
		t.Errorf("tiny top row = %q, want single space", tiny[0])
	}
	if tiny[1] != string(brailleCellUp(1, 0)) {
		t.Errorf("tiny bottom row = %q, want %q", tiny[1], string(brailleCellUp(1, 0)))
	}

	// Vertical gradient color-by-height and minimal ANSI churn.
	ramp := []float64{10, 25, 50, 75, 90, 100}
	colored := RenderBrailleGraph(ramp, 100, 12, 4, tuiGradCPU, true)
	if len(colored) != 4 {
		t.Fatalf("colored len = %d, want 4", len(colored))
	}
	if !strings.HasPrefix(colored[0], tuiGradCPU.End.FG()) {
		t.Errorf("top row prefix = %q, want %q (grad.End)", colored[0], tuiGradCPU.End.FG())
	}
	if !strings.HasPrefix(colored[3], tuiGradCPU.Start.FG()) {
		t.Errorf("bottom row prefix = %q, want %q (grad.Start)", colored[3], tuiGradCPU.Start.FG())
	}
	for row, line := range colored {
		if w := tuiVisibleWidth(line); w != 12 {
			t.Errorf("colored row %d visible width = %d, want 12", row, w)
		}
		if n := strings.Count(line, "\x1b[38;2;"); n != 1 {
			t.Errorf("colored row %d emitted %d FG prefixes, want 1 (minimal ANSI churn)", row, n)
		}
		if !strings.HasSuffix(line, "\x1b[0m") {
			t.Errorf("colored row %d missing reset suffix", row)
		}
	}

	// Empty (all-zero) graph emits spaces with zero ANSI codes even when useColor=true.
	empty := RenderBrailleGraph([]float64{0, 0, 0, 0}, 100, 8, 3, tuiGradPower, true)
	for row, line := range empty {
		if line != strings.Repeat(" ", 8) {
			t.Errorf("empty row %d = %q, want 8 plain spaces", row, line)
		}
	}

	// Auto-scale when top <= 0 still renders peaks cleanly.
	auto := RenderBrailleGraph([]float64{0, 5, 10}, 0, 6, 3, tuiGradTrend, true)
	if len(auto) != 3 {
		t.Fatalf("auto len = %d, want 3", len(auto))
	}
	for row, line := range auto {
		if w := tuiVisibleWidth(line); w != 6 {
			t.Errorf("auto row %d visible width = %d, want 6", row, w)
		}
	}
	if strings.TrimSpace(stripANSI(auto[0])) == "" {
		t.Errorf("auto-scaled peak should reach top row, got %q", auto[0])
	}
}

func TestGradSectionRule(t *testing.T) {
	// Plain layout check.
	got := tuiSectionRule("CPU", "top 100%", 40, false)
	if w := tuiVisibleWidth(got); w != 40 {
		t.Fatalf("plain rule width = %d, want 40 (%q)", w, got)
	}
	if !strings.HasPrefix(got, "── CPU ─") || !strings.HasSuffix(got, "─ top 100% ──") {
		t.Errorf("unexpected plain rule format: %q", got)
	}
	if strings.Contains(got, "\x1b") {
		t.Errorf("plain rule contains ANSI escape: %q", got)
	}

	// Colored layout check.
	col := tuiSectionRule("Memory · 30d", "top 50G", 48, true)
	if w := tuiVisibleWidth(col); w != 48 {
		t.Fatalf("colored rule width = %d, want 48", w)
	}
	if !strings.Contains(col, tuiColorBorder.FG()) {
		t.Errorf("colored rule missing border FG")
	}
	if !strings.Contains(col, tuiColorTitle.BoldFG()) {
		t.Errorf("colored rule missing bold title FG")
	}
	if !strings.Contains(col, tuiColorMuted.FG()) {
		t.Errorf("colored rule missing muted rightNote FG")
	}

	// Exact width invariant across widths and title/rightNote combinations.
	combos := [][2]string{
		{"CPU", "top 100%"},
		{"Very Long Section Title That Must Truncate Cleanly", "very long right metadata note"},
		{"Usage", ""},
		{"", "30d"},
		{"", ""},
		{"⚡ Power", "12.4W → 18.0W"},
	}
	for _, useColor := range []bool{false, true} {
		for _, pair := range combos {
			for _, width := range []int{0, 1, 3, 4, 5, 8, 12, 24, 60} {
				line := tuiSectionRule(pair[0], pair[1], width, useColor)
				if w := tuiVisibleWidth(line); w != width {
					t.Errorf("tuiSectionRule(%q, %q, %d, %v) visible width = %d, want %d (line=%q)",
						pair[0], pair[1], width, useColor, w, width, line)
				}
				if !useColor && strings.Contains(line, "\x1b") {
					t.Errorf("plain rule contained ANSI for width=%d: %q", width, line)
				}
			}
		}
	}
}

func TestGradMeter(t *testing.T) {
	if got := tuiGradMeter(0.5, 0, tuiGradCPU, true); got != "" {
		t.Fatalf("width=0 returned %q, want empty", got)
	}

	// Plain fallback.
	if got, want := tuiGradMeter(0.5, 10, tuiGradCPU, false), "█████░░░░░"; got != want {
		t.Fatalf("plain 50%% = %q, want %q", got, want)
	}
	if got, want := tuiGradMeter(0.0, 6, tuiGradCPU, false), "░░░░░░"; got != want {
		t.Fatalf("plain 0%% = %q, want %q", got, want)
	}
	if got, want := tuiGradMeter(1.0, 6, tuiGradCPU, false), "██████"; got != want {
		t.Fatalf("plain 100%% = %q, want %q", got, want)
	}

	// Colored meter checks.
	bar := tuiGradMeter(0.6, 10, tuiGradQuotaRem, true)
	if w := tuiVisibleWidth(bar); w != 10 {
		t.Fatalf("colored meter visible width = %d, want 10", w)
	}
	if stripANSI(bar) != "██████░░░░" {
		t.Errorf("stripped colored meter = %q, want ██████░░░░", stripANSI(bar))
	}
	if !strings.Contains(bar, tuiGradQuotaRem.Start.FG()) {
		t.Errorf("colored meter missing start gradient FG")
	}
	if !strings.Contains(bar, tuiColorTrack.FG()) {
		t.Errorf("colored meter missing unfilled track FG")
	}
	if !strings.HasSuffix(bar, "\x1b[0m") {
		t.Errorf("colored meter missing reset suffix")
	}

	full := tuiGradMeter(1.0, 10, tuiGradCPU, true)
	if !strings.Contains(full, tuiGradCPU.End.FG()) {
		t.Errorf("100%% colored meter missing end gradient FG")
	}
	if strings.Contains(full, tuiColorTrack.FG()) {
		t.Errorf("100%% colored meter should not contain track FG")
	}

	// Clamping & NaN width invariant.
	for _, frac := range []float64{math.NaN(), -1.0, 0.0, 0.1, 0.5, 0.9, 1.0, 2.5} {
		for _, width := range []int{1, 5, 16} {
			for _, useColor := range []bool{false, true} {
				m := tuiGradMeter(frac, width, tuiGradGPU, useColor)
				if w := tuiVisibleWidth(m); w != width {
					t.Errorf("tuiGradMeter(%v, %d, %v) width = %d, want %d", frac, width, useColor, w, width)
				}
			}
		}
	}
}

func TestBrailleNiceTop(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   float64
		want float64
	}{
		{math.NaN(), 1.0},
		{math.Inf(1), 1.0},
		{math.Inf(-1), 1.0},
		{-10.0, 1.0},
		{0.0, 1.0},
		{1.0, 1.0},
		{1.5, 2.0},
		{2.2, 2.5},
		{3.2, 5.0},
		{5.0, 5.0},
		{7.5, 10.0},
		{10.0, 10.0},
		{18.0, 20.0},
		{22.0, 25.0},
		{25.0, 25.0},
		{35.0, 50.0},
		{50.0, 50.0},
		{75.0, 100.0},
		{100.0, 100.0},
		{1001.0, 2000.0},
		{3.3e6, 5e6},
		{0.31, 0.5},
		{0.65, 1.0},
		{650.0 / 1024.0, 1.0},
	}
	for _, tc := range cases {
		got := tuiNiceTop(tc.in)
		if math.Abs(got-tc.want) > 1e-9*math.Max(1, tc.want) {
			t.Errorf("tuiNiceTop(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}

	// Invariant: nice top is always >= input for positive finite values.
	for _, v := range []float64{1e-4, 0.007, 0.19, 1.01, 4.99, 24.9, 99.99, 499.9, 1.23e8} {
		got := tuiNiceTop(v)
		if got < v*(1-1e-12) {
			t.Errorf("tuiNiceTop(%v) = %v < input", v, got)
		}
	}
}

package meter

import (
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// tuiRGB represents a 24-bit truecolor RGB value for terminal SGR escape codes.
type tuiRGB struct {
	R, G, B uint8
}

// FG returns the truecolor foreground ANSI SGR sequence for c.
func (c tuiRGB) FG() string {
	var tmp [24]byte
	buf := append(tmp[:0], "\x1b[38;2;"...)
	buf = strconv.AppendUint(buf, uint64(c.R), 10)
	buf = append(buf, ';')
	buf = strconv.AppendUint(buf, uint64(c.G), 10)
	buf = append(buf, ';')
	buf = strconv.AppendUint(buf, uint64(c.B), 10)
	buf = append(buf, 'm')
	return string(buf)
}

// BoldFG returns the bold truecolor foreground ANSI SGR sequence for c.
func (c tuiRGB) BoldFG() string {
	var tmp [26]byte
	buf := append(tmp[:0], "\x1b[1;38;2;"...)
	buf = strconv.AppendUint(buf, uint64(c.R), 10)
	buf = append(buf, ';')
	buf = strconv.AppendUint(buf, uint64(c.G), 10)
	buf = append(buf, ';')
	buf = strconv.AppendUint(buf, uint64(c.B), 10)
	buf = append(buf, 'm')
	return string(buf)
}

// writeFG writes the truecolor foreground ANSI SGR sequence directly into b
// without intermediate string allocations.
func (c tuiRGB) writeFG(b *strings.Builder) {
	var tmp [24]byte
	buf := append(tmp[:0], "\x1b[38;2;"...)
	buf = strconv.AppendUint(buf, uint64(c.R), 10)
	buf = append(buf, ';')
	buf = strconv.AppendUint(buf, uint64(c.G), 10)
	buf = append(buf, ';')
	buf = strconv.AppendUint(buf, uint64(c.B), 10)
	buf = append(buf, 'm')
	b.Write(buf)
}

// tuiGrad defines a 3-stop RGB color gradient (Start -> Mid -> End),
// matching bedside's btop-inspired truecolor themes.
type tuiGrad struct {
	Start, Mid, End tuiRGB
}

func tuiMixChannel(a, b uint8, k float64) uint8 {
	v := float64(a) + (float64(b)-float64(a))*k
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(math.Round(v))
}

// At returns the linearly interpolated RGB color at frac clamped to [0, 1],
// interpolating Start->Mid on [0, 0.5] and Mid->End on [0.5, 1.0].
func (g tuiGrad) At(frac float64) tuiRGB {
	if math.IsNaN(frac) || frac <= 0 {
		return g.Start
	}
	if frac >= 1 {
		return g.End
	}
	var a, b tuiRGB
	var k float64
	if frac < 0.5 {
		a, b, k = g.Start, g.Mid, frac*2.0
	} else {
		a, b, k = g.Mid, g.End, (frac-0.5)*2.0
	}
	return tuiRGB{
		R: tuiMixChannel(a.R, b.R, k),
		G: tuiMixChannel(a.G, b.G, k),
		B: tuiMixChannel(a.B, b.B, k),
	}
}

var (
	// Bedside-inspired 3-stop truecolor gradients.
	tuiGradCPU      = tuiGrad{Start: tuiRGB{0x5f, 0xd3, 0xa0}, Mid: tuiRGB{0xf0, 0xd2, 0x64}, End: tuiRGB{0xff, 0x5c, 0x5c}} // mint green -> warm gold -> coral red
	tuiGradMem      = tuiGrad{Start: tuiRGB{0x7b, 0x2d, 0x42}, Mid: tuiRGB{0xd9, 0x5a, 0x82}, End: tuiRGB{0xff, 0x66, 0xa8}} // deep rose -> hot pink
	tuiGradPower    = tuiGrad{Start: tuiRGB{0x56, 0xa8, 0xf5}, Mid: tuiRGB{0x8a, 0x7c, 0xf0}, End: tuiRGB{0xc4, 0xb5, 0xfd}} // sky blue -> indigo -> lavender
	tuiGradGPU      = tuiGrad{Start: tuiRGB{0x38, 0xbd, 0xf8}, Mid: tuiRGB{0x81, 0x8c, 0xf8}, End: tuiRGB{0xe8, 0x79, 0xf9}} // cyan -> periwinkle -> fuchsia
	tuiGradTrend    = tuiGrad{Start: tuiRGB{0x5f, 0xd3, 0xa0}, Mid: tuiRGB{0x5c, 0xc8, 0xf0}, End: tuiRGB{0x8a, 0x7c, 0xf0}} // emerald -> cyan -> lavender
	tuiGradQuotaRem = tuiGrad{Start: tuiRGB{0xff, 0x5c, 0x5c}, Mid: tuiRGB{0xf0, 0xd2, 0x64}, End: tuiRGB{0x5f, 0xd3, 0xa0}} // red -> gold -> mint green

	// Muted bedside chrome colors.
	tuiColorBorder = tuiRGB{0x4a, 0x52, 0x62} // muted slate borders/rules
	tuiColorMuted  = tuiRGB{0x8a, 0x94, 0xa6} // dim metadata text
	tuiColorAmber  = tuiRGB{0xf6, 0xc4, 0x53} // bedside highlight / energy amber
	tuiColorTrack  = tuiRGB{0x38, 0x3e, 0x4a} // unfilled meter track
	tuiColorTitle  = tuiRGB{0xee, 0xf2, 0xf6} // bright bold section title

	// Precomputed static SGR escape strings for chrome colors (zero allocs/frame).
	tuiSGRBorder    = tuiColorBorder.FG()
	tuiSGRMuted     = tuiColorMuted.FG()
	tuiSGRAmber     = tuiColorAmber.FG()
	tuiSGRAmberBold = tuiColorAmber.BoldFG()
	tuiSGRTrack     = tuiColorTrack.FG()
	tuiSGRTitleBold = tuiColorTitle.BoldFG()
)

// Unicode Braille 2x4 dot bit offsets from bottom row to top row.
var (
	brailleUpLeft  = [4]uint{6, 2, 1, 0}
	brailleUpRight = [4]uint{7, 5, 4, 3}
	brailleUpTable = buildBrailleUpTable()
)

func buildBrailleUpTable() [5][5]rune {
	var t [5][5]rune
	for l := 0; l <= 4; l++ {
		for r := 0; r <= 4; r++ {
			if l == 0 && r == 0 {
				t[l][r] = ' '
				continue
			}
			var bits uint
			for k := 0; k < l; k++ {
				bits |= 1 << brailleUpLeft[k]
			}
			for k := 0; k < r; k++ {
				bits |= 1 << brailleUpRight[k]
			}
			t[l][r] = rune(0x2800 + bits)
		}
	}
	return t
}

// brailleCellUp returns the 2x4 Unicode Braille rune filling the bottom l dots
// of the left column (bits [6,2,1,0]) and bottom r dots of the right column
// (bits [7,5,4,3]). Out-of-range inputs are clamped to [0, 4]. When l == 0 and
// r == 0, it returns an ASCII space (' ') rather than U+2800 so terminals do
// not render empty dotted placeholder boxes.
func brailleCellUp(l, r int) rune {
	if l < 0 {
		l = 0
	} else if l > 4 {
		l = 4
	}
	if r < 0 {
		r = 0
	} else if r > 4 {
		r = 4
	}
	return brailleUpTable[l][r]
}

// ResampleSeries resamples samples to targetLen points:
//   - Ignores NaN values rather than letting them poison buckets or interpolation.
//   - Peak-preserving (bucket maximum) when downsampling (len(samples) > targetLen).
//   - Linear interpolation when upsampling (len(samples) < targetLen), falling back
//     to nearest-neighbor across NaN boundaries so trailing gaps are preserved cleanly.
func ResampleSeries(samples []float64, targetLen int) []float64 {
	if targetLen <= 0 {
		return nil
	}
	out := make([]float64, targetLen)
	n := len(samples)
	if n == 0 {
		return out
	}
	if n == 1 {
		v := samples[0]
		if math.IsNaN(v) {
			v = 0
		}
		for i := range out {
			out[i] = v
		}
		return out
	}
	if n == targetLen {
		for i, v := range samples {
			if math.IsNaN(v) {
				out[i] = 0
			} else {
				out[i] = v
			}
		}
		return out
	}
	if n > targetLen {
		// Peak-preserving bucketed downsample.
		for i := 0; i < targetLen; i++ {
			start := i * n / targetLen
			end := (i + 1) * n / targetLen
			if end <= start {
				end = start + 1
			}
			if end > n {
				end = n
			}
			hasVal := false
			peak := 0.0
			for j := start; j < end; j++ {
				v := samples[j]
				if math.IsNaN(v) {
					continue
				}
				if !hasVal || v > peak {
					peak = v
					hasVal = true
				}
			}
			if hasVal {
				out[i] = peak
			}
		}
		return out
	}
	// Upsampling (n < targetLen, n >= 2).
	if targetLen == 1 {
		v := samples[0]
		if !math.IsNaN(v) {
			out[0] = v
		}
		return out
	}
	scale := float64(n-1) / float64(targetLen-1)
	for i := 0; i < targetLen; i++ {
		pos := float64(i) * scale
		lo := int(math.Floor(pos))
		hi := int(math.Ceil(pos))
		if lo < 0 {
			lo = 0
		}
		if hi >= n {
			hi = n - 1
		}
		a := samples[lo]
		b := samples[hi]
		aOK := !math.IsNaN(a)
		bOK := !math.IsNaN(b)
		t := pos - float64(lo)
		switch {
		case aOK && bOK:
			out[i] = a*(1.0-t) + b*t
		case aOK && !bOK:
			if t < 0.5 {
				out[i] = a
			}
		case !aOK && bOK:
			if t >= 0.5 {
				out[i] = b
			}
		}
	}
	return out
}

// brailleLevel converts sample value v on [0, top] into vertical dot count
// in [0, 4*height]. Any positive finite value gets at least 1 dot so low
// non-zero activity remains visible.
func brailleLevel(v, top float64, height int) int {
	if height <= 0 || math.IsNaN(v) || v <= 0 || math.IsNaN(top) || top <= 0 {
		return 0
	}
	frac := v / top
	if frac > 1 {
		frac = 1
	}
	maxDots := height * 4
	lv := int(math.Round(frac * float64(maxDots)))
	if lv < 1 {
		lv = 1
	}
	if lv > maxDots {
		lv = maxDots
	}
	return lv
}

// tuiBrailleGrid caches the pre-resampled, pre-rasterized Unicode Braille rows
// and per-row ANSI colors so moving a vertical crosshair cursor is O(height)
// string slicing with zero resampling, level calculation, or gradient math.
type tuiBrailleGrid struct {
	width     int
	height    int
	useColor  bool
	utf8Rows  []string // height rows of plain UTF-8 Braille/space characters
	byteOff   [][]int  // [row][col] byte offset into utf8Rows[row] (len width+1)
	rowClrs   []string // precomputed per-row truecolor FG SGR string
	baseLines []string // precomputed cursorless lines (returned directly when cursorCol < 0)
}

// buildBrailleGrid resamples samples once and precomputes the Braille character
// grid, UTF-8 column byte offsets, per-row gradient colors, and idle lines.
func buildBrailleGrid(samples []float64, top float64, width, height int, grad tuiGrad, useColor bool) *tuiBrailleGrid {
	if height <= 0 {
		return nil
	}
	g := &tuiBrailleGrid{
		width:     width,
		height:    height,
		useColor:  useColor,
		baseLines: make([]string, height),
	}
	if width <= 0 {
		return g
	}

	series := ResampleSeries(samples, width*2)
	if math.IsNaN(top) || math.IsInf(top, 0) || top <= 0 {
		maxVal := 0.0
		for _, v := range series {
			if !math.IsNaN(v) && !math.IsInf(v, 0) && v > maxVal {
				maxVal = v
			}
		}
		if maxVal > 0 {
			top = tuiNiceTop(maxVal)
		} else {
			top = 1.0
		}
	}

	levels := make([]int, width*2)
	for i, v := range series {
		levels[i] = brailleLevel(v, top, height)
	}

	g.utf8Rows = make([]string, height)
	g.byteOff = make([][]int, height)
	if useColor {
		g.rowClrs = make([]string, height)
	}
	denom := float64(max(1, height-1))
	var rowBytes []byte

	for row := 0; row < height; row++ {
		base := (height - 1 - row) * 4
		hasInk := false
		rowBytes = rowBytes[:0]
		if cap(rowBytes) < width*3 {
			rowBytes = make([]byte, 0, width*3)
		}
		offs := make([]int, width+1)
		for cx := 0; cx < width; cx++ {
			fl := levels[2*cx] - base
			if fl < 0 {
				fl = 0
			} else if fl > 4 {
				fl = 4
			}
			fr := levels[2*cx+1] - base
			if fr < 0 {
				fr = 0
			} else if fr > 4 {
				fr = 4
			}
			ch := brailleCellUp(fl, fr)
			if ch != ' ' {
				hasInk = true
			}
			offs[cx] = len(rowBytes)
			rowBytes = utf8.AppendRune(rowBytes, ch)
		}
		offs[width] = len(rowBytes)
		rowStr := string(rowBytes)
		g.utf8Rows[row] = rowStr
		g.byteOff[row] = offs
		if useColor {
			frac := float64(height-1-row) / denom
			clr := grad.At(frac).FG()
			g.rowClrs[row] = clr
			if hasInk {
				g.baseLines[row] = clr + rowStr + "\x1b[0m"
			} else {
				g.baseLines[row] = rowStr
			}
		} else {
			g.baseLines[row] = rowStr
		}
	}
	return g
}

// RenderWithCursor returns height rendered lines with an optional highlighted
// vertical crosshair at cursorCol in [0, width). When cursorCol is out of range,
// it returns the precomputed baseLines slice directly with zero allocations.
func (g *tuiBrailleGrid) RenderWithCursor(cursorCol int) []string {
	if g == nil || g.height <= 0 {
		return nil
	}
	if g.width <= 0 || cursorCol < 0 || cursorCol >= g.width {
		return g.baseLines
	}
	lines := make([]string, g.height)
	for row := 0; row < g.height; row++ {
		raw := g.utf8Rows[row]
		offs := g.byteOff[row]
		bStart := offs[cursorCol]
		bEnd := offs[cursorCol+1]
		cell := raw[bStart:bEnd]
		isSpace := cell == " "
		mid := cell
		if isSpace {
			mid = "┆"
		}
		var b strings.Builder
		if !g.useColor {
			b.Grow(len(raw) + 4)
			b.WriteString(raw[:bStart])
			b.WriteString(mid)
			b.WriteString(raw[bEnd:])
			lines[row] = b.String()
			continue
		}
		rowClr := g.rowClrs[row]
		curClr := tuiSGRAmberBold
		if isSpace {
			curClr = tuiSGRAmber
		}
		b.Grow(len(raw) + len(rowClr)*2 + len(curClr) + 12)
		b.WriteString(rowClr)
		b.WriteString(raw[:bStart])
		b.WriteString(curClr)
		b.WriteString(mid)
		b.WriteString(rowClr)
		b.WriteString(raw[bEnd:])
		b.WriteString("\x1b[0m")
		lines[row] = b.String()
	}
	return lines
}

// RenderBrailleGraph renders a full-width 2x4 Unicode Braille area graph with
// vertical height-based truecolor gradient shading (bottom = grad.Start,
// peak = grad.End). It always returns exactly height lines (nil when height <= 0),
// each with visible width equal to width.
func RenderBrailleGraph(samples []float64, top float64, width, height int, grad tuiGrad, useColor bool) []string {
	return RenderBrailleGraphWithCursor(samples, top, width, height, grad, useColor, -1)
}

// RenderBrailleGraphWithCursor renders RenderBrailleGraph and, when cursorCol
// is in [0, width), draws a highlighted vertical crosshair at that column.
func RenderBrailleGraphWithCursor(samples []float64, top float64, width, height int, grad tuiGrad, useColor bool, cursorCol int) []string {
	g := buildBrailleGrid(samples, top, width, height, grad, useColor)
	return g.RenderWithCursor(cursorCol)
}

// tuiSectionRule renders a bedside-style horizontal section rule:
//
//	── title ────────────────────────── rightNote ──
//
// with muted slate rules, bold bright title, and muted right metadata, always
// occupying exact visible width width.
func tuiSectionRule(title, rightNote string, width int, useColor bool) string {
	if width <= 0 {
		return ""
	}
	var (
		borderFG string
		titleFG  string
		mutedFG  string
		reset    string
	)
	if useColor {
		borderFG = tuiSGRBorder
		titleFG = tuiSGRTitleBold
		mutedFG = tuiSGRMuted
		reset = "\x1b[0m"
	}

	var tStr string
	leftUsed := 0
	if title != "" {
		maxT := width - 4 // "── " + title + " "
		if maxT >= 1 {
			if tStr = tuiTruncateCells(title, maxT); tStr != "" {
				leftUsed = 2 + tuiVisibleWidth(tStr) + 2
			}
		}
	}

	var rStr string
	rightUsed := 0
	if rightNote != "" {
		// Reserve at least 1 middle dash when a title is present.
		minGap := 0
		if leftUsed > 0 {
			minGap = 1
		}
		availRight := width - leftUsed - minGap - 4 // " " + rightNote + " ──"
		if availRight >= 1 {
			if rStr = tuiTruncateCells(rightNote, availRight); rStr != "" {
				rightUsed = tuiVisibleWidth(rStr) + 4
			}
		}
	}

	midDashes := width - leftUsed - rightUsed
	if midDashes < 0 {
		midDashes = 0
	}

	var b strings.Builder
	b.Grow(width*3 + 48)
	if tStr != "" {
		b.WriteString(borderFG)
		b.WriteString("──")
		b.WriteString(reset)
		b.WriteByte(' ')
		b.WriteString(titleFG)
		b.WriteString(tStr)
		b.WriteString(reset)
		b.WriteByte(' ')
	}
	if midDashes > 0 {
		b.WriteString(borderFG)
		for i := 0; i < midDashes; i++ {
			b.WriteString("─")
		}
		b.WriteString(reset)
	}
	if rStr != "" {
		b.WriteByte(' ')
		b.WriteString(mutedFG)
		b.WriteString(rStr)
		b.WriteString(reset)
		b.WriteByte(' ')
		b.WriteString(borderFG)
		b.WriteString("──")
		b.WriteString(reset)
	}
	return b.String()
}

// tuiGradMeter renders a smooth truecolor gradient meter bar of width cells
// using filled blocks ('█') shaded along grad and dark-slate track ('░') for
// the remaining unfilled cells. When useColor is false, plain '█'/'░' cells
// are returned with no ANSI sequences.
func tuiGradMeter(frac float64, width int, grad tuiGrad, useColor bool) string {
	if width <= 0 {
		return ""
	}
	if math.IsNaN(frac) || frac < 0 {
		frac = 0
	} else if frac > 1 {
		frac = 1
	}
	filled := int(math.Round(frac * float64(width)))
	if filled < 0 {
		filled = 0
	} else if filled > width {
		filled = width
	}
	unfilled := width - filled

	if !useColor {
		return strings.Repeat("█", filled) + strings.Repeat("░", unfilled)
	}

	var b strings.Builder
	b.Grow(width*20 + 16)
	var prev tuiRGB
	hasPrev := false
	for i := 0; i < filled; i++ {
		pos := frac
		if width > 1 {
			pos = float64(i) / float64(width-1)
		}
		c := grad.At(pos)
		if !hasPrev || c != prev {
			c.writeFG(&b)
			prev = c
			hasPrev = true
		}
		b.WriteRune('█')
	}
	if unfilled > 0 {
		b.WriteString(tuiSGRTrack)
		for i := 0; i < unfilled; i++ {
			b.WriteString("░")
		}
	}
	b.WriteString("\x1b[0m")
	return b.String()
}

// tuiNiceTop rounds a positive maximum value up to a clean human-friendly
// Y-axis ceiling (1, 2, 2.5, or 5 x 10^k, e.g. 5, 10, 25, 50, 100), matching
// bedside's auto-scaled graph labels.
func tuiNiceTop(maxVal float64) float64 {
	if math.IsNaN(maxVal) || math.IsInf(maxVal, 0) || maxVal <= 0 {
		return 1.0
	}
	exp := math.Floor(math.Log10(maxVal))
	p := math.Pow(10, exp)
	for _, m := range [...]float64{1.0, 2.0, 2.5, 5.0} {
		cand := m * p
		if cand >= maxVal*(1.0-1e-12) {
			return cand
		}
	}
	return math.Pow(10, exp+1)
}

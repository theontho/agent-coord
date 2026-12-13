package main

// PR-backlog coordinator dashboard: serves state.json and an answerable
// question queue (dashboard.py).

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// dashboardAnswerToken is ANSWER_TOKEN (secrets.token_urlsafe(32)).
var dashboardAnswerToken = func() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}()

// dashboardReadOnly is READ_ONLY; main sets it from --read-only.
var dashboardReadOnly = true

// dashboardTime is time.time (patched by tests).
var dashboardTime = UnixNow

func dashboardHere() string           { return P.Data }
func dashboardState() string          { return filepath.Join(P.Data, "state.json") }
func dashboardQuestions() string      { return filepath.Join(P.Data, "questions.json") }
func dashboardAgentQuestions() string { return filepath.Join(P.Data, "agent_questions.json") }

func init() { registerCommand("dashboard", func(args []string) int { return dashboardMain(args) }) }

// GitHub Octicons (MIT): pull request states.
var dashboardOcticons = map[string][2]string{
	"open": {"#3fb950",
		"M1.5 3.25a2.25 2.25 0 1 1 3 2.122v5.256a2.251 2.251 0 1 1-1.5 0V5.372A2.25 2.25 0 0 1 1.5 3.25Zm5.677-.177L9.573.677A.25.25 0 0 1 10 .854V2.5h1A2.5 2.5 0 0 1 13.5 5v5.628a2.251 2.251 0 1 1-1.5 0V5a1 1 0 0 0-1-1h-1v1.646a.25.25 0 0 1-.427.177L7.177 3.427a.25.25 0 0 1 0-.354ZM3.75 2.5a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5Zm0 9.5a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5Zm8.25.75a.75.75 0 1 0 1.5 0 .75.75 0 0 0-1.5 0Z"},
	"draft": {"#8b949e",
		"M3.25 1A2.25 2.25 0 0 1 4 5.372v5.256a2.251 2.251 0 1 1-1.5 0V5.372A2.251 2.251 0 0 1 3.25 1Zm9.5 14a2.25 2.25 0 1 1 0-4.5 2.25 2.25 0 0 1 0 4.5ZM2.5 3.25a.75.75 0 1 0 1.5 0 .75.75 0 0 0-1.5 0ZM3.25 12a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5Zm9.5 0a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5ZM14 7.5a1.25 1.25 0 1 1-2.5 0 1.25 1.25 0 0 1 2.5 0Zm0-4.25a1.25 1.25 0 1 1-2.5 0 1.25 1.25 0 0 1 2.5 0Z"},
	"merged": {"#a371f7",
		"M5.45 5.154A4.25 4.25 0 0 0 9.25 7.5h1.378a2.251 2.251 0 1 1 0 1.5H9.25A5.734 5.734 0 0 1 5 7.123v3.505a2.25 2.25 0 1 1-1.5 0V5.372a2.25 2.25 0 1 1 1.95-.218ZM4.25 13.5a.75.75 0 1 0 0-1.5.75.75 0 0 0 0 1.5Zm8.5-4.5a.75.75 0 1 0 0-1.5.75.75 0 0 0 0 1.5ZM5 3.25a.75.75 0 1 0 0 .005V3.25Z"},
	"queued": {"#d29922",
		"M3.75 4.5a1.25 1.25 0 1 0 0-2.5 1.25 1.25 0 0 0 0 2.5ZM3 7.75a.75.75 0 0 1 1.5 0v2.878a2.251 2.251 0 1 1-1.5 0Zm.75 5.75a.75.75 0 1 0 0-1.5.75.75 0 0 0 0 1.5Zm5-7.75a1.25 1.25 0 1 1-2.5 0 1.25 1.25 0 0 1 2.5 0Zm5.75 2.5a2.25 2.25 0 1 1-4.5 0 2.25 2.25 0 0 1 4.5 0Zm-1.5 0a.75.75 0 1 0-1.5 0 .75.75 0 0 0 1.5 0Z"},
	"closed": {"#f85149",
		"M3.25 1A2.25 2.25 0 0 1 4 5.372v5.256a2.251 2.251 0 1 1-1.5 0V5.372A2.251 2.251 0 0 1 3.25 1Zm9.5 5.5a.75.75 0 0 1 .75.75v3.378a2.251 2.251 0 1 1-1.5 0V7.25a.75.75 0 0 1 .75-.75Zm-2.03-5.273a.75.75 0 0 1 1.06 0l.97.97.97-.97a.748.748 0 0 1 1.265.332.75.75 0 0 1-.205.729l-.97.97.97.97a.751.751 0 0 1-.018 1.042.751.751 0 0 1-1.042.018l-.97-.97-.97.97a.749.749 0 0 1-1.275-.326.749.749 0 0 1 .215-.734l.97-.97-.97-.97a.75.75 0 0 1 0-1.06ZM2.5 3.25a.75.75 0 1 0 1.5 0 .75.75 0 0 0-1.5 0ZM3.25 12a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5Zm9.5 0a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5Z"},
}

func dashboardOcticon(state string) string {
	icon, ok := dashboardOcticons[state]
	if !ok {
		panic(KeyError(state))
	}
	return fmt.Sprintf("<svg title='%s' width=16 height=16 viewBox='0 0 16 16' style='vertical-align:text-bottom' "+
		"fill='%s'><title>%s</title><path d='%s'/></svg>", state, icon[0], state, icon[1])
}

// dashboardLoad is load(path, default).
func dashboardLoad(path string, def any) any { return Load(path, def) }

// dashboardEsc is html.escape(str(value if value is not None else "")).
func dashboardEsc(value any) string {
	if value == nil {
		return ""
	}
	return HTMLEscape(PyStr(value))
}

var dashboardStageColors = map[string]string{
	"merged":           "#2e7d32",
	"queued":           "#1565c0",
	"dropped":          "#b71c1c",
	"ready":            "#1976d2",
	"certifying":       "#6a1b9a",
	"review":           "#ef6c00",
	"fixing":           "#c62828",
	"conflict":         "#b71c1c",
	"blocked":          "#616161",
	"waiting":          "#455a64",
	"waiting-capacity": "#455a64",
	"todo":             "#9e9e9e",
}

// ---- Python value helpers ----

// dashboardGet is value.get(key, default) (AttributeError on a non-dict).
func dashboardGet(value any, key string, def any) any {
	m, ok := value.(*Map)
	if !ok || m == nil {
		panic(&PyErr{Type: "AttributeError", Msg: fmt.Sprintf("'%s' object has no attribute 'get'", pyTypeName(value))})
	}
	return m.GetOr(key, def)
}

// dashboardIter iterates a list (TypeError otherwise; dict keys are not
// used here).
func dashboardIter(value any) []any {
	switch x := value.(type) {
	case []any:
		return x
	case *Map:
		out := make([]any, 0, x.Len())
		for _, k := range x.Keys() {
			out = append(out, k)
		}
		return out
	case string:
		out := []any{}
		for _, r := range x {
			out = append(out, string(r))
		}
		return out
	}
	panic(TypeError(fmt.Sprintf("'%s' object is not iterable", pyTypeName(value))))
}

// dashboardKey normalizes a hashable value for use as a Go map key (Python
// dicts treat 3 and 3.0 as one key).
func dashboardKey(v any) any {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<62 {
			return int(x)
		}
	case bool:
		if x {
			return 1
		}
		return 0
	case int64:
		return int(x)
	case []any, *Map:
		panic(TypeError(fmt.Sprintf("unhashable type: '%s'", pyTypeName(v))))
	}
	return v
}

// dashboardCompare is Python's < for the values sorted here.
func dashboardCompare(a, b any) int {
	if (IsNumber(a) || isBool(a)) && (IsNumber(b) || isBool(b)) {
		fa, fb := dashboardFloat(a), dashboardFloat(b)
		switch {
		case fa < fb:
			return -1
		case fa > fb:
			return 1
		}
		return 0
	}
	sa, okA := a.(string)
	sb, okB := b.(string)
	if okA && okB {
		return strings.Compare(sa, sb)
	}
	panic(TypeError(fmt.Sprintf("'<' not supported between instances of '%s' and '%s'", pyTypeName(b), pyTypeName(a))))
}

func isBool(v any) bool { _, ok := v.(bool); return ok }

func dashboardFloat(v any) float64 {
	if b, ok := v.(bool); ok {
		if b {
			return 1
		}
		return 0
	}
	f, ok := AsFloat(v)
	if !ok {
		panic(TypeError(fmt.Sprintf("unsupported operand type(s): '%s'", pyTypeName(v))))
	}
	return f
}

// dashboardArith applies + or - with Python's int/float result type.
func dashboardArith(a, b any, op byte) any {
	if sa, ok := a.(string); ok && op == '+' {
		if sb, ok := b.(string); ok {
			return sa + sb
		}
	}
	intLike := func(v any) bool { return IsInt(v) || isBool(v) }
	fa, fb := dashboardFloat(a), dashboardFloat(b)
	if intLike(a) && intLike(b) {
		ia, ib := int(fa), int(fb)
		if n, ok := a.(int); ok {
			ia = n
		}
		if n, ok := b.(int); ok {
			ib = n
		}
		if op == '+' {
			return ia + ib
		}
		return ia - ib
	}
	if op == '+' {
		return fa + fb
	}
	return fa - fb
}

// dashboardSum is sum(values).
func dashboardSum(values []any) any {
	var total any = 0
	for _, v := range values {
		total = dashboardArith(total, v, '+')
	}
	return total
}

// dashboardTail is seq[-n:].
func dashboardTail(list []any, n int) []any {
	if len(list) > n {
		return list[len(list)-n:]
	}
	return list
}

func dashboardReversed(list []any) []any {
	out := make([]any, len(list))
	for i, v := range list {
		out[len(list)-1-i] = v
	}
	return out
}

// dashboardContains is `item in container` for lists and strings.
func dashboardContains(container, item any) bool {
	switch x := container.(type) {
	case []any:
		for _, v := range x {
			if PyEqual(v, item) {
				return true
			}
		}
		return false
	case string:
		s, ok := item.(string)
		if !ok {
			panic(TypeError("'in <string>' requires string as left operand, not " + pyTypeName(item)))
		}
		return strings.Contains(x, s)
	case *Map:
		s, ok := item.(string)
		return ok && x.Has(s)
	}
	panic(TypeError(fmt.Sprintf("argument of type '%s' is not iterable", pyTypeName(container))))
}

// dashboardSlice is value[:n] for a string or list.
func dashboardSlice(value any, n int) any {
	switch x := value.(type) {
	case string:
		runes := []rune(x)
		if len(runes) > n {
			return string(runes[:n])
		}
		return x
	case []any:
		if len(x) > n {
			return x[:n]
		}
		return x
	}
	panic(TypeError(fmt.Sprintf("'%s' object is not subscriptable", pyTypeName(value))))
}

// dashboardDict is a Python dict keyed by any hashable value, in insertion
// order.
type dashboardDict struct {
	keys []any
	vals map[any]any
}

func newDashboardDict() *dashboardDict { return &dashboardDict{vals: map[any]any{}} }

func (d *dashboardDict) Set(k, v any) {
	key := dashboardKey(k)
	if _, ok := d.vals[key]; !ok {
		d.keys = append(d.keys, k)
	}
	d.vals[key] = v
}

func (d *dashboardDict) Lookup(k any) (any, bool) {
	v, ok := d.vals[dashboardKey(k)]
	return v, ok
}

func (d *dashboardDict) Get(k, def any) any {
	if v, ok := d.Lookup(k); ok {
		return v
	}
	return def
}

func (d *dashboardDict) Has(k any) bool { _, ok := d.Lookup(k); return ok }

func (d *dashboardDict) Len() int { return len(d.keys) }

func (d *dashboardDict) Values() []any {
	out := make([]any, len(d.keys))
	for i, k := range d.keys {
		out[i] = d.vals[dashboardKey(k)]
	}
	return out
}

// SortedKeys is sorted(d).
func (d *dashboardDict) SortedKeys() []any {
	keys := append([]any(nil), d.keys...)
	sort.SliceStable(keys, func(i, j int) bool { return dashboardCompare(keys[i], keys[j]) < 0 })
	return keys
}

// dashboardJSONKey is how json.dumps writes a non-string dict key.
func dashboardJSONKey(k any) string {
	switch x := k.(type) {
	case string:
		return x
	case nil:
		return "null"
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return pyJSONFloat(x)
	}
	return PyStr(k)
}

// ---- graph ----

// dashboardGraphSvg draws the layered SVG (queued/lane → waiting →
// conflicting → free) with hover/click details and a conflict matrix.
func dashboardGraphSvg(g any) string {
	nodes := newDashboardDict()
	for _, x := range dashboardIter(dashboardGet(g, "nodes", []any{})) {
		nodes.Set(Idx(x, "n"), x)
	}
	if nodes.Len() == 0 {
		return "<p>No graph yet.</p>"
	}
	conflicts := dashboardGet(g, "conflicts", []any{})
	conflicted := newDashboardDict()
	for _, c := range dashboardIter(conflicts) {
		conflicted.Set(Idx(c, "a"), true)
	}
	for _, c := range dashboardIter(conflicts) {
		conflicted.Set(Idx(c, "b"), true)
	}
	waiting := newDashboardDict()
	for _, w := range dashboardIter(dashboardGet(g, "waits", []any{})) {
		waiting.Set(Idx(w, "from"), true)
	}
	col := func(n any) int {
		x, _ := nodes.Lookup(n)
		if Truthy(dashboardGet(x, "queue", nil)) || Truthy(dashboardGet(x, "holder", nil)) {
			return 0
		}
		if waiting.Has(n) {
			return 1
		}
		if conflicted.Has(n) {
			return 2
		}
		return 3
	}
	var colOrder []int
	cols := map[int][]any{}
	for _, n := range nodes.SortedKeys() {
		c := col(n)
		if _, ok := cols[c]; !ok {
			colOrder = append(colOrder, c)
		}
		cols[c] = append(cols[c], n)
	}
	const W, H, CW, RH = 270, 38, 330, 50
	type point struct{ x, y int }
	pos := newDashboardDict()
	longest := 0
	for _, c := range colOrder {
		for i, n := range cols[c] {
			pos.Set(n, point{20 + c*CW, 44 + i*RH})
		}
		if len(cols[c]) > longest {
			longest = len(cols[c])
		}
	}
	height := 64 + longest*RH
	var out strings.Builder
	fmt.Fprintf(&out, "<div style='display:flex;gap:12px;align-items:flex-start'><svg id=pg width='%d' height='%d' "+
		"style='background:#151515;border-radius:6px;flex:none'>", 20+4*CW, height)
	out.WriteString("<defs><marker id='arr' markerWidth='9' markerHeight='9' refX='9' refY='4.5' orient='auto'>" +
		"<path d='M0,0 L9,4.5 L0,9 z' fill='#ef5350'/></marker></defs>")
	for i, title := range []string{"① In queue / holding lane", "② Waiting on ①", "③ Conflicts with others", "④ Free to land"} {
		fmt.Fprintf(&out, "<text x='%d' y='24' fill='#bbb' font-size='14'>%s</text>", 20+i*CW, title)
	}
	half := func(y int) string { return PyFloatRepr(float64(y) + float64(H)/2) }
	lookupPos := func(n any) point {
		p, ok := pos.Lookup(n)
		if !ok {
			panic(KeyError(n))
		}
		return p.(point)
	}
	for _, w := range dashboardIter(dashboardGet(g, "waits", []any{})) {
		p1, p2 := lookupPos(Idx(w, "from")), lookupPos(Idx(w, "to"))
		fmt.Fprintf(&out, "<path class='wait' data-a='%s' data-b='%s' d='M%d,%s C%d,%s "+
			"%d,%s %d,%s' fill='none' stroke='#ef5350' stroke-opacity='.55' "+
			"stroke-width='1.6' marker-end='url(#arr)'/>",
			PyStr(Idx(w, "from")), PyStr(Idx(w, "to")), p1.x, half(p1.y), p1.x-40, half(p1.y),
			p2.x+W+40, half(p2.y), p2.x+W, half(p2.y))
	}
	for _, n := range pos.keys {
		p := lookupPos(n)
		v, _ := nodes.Lookup(n)
		var fill string
		switch {
		case Truthy(dashboardGet(v, "queue", nil)):
			fill = "#1565c0"
		case Truthy(dashboardGet(v, "holder", nil)):
			fill = "#6a1b9a"
		case Truthy(dashboardGet(v, "draft", nil)):
			fill = "#37474f"
		default:
			fill = "#2e3b2e"
		}
		stroke := "#888"
		if dashboardContains(dashboardGet(v, "labels", []any{}), P.Priority) {
			stroke = "#ff9800"
		}
		deg := 0
		for _, c := range dashboardIter(conflicts) {
			if PyEqual(n, Idx(c, "a")) || PyEqual(n, Idx(c, "b")) {
				deg++
			}
		}
		var tag string
		switch {
		case Truthy(dashboardGet(v, "queue", nil)):
			tag = "queued"
		case Truthy(dashboardGet(v, "holder", nil)):
			tag = "holds lane"
		case Truthy(dashboardGet(v, "draft", nil)):
			tag = "draft"
		case PyEqual(dashboardGet(v, "merge", nil), "DIRTY"):
			tag = "conflicts w/ main"
		default:
			tag = "ready"
		}
		degText := ""
		if deg != 0 {
			degText = " · " + strconv.Itoa(deg) + " ✕"
		}
		fmt.Fprintf(&out, "<g class='node' data-n='%s' style='cursor:pointer'>"+
			"<rect x='%d' y='%d' width='%d' height='%d' rx='6' fill='%s' stroke='%s' stroke-width='2'/>"+
			"<text x='%d' y='%d' fill='#fff' font-size='13' font-weight='bold'>#%s · %s"+
			"%s</text>"+
			"<text x='%d' y='%d' fill='#ddd' font-size='12'>%s</text></g>",
			PyStr(n), p.x, p.y, W, H, fill, stroke, p.x+8, p.y+16, PyStr(n), dashboardEsc(tag), degText,
			p.x+8, p.y+31, dashboardEsc(dashboardSlice(Idx(v, "title"), 40)))
	}
	out.WriteString("</svg><div id=pgd class=card style='min-width:320px;max-width:420px;position:sticky;top:8px'>" +
		"<b>Hover or click a PR</b><br><small>Shows what it waits for and every PR it conflicts with, with files.</small></div></div>")
	titles := NewMap()
	for _, n := range nodes.keys {
		v, _ := nodes.Lookup(n)
		titles.Set(dashboardJSONKey(n), Idx(v, "title"))
	}
	data := NewMap("titles", titles, "conflicts", conflicts, "waits", dashboardGet(g, "waits", []any{}))
	out.WriteString("<script>const PG=" + strings.ReplaceAll(JSONCompact(data), "</", `<\/`) + dashboardGraphScript)
	// conflict matrix
	var ns []any
	for _, n := range nodes.SortedKeys() {
		if conflicted.Has(n) {
			ns = append(ns, n)
		}
	}
	minMax := func(a, b any) [2]any {
		if dashboardCompare(b, a) < 0 {
			return [2]any{b, a}
		}
		return [2]any{a, b}
	}
	cmap := map[[2]any]any{}
	for _, c := range dashboardIter(conflicts) {
		mm := minMax(Idx(c, "a"), Idx(c, "b"))
		cmap[[2]any{dashboardKey(mm[0]), dashboardKey(mm[1])}] = Idx(c, "files")
	}
	var m strings.Builder
	m.WriteString("<details style='margin-top:8px'><summary><b>Conflict matrix</b> (hover a cell for files)</summary>" +
		"<table style='width:auto;font-size:12px'><tr><th></th>")
	for _, n := range ns {
		m.WriteString("<th>#" + PyStr(n) + "</th>")
	}
	m.WriteString("</tr>")
	for _, r := range ns {
		v, _ := nodes.Lookup(r)
		fmt.Fprintf(&m, "<tr><th title='%s'>#%s</th>", dashboardEsc(Idx(v, "title")), PyStr(r))
		for _, c := range ns {
			mm := minMax(r, c)
			f := cmap[[2]any{dashboardKey(mm[0]), dashboardKey(mm[1])}]
			switch {
			case PyEqual(r, c):
				m.WriteString("<td style='background:#2a2a2a'></td>")
			case Truthy(f):
				files := dashboardIter(f)
				parts := make([]string, len(files))
				for i, file := range files {
					s, ok := file.(string)
					if !ok {
						panic(TypeError(fmt.Sprintf("sequence item %d: expected str instance, %s found", i, pyTypeName(file))))
					}
					parts[i] = s
				}
				fmt.Fprintf(&m, "<td title='%s' style='background:#b71c1c;text-align:center'>%d</td>",
					dashboardEsc(strings.Join(parts, "\n")), len(files))
			default:
				m.WriteString("<td></td>")
			}
		}
		m.WriteString("</tr>")
	}
	m.WriteString("</table></details>")
	return out.String() + m.String()
}

const dashboardGraphScript = `;
(function(){const svg=document.getElementById('pg'),det=document.getElementById('pgd');let pinned=null;
function esc(s){return String(s).replace(/[&<>]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;'}[c]));}
function show(n){const rel=new Set([n]);let h='<b>#'+n+'</b> '+esc(PG.titles[n]||'')+'<br>';
 const w=PG.waits.filter(x=>x.from==n).map(x=>'#'+x.to);if(w.length)h+='<p><b style=color:#ef5350>Waits for</b> '+w.join(', ')+'</p>';
 const wb=PG.waits.filter(x=>x.to==n).map(x=>'#'+x.from);if(wb.length)h+='<p><b>Blocking</b> '+wb.join(', ')+'</p>';
 const cs=PG.conflicts.filter(c=>c.a==n||c.b==n);h+='<p><b>Conflicts ('+cs.length+')</b></p><ul style=padding-left:16px>';
 for(const c of cs){const o=c.a==n?c.b:c.a;rel.add(o);h+='<li><a href="__REPO_WEB__/pull/'+o+'">#'+o+'</a> '+esc((PG.titles[o]||'').slice(0,50))+'<br><small>'+c.files.map(esc).join('<br>')+'</small></li>';}
 h+='</ul><a href="__REPO_WEB__/pull/'+n+'">Open #'+n+' on GitHub</a>';det.innerHTML=h;
 svg.querySelectorAll('.node').forEach(g=>g.style.opacity=rel.has(+g.dataset.n)?1:.25);
 svg.querySelectorAll('.wait').forEach(p=>{const on=p.dataset.a==n||p.dataset.b==n;p.style.strokeOpacity=on?1:.08;p.style.strokeWidth=on?3:1.6;});}
function clear(){svg.querySelectorAll('.node').forEach(g=>g.style.opacity=1);svg.querySelectorAll('.wait').forEach(p=>{p.style.strokeOpacity=.55;p.style.strokeWidth=1.6;});}
svg.querySelectorAll('.node').forEach(g=>{g.addEventListener('mouseenter',()=>{if(!pinned)show(+g.dataset.n);});
 g.addEventListener('mouseleave',()=>{if(!pinned)clear();});
 g.addEventListener('click',()=>{const n=+g.dataset.n;if(pinned==n){pinned=null;clear();}else{pinned=n;show(n);}});});})();</script>`

// ---- runners ----

func dashboardRunnersPanel(s any) string {
	u := dashboardGet(s, "runners", nil)
	if !Truthy(u) {
		return "<p>No runner data yet.</p>"
	}
	running, waitingRunners := Idx(u, "running"), Idx(u, "waiting")
	osSet := newDashboardDict()
	for _, o := range dashboardIter(running) {
		osSet.Set(o, true)
	}
	for _, o := range dashboardIter(waitingRunners) {
		osSet.Set(o, true)
	}
	var rows strings.Builder
	for _, o := range osSet.SortedKeys() {
		key := PyStr(o)
		fmt.Fprintf(&rows, "<tr><td>%s</td><td>%s</td><td>%s</td></tr>", dashboardEsc(o),
			PyStr(dashboardGet(running, key, 0)), PyStr(dashboardGet(waitingRunners, key, 0)))
	}
	byKind := IdxMap(u, "by_kind")
	kindKeys := byKind.Keys()
	sort.SliceStable(kindKeys, func(i, j int) bool {
		return dashboardFloat(byKind.Get(kindKeys[i])) > dashboardFloat(byKind.Get(kindKeys[j]))
	})
	var kindParts []string
	for _, k := range kindKeys {
		kindParts = append(kindParts, dashboardEsc(k)+": "+PyStr(byKind.Get(k)))
	}
	kinds := strings.Join(kindParts, ", ")
	if kinds == "" {
		kinds = "none"
	}
	oldest := IdxMap(u, "oldest_wait_min")
	var waitParts []string
	for _, k := range oldest.Keys() {
		waitParts = append(waitParts, dashboardEsc(k)+" "+PyStr(oldest.Get(k))+" min")
	}
	waits := strings.Join(waitParts, ", ")
	if waits == "" {
		waits = "none"
	}
	hist := dashboardTail(dashboardIter(dashboardGet(s, "runner_history", []any{})), 120)
	spark := ""
	if len(hist) > 0 {
		const W, H = 480, 60
		limit := P.Get("dashboard", "runner_limit", 0)
		mx := 1.0
		first := true
		var peak float64
		for _, h := range hist {
			if l := IdxList(h); len(l) != 3 {
				panic(ValueError(fmt.Sprintf("too many values to unpack (expected 3, got %d)", len(l))))
			}
			v := dashboardFloat(dashboardArith(Idx(h, 1), Idx(h, 2), '+'))
			if first || v > peak {
				peak, first = v, false
			}
		}
		mx = math.Max(math.Max(peak, dashboardFloat(limit)), mx)
		denom := float64(len(hist) - 1)
		if denom < 1 {
			denom = 1
		}
		pts := func(idx int) string {
			parts := make([]string, len(hist))
			for i, h := range hist {
				parts[i] = FormatFloat(float64(i)*W/denom, 1) + "," + FormatFloat(H-dashboardFloat(Idx(h, idx))*H/mx, 1)
			}
			return strings.Join(parts, " ")
		}
		limitLine := ""
		if Truthy(limit) {
			lf := dashboardFloat(limit)
			y := FormatFloat(H-lf*H/mx, 1)
			limitLine = fmt.Sprintf("<line x1=0 x2=%d y1=%s y2=%s stroke='#555' stroke-dasharray='4,3'/>", W, y, y) +
				fmt.Sprintf("<text x=4 y=%s fill='#888' font-size=10>%s runner limit</text>",
					FormatFloat(math.Max(10, H-lf*H/mx-3), 1), PyStr(limit))
		}
		spark = fmt.Sprintf("<svg width=%d height=%d style='background:#151515'>", W, H+14) + limitLine +
			fmt.Sprintf("<polyline fill=none stroke='#66bb6a' stroke-width=2 points='%s'/><polyline fill=none stroke='#ef5350' stroke-width=2 points='%s'/>", pts(1), pts(2)) +
			fmt.Sprintf("<text x=4 y=%d fill='#888' font-size=10>%s → %s: green running, red waiting</text></svg>",
				H+12, dashboardEsc(Idx(hist[0], 0)), dashboardEsc(Idx(hist[len(hist)-1], 0)))
	}
	return fmt.Sprintf("<div class=grid><div class=card><b>Hosted runner jobs</b> <small>as of %s</small>", dashboardEsc(dashboardGet(u, "at", nil))) +
		fmt.Sprintf("<table style='width:auto'><tr><th>OS</th><th>Running</th><th>Waiting</th></tr>%s", rows.String()) +
		fmt.Sprintf("<tr><th>Total</th><th>%s</th><th>%s</th></tr></table>",
			PyStr(dashboardSum(IdxMap(u, "running").Values())), PyStr(dashboardSum(IdxMap(u, "waiting").Values()))) +
		fmt.Sprintf("<div><small>Running by kind: %s</small></div><div><small>Longest wait: %s</small></div></div>", kinds, waits) +
		fmt.Sprintf("<div class=card>%s</div></div>", spark)
}

// Reload every minute, except while an answer is being typed; unsent answers survive reloads.
const dashboardKeepDrafts = `<script>
const key = id => "pr-coord-draft-" + id;
for (const f of document.querySelectorAll("form[action='/answer']")) {
  const id = f.querySelector("[name=id]").value, t = f.querySelector("textarea");
  t.value = localStorage.getItem(key(id)) || "";
  t.addEventListener("input", () => localStorage.setItem(key(id), t.value));
  f.addEventListener("submit", () => localStorage.removeItem(key(id)));
}
setInterval(() => {
  const busy = [...document.querySelectorAll("textarea")].some(
    t => t === document.activeElement || t.value.trim());
  if (!busy) location.reload();
}, 60000);
</script>`

// ---- panels ----

func dashboardEventsPanel() string {
	journal := dashboardLoad(filepath.Join(P.Data, eventsJournal), eventsEmptyJournal())
	events := dashboardIter(Idx(journal, "events"))
	consumers := NewMap(eventsDefaultConsumer, NewMap())
	journalConsumers := IdxMap(journal, "consumers")
	if journalConsumers == nil {
		panic(TypeError("'NoneType' object is not a mapping"))
	}
	consumers.Update(journalConsumers)
	names := consumers.Keys()
	sort.Strings(names)
	var statuses strings.Builder
	for _, name := range names {
		row := consumers.Get(name)
		fmt.Fprintf(&statuses, "<li><b>%s</b>: last consumed %s · %s pending</li>",
			dashboardEsc(name), dashboardEsc(dashboardGet(row, "last_consumed", "never")),
			PyStr(dashboardArith(len(events), dashboardGet(row, "cursor", 0), '-')))
	}
	var recent strings.Builder
	for _, row := range dashboardReversed(dashboardTail(events, 20)) {
		fmt.Fprintf(&recent, "<li><small>%s</small> %s</li>", dashboardEsc(Idx(row, "at")), dashboardEsc(Idx(row, "message")))
	}
	supervisor := dashboardGet(journal, "supervisor", NewMap())
	resumed := 0
	for _, row := range events {
		if strings.HasPrefix(IdxStr(row, "id"), "owner-resume:") {
			resumed++
		}
	}
	heartbeat := dashboardEsc(dashboardGet(supervisor, "last_heartbeat", "never"))
	out := fmt.Sprintf("<p>Last supervisor heartbeat: %s · Owner-resume incidents: %d</p><ul>%s</ul>",
		heartbeat, resumed, statuses.String())
	if recent.Len() > 0 {
		out += "<ul>" + recent.String() + "</ul>"
	}
	return out
}

// dashboardPercent is format(x, ".0%").
func dashboardPercent(x float64) string { return FormatFloat(x*100, 0) + "%" }

func dashboardReviewPanel(data any) string {
	m, ok := data.(*Map)
	if !ok || !m.Has("weekly_reviews") {
		if !ok {
			panic(TypeError(fmt.Sprintf("argument of type '%s' is not iterable", pyTypeName(data))))
		}
		return ""
	}
	weekly := Idx(m, "weekly_reviews")
	n := Idx(weekly, "prs")
	report := "No tracked merges in the last 7 days."
	if Truthy(n) {
		four := Idx(weekly, "four_or_more")
		report = fmt.Sprintf("Tracked merges, last 7 days: p90 %s rounds; %s/%s (%s) with 4+ rounds.",
			PyStr(Idx(weekly, "p90")), PyStr(four), PyStr(n), dashboardPercent(dashboardFloat(four)/dashboardFloat(n)))
	}
	var escalated strings.Builder
	for _, row := range dashboardIter(m.GetOr("review_rounds", []any{})) {
		if Idx(row, "merged") == nil && dashboardCompare(Idx(row, "rounds"), lifecycleModelReviewEscalation) >= 0 {
			fmt.Fprintf(&escalated, "<li><a href='%s/pull/%s'>PR #%s</a>: %s Copilot review rounds</li>",
				dashboardEsc(P.Web), PyStr(Idx(row, "pr")), PyStr(Idx(row, "pr")), PyStr(Idx(row, "rounds")))
		}
	}
	return fmt.Sprintf("<h2>Copilot review rounds</h2><p>%s</p><ul>%s</ul>", report, escalated.String())
}

// dashboardFloorDiv is a // b for ints.
func dashboardFloorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

func dashboardQuestionDetails(q any) string {
	var asked any
	if err := Try(func() {
		if n, ok := lifecycleModelStamp(dashboardGet(q, "asked", nil)); ok {
			asked = n
		}
	}, "ValueError"); err != nil {
		asked = nil
	}
	age := "Age unknown"
	if asked != nil {
		elapsed := dashboardTime() - dashboardFloat(asked)
		minutes := dashboardFloorDiv(int(elapsed), 60)
		if minutes < 0 {
			minutes = 0
		}
		if minutes < 60 {
			age = fmt.Sprintf("Open %dm", minutes)
		} else {
			age = fmt.Sprintf("Open %dh %dm", minutes/60, minutes%60)
		}
	}
	details := "<small>" + age + "</small>"
	if Truthy(dashboardGet(q, "blocks", nil)) {
		details += "<p>Blocks: " + dashboardEsc(Idx(q, "blocks")) + "</p>"
	}
	if Truthy(dashboardGet(q, "default", nil)) {
		details += "<p>Default if unanswered: " + dashboardEsc(Idx(q, "default")) + "</p>"
	}
	return details
}

// dashboardLower is str.lower() (AttributeError for non-strings).
func dashboardLower(v any) string {
	s, ok := v.(string)
	if !ok {
		panic(&PyErr{Type: "AttributeError", Msg: fmt.Sprintf("'%s' object has no attribute 'lower'", pyTypeName(v))})
	}
	return strings.ToLower(s)
}

// dashboardSortedBy is sorted(items, key=key, reverse=reverse) for string or
// number keys (stable in both directions, like Python).
func dashboardSortedBy(items []any, key func(any) any, reverse bool) []any {
	out := append([]any(nil), items...)
	keys := make(map[int]any, len(out))
	idx := make([]int, len(out))
	for i, v := range out {
		keys[i] = key(v)
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		c := dashboardCompare(keys[idx[a]], keys[idx[b]])
		if reverse {
			return c > 0
		}
		return c < 0
	})
	sorted := make([]any, len(out))
	for i, j := range idx {
		sorted[i] = out[j]
	}
	return sorted
}

// dashboardOr is `value or default`.
func dashboardOr(value, def any) any {
	if Truthy(value) {
		return value
	}
	return def
}

func dashboardIsDone(stage any) bool { return stage == "merged" || stage == "closed" }

// dashboardPage renders the main page.
func dashboardPage() string {
	s := dashboardLoad(dashboardState(), NewMap())
	qs := dashboardIter(dashboardLoad(dashboardQuestions(), []any{}))
	lifecycle := dashboardLoad(filepath.Join(dashboardHere(), "lifecycle.json"), NewMap())
	rounds := newDashboardDict()
	for _, row := range dashboardIter(dashboardGet(lifecycle, "review_rounds", []any{})) {
		rounds.Set(Idx(row, "pr"), Idx(row, "rounds"))
	}
	agentQ := ""
	if Truthy(P.Get("dashboard", "show_agent_questions", false)) {
		var awaiting []any
		for _, q := range dashboardIter(dashboardLoad(dashboardAgentQuestions(), []any{})) {
			if !Truthy(dashboardGet(q, "answer", nil)) {
				awaiting = append(awaiting, q)
			}
		}
		var rows strings.Builder
		for _, q := range awaiting {
			fmt.Fprintf(&rows, "<li><b>%s</b> %s: <div class=qtext>%s</div>%s</li>",
				dashboardEsc(dashboardGet(q, "agent", nil)), dashboardEsc(dashboardGet(q, "pr", nil)),
				dashboardEsc(dashboardGet(q, "question", nil)), dashboardQuestionDetails(q))
		}
		agentQ = fmt.Sprintf("<h2>Questions for the coordinator (%d)</h2><ul>%s</ul>", len(awaiting), rows.String())
	}
	triage := newDashboardDict()
	Try(func() {
		data, err := os.ReadFile(filepath.Join(dashboardHere(), "triage.jsonl"))
		if err != nil {
			panic(FromOSError(err, ""))
		}
		if !utf8.Valid(data) {
			panic(&PyErr{Type: "UnicodeDecodeError", Msg: "invalid utf-8"})
		}
		text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
		for _, line := range remoteAgentsWindowsSplitLines(text) {
			t, err := JSONLoadsString(line)
			if err != nil {
				panic(err)
			}
			triage.Set(Idx(t, "n"), t)
		}
	}, "OSError", "ValueError")
	repo := P.Web
	prs := newDashboardDict()
	for _, pr := range dashboardIter(dashboardGet(s, "prs", []any{})) {
		prs.Set(Idx(pr, "number"), pr)
	}
	for _, row := range dashboardIter(dashboardLoad(filepath.Join(dashboardHere(), "train.json"), []any{})) {
		if !PyEqual(dashboardGet(row, "stage", nil), "waiting-capacity") {
			continue
		}
		n := Idx(row, "pr")
		pr := prs.Get(n, nil)
		if pr == nil {
			pr = NewMap("number", n, "title", dashboardGet(triage.Get(n, NewMap()), "title", ""))
		}
		if stage := dashboardGet(pr, "stage", nil); !dashboardIsDone(stage) {
			updated := pr.(*Map).Copy()
			updated.UpdateKV("stage", Idx(row, "stage"), "note", dashboardGet(row, "note", nil), "machine", "landing train")
			prs.Set(n, updated)
		}
	}
	prRow := func(i int, pr any) string {
		t := triage.Get(dashboardGet(pr, "number", nil), NewMap())
		stage := dashboardGet(pr, "stage", "")
		color := "#555"
		if st, ok := stage.(string); ok {
			if c, ok := dashboardStageColors[st]; ok {
				color = c
			}
		}
		icon := ""
		switch {
		case dashboardIsDone(stage):
			icon = dashboardOcticon(stage.(string))
		case Truthy(dashboardGet(t, "queue", nil)):
			icon = dashboardOcticon("queued")
		case Truthy(t):
			if Truthy(dashboardGet(t, "draft", nil)) {
				icon = dashboardOcticon("draft")
			} else {
				icon = dashboardOcticon("open")
			}
		}
		var gh []string
		if Truthy(t) && !dashboardIsDone(stage) {
			if stack := dashboardGet(t, "stack", nil); Truthy(stack) {
				if Truthy(dashboardGet(stack, "unknown", nil)) {
					gh = append(gh, "stack membership unknown")
				} else {
					gh = append(gh, fmt.Sprintf("stack #%s (%s/%s)", PyStr(Idx(stack, "number")),
						PyStr(Idx(stack, "position")), PyStr(Idx(stack, "size"))))
				}
			}
			gh = append(gh, dashboardLower(dashboardOr(dashboardGet(t, "merge", nil), "")))
			if Truthy(dashboardGet(t, "queue", nil)) {
				gh = append(gh, "queue: "+dashboardLower(Idx(t, "queue")))
			}
			if Truthy(dashboardGet(t, "unresolved", nil)) {
				gh = append(gh, PyStr(Idx(t, "unresolved"))+" open threads")
			}
		}
		if count := rounds.Get(dashboardGet(pr, "number", nil), nil); count != nil {
			gh = append(gh, PyStr(count)+" Copilot rounds")
		}
		var issues []string
		for _, n := range dashboardIter(dashboardGet(t, "issues", []any{})) {
			issues = append(issues, fmt.Sprintf("<a href='%s/issues/%s'>#%s</a>", repo, PyStr(n), PyStr(n)))
		}
		var ghText []string
		for _, x := range gh {
			if x != "" {
				ghText = append(ghText, x)
			}
		}
		number := dashboardEsc(dashboardGet(pr, "number", nil))
		return fmt.Sprintf("<tr><td>%d.</td><td><a href='%s/pull/%s'>#%s</a></td>", i, repo, number, number) +
			fmt.Sprintf("<td>%s</td><td>%s %s</td><td><span class=tag style='background:%s'>%s</span></td>",
				strings.Join(issues, " "), icon, dashboardEsc(dashboardGet(pr, "title", nil)), color, dashboardEsc(stage)) +
			fmt.Sprintf("<td><small>%s</small></td>", dashboardEsc(strings.Join(ghText, ", "))) +
			fmt.Sprintf("<td>%s</td><td>%s</td></tr>", dashboardEsc(dashboardGet(pr, "machine", nil)), dashboardEsc(dashboardGet(pr, "note", nil)))
	}
	bucket := func(pr any) string {
		t := triage.Get(dashboardGet(pr, "number", nil), NewMap())
		switch {
		case dashboardIsDone(dashboardGet(pr, "stage", nil)):
			return "done"
		case Truthy(dashboardGet(t, "queue", nil)):
			return "queue"
		case PyEqual(dashboardGet(pr, "stage", nil), "waiting-capacity"):
			return "waiting-capacity"
		case !Truthy(t):
			return "unknown"
		case Truthy(dashboardGet(t, "draft", nil)):
			return "draft"
		case PyEqual(dashboardGet(t, "merge", nil), "DIRTY"):
			return "conflict"
		}
		return "ready"
	}
	groups := [][2]string{
		{"queue", "In merge queue"},
		{"ready", "Ready (open, not draft)"},
		{"conflict", "Ready but conflicting with main"},
		{"waiting-capacity", "Waiting for readiness admission"},
		{"draft", "Draft"},
		{"unknown", "Other"},
	}
	by := map[string][]any{}
	for _, pr := range prs.Values() {
		b := bucket(pr)
		by[b] = append(by[b], pr)
	}
	const head = "<tr><th></th><th>PR</th><th>Issue</th><th>Title</th><th>Stage</th><th>GitHub</th><th>Machine</th><th>Note</th></tr>"
	var rows strings.Builder
	i := 0
	for _, group := range groups {
		members := by[group[0]]
		if len(members) == 0 {
			continue
		}
		fmt.Fprintf(&rows, "<tr><th colspan=8 style='padding-top:14px;color:#8ab4f8'>%s (%d)</th></tr>", group[1], len(members))
		for _, pr := range members {
			i++
			rows.WriteString(prRow(i, pr))
		}
	}
	done := dashboardSortedBy(by["done"], func(p any) any {
		number := Idx(p, "number")
		if n, ok := number.(int); ok {
			return -n
		}
		return -dashboardFloat(number)
	}, false)
	var doneRows strings.Builder
	for j, pr := range done {
		doneRows.WriteString(prRow(j+1, pr))
	}
	prTables := fmt.Sprintf("<table>%s%s</table>", head, rows.String()) +
		fmt.Sprintf("<details><summary><b>Merged / closed (%d)</b></summary><table>%s%s</table></details>", len(done), head, doneRows.String())
	hostNames := newDashboardDict()
	for _, key := range P.Hosts.Keys() {
		hostNames.Set(dashboardGet(P.Hosts.Get(key), "display", key), key)
	}
	live := dashboardGet(s, "hosts", NewMap())
	liveRows := func(m any) string {
		name := dashboardGet(m, "name", nil)
		liveMap, ok := live.(*Map)
		if !ok {
			panic(&PyErr{Type: "AttributeError", Msg: fmt.Sprintf("'%s' object has no attribute 'get'", pyTypeName(live))})
		}
		var found any = NewMap()
		if key, ok := hostNames.Get(name, name).(string); ok {
			if v, present := liveMap.Lookup(key); present {
				found = v
			}
		}
		if !Truthy(found) {
			return ""
		}
		h, ok := found.(*Map)
		if !ok {
			panic(&PyErr{Type: "AttributeError", Msg: fmt.Sprintf("'%s' object has no attribute 'get'", pyTypeName(found))})
		}
		if !Truthy(h.Get("reachable")) {
			return "<div><small>unreachable</small></div>"
		}
		var b strings.Builder
		for _, r := range dashboardIter(h.GetOr("leases", []any{})) {
			state := Idx(r, "state")
			color := "#455a64"
			if PyEqual(state, "held") || PyEqual(state, "running") {
				color = "#2e7d32"
			}
			mem, minUnit, unit, restarting := "", "", "", ""
			if Truthy(dashboardGet(r, "mem", nil)) {
				mem = " · " + dashboardEsc(Idx(r, "mem"))
			}
			if Truthy(dashboardGet(r, "id", nil)) {
				minUnit = " min"
			}
			if Truthy(dashboardGet(r, "unit", nil)) {
				unit = " · " + dashboardEsc(Idx(r, "unit"))
			}
			if Truthy(dashboardGet(r, "restarting", nil)) {
				restarting = " · restarting"
			}
			fmt.Fprintf(&b, "<div><span class=tag style='background:%s'>%s</span> %s <small>%s cores%s · %s%s%s%s</small>",
				color, dashboardEsc(state), dashboardEsc(Idx(r, "label")), dashboardEsc(Idx(r, "cores")), mem,
				dashboardEsc(Idx(r, "minutes")), minUnit, unit, restarting)
			for _, w := range dashboardIter(dashboardGet(r, "warnings", []any{})) {
				b.WriteString("<div><small>" + dashboardEsc(w) + "</small></div>")
			}
			b.WriteString("</div>")
		}
		out := b.String()
		if out == "" {
			out = "<div><small>no leases / heavy processes</small></div>"
		}
		return out + "<div><small>" + dashboardEsc(h.Get("summary")) + "</small></div>"
	}
	var machines strings.Builder
	for _, m := range dashboardIter(dashboardGet(s, "machines", []any{})) {
		color := "#757575"
		if PyEqual(dashboardGet(m, "status", nil), "busy") {
			color = "#2e7d32"
		}
		fmt.Fprintf(&machines, "<div class=card><b>%s</b> <small>%s</small><br>", dashboardEsc(dashboardGet(m, "name", nil)), dashboardEsc(dashboardGet(m, "os", nil)))
		fmt.Fprintf(&machines, "<span class=tag style='background:%s'>%s</span>", color, dashboardEsc(dashboardGet(m, "status", nil)))
		fmt.Fprintf(&machines, "<div>%s</div>%s</div>", dashboardEsc(dashboardGet(m, "task", nil)), liveRows(m))
	}
	certColors := map[string]string{
		"pass": "#2e7d32", "fail": "#c62828", "error": "#ef6c00", "running": "#6a1b9a",
		"queued": "#455a64", "skipped": "#9e9e9e", "superseded": "#9e9e9e",
	}
	certColor := func(status any) string {
		if s, ok := status.(string); ok {
			if c, ok := certColors[s]; ok {
				return c
			}
		}
		return "#555"
	}
	certs := dashboardIter(dashboardGet(s, "certs", []any{}))
	hosts := newDashboardDict()
	for _, c := range certs {
		if status := dashboardGet(c, "status", nil); PyEqual(status, "queued") || PyEqual(status, "running") {
			h := dashboardOr(dashboardGet(c, "host", nil), "?")
			list, _ := hosts.Get(h, nil).([]any)
			hosts.Set(h, append(list, c))
		}
	}
	var certHosts strings.Builder
	for _, h := range hosts.SortedKeys() {
		cs, _ := hosts.Get(h, nil).([]any)
		certHosts.WriteString("<div class=card><b>" + dashboardEsc(h) + "</b><br>")
		for _, c := range dashboardSortedBy(cs, func(c any) any { return !PyEqual(Idx(c, "status"), "running") }, false) {
			fmt.Fprintf(&certHosts, "<div><span class=tag style='background:%s'>%s</span> ", certColor(Idx(c, "status")), dashboardEsc(Idx(c, "status")))
			fmt.Fprintf(&certHosts, "#%s %s <small>%s since %s</small></div>", dashboardEsc(Idx(c, "pr")), dashboardEsc(Idx(c, "target")),
				dashboardEsc(dashboardGet(c, "sha", nil)), dashboardEsc(dashboardGet(c, "at", nil)))
		}
		certHosts.WriteString("</div>")
	}
	certHostsHTML := certHosts.String()
	if certHostsHTML == "" {
		certHostsHTML = "<p>No certification running.</p>"
	}
	var recent strings.Builder
	sortedCerts := dashboardSortedBy(certs, func(c any) any { return dashboardOr(dashboardGet(c, "at", nil), "") }, true)
	for _, c := range dashboardTailHead(sortedCerts, 30) {
		fmt.Fprintf(&recent, "<tr><td>#%s</td><td>%s</td><td>%s</td>", dashboardEsc(Idx(c, "pr")), dashboardEsc(Idx(c, "target")), dashboardEsc(dashboardGet(c, "sha", nil)))
		fmt.Fprintf(&recent, "<td><span class=tag style='background:%s'>%s</span></td><td>%s</td></tr>", certColor(Idx(c, "status")), dashboardEsc(Idx(c, "status")), dashboardEsc(dashboardGet(c, "at", nil)))
	}
	agentColors := map[string]string{"working": "#1565c0", "waiting": "#455a64", "done": "#2e7d32", "blocked": "#c62828"}
	agentRow := func(g any) string {
		color := "#555"
		if st, ok := dashboardGet(g, "status", nil).(string); ok {
			if c, ok := agentColors[st]; ok {
				color = c
			}
		}
		return fmt.Sprintf("<tr><td>%s</td><td><span class=tag style='background:%s'>%s</span></td>",
			dashboardEsc(Idx(g, "name")), color, dashboardEsc(dashboardGet(g, "status", nil))) +
			fmt.Sprintf("<td>%s</td><td>%s</td><td>%s</td><td><small>%s</small></td></tr>",
				dashboardEsc(dashboardGet(g, "pr", nil)), dashboardEsc(dashboardGet(g, "task", nil)),
				dashboardEsc(dashboardGet(g, "machine", nil)), dashboardEsc(dashboardGet(g, "at", nil)))
	}
	agentGroups := [][2]string{
		{"working", "Working"},
		{"waiting", "Waiting (CI, review, lane, certification)"},
		{"blocked", "Blocked"},
	}
	allAgents := dashboardSortedBy(dashboardIter(dashboardGet(s, "agents", []any{})), func(g any) any { return Idx(g, "name") }, false)
	var agents strings.Builder
	for _, group := range agentGroups {
		var gs []any
		for _, g := range allAgents {
			if PyEqual(dashboardGet(g, "status", nil), group[0]) {
				gs = append(gs, g)
			}
		}
		if len(gs) > 0 {
			fmt.Fprintf(&agents, "<tr><th colspan=6 style='padding-top:14px;color:#8ab4f8'>%s (%d)</th></tr>", group[1], len(gs))
			for _, g := range gs {
				agents.WriteString(agentRow(g))
			}
		}
	}
	var doneAgentList []any
	for _, g := range allAgents {
		if PyEqual(dashboardGet(g, "status", nil), "done") {
			doneAgentList = append(doneAgentList, g)
		}
	}
	doneAgents := dashboardSortedBy(doneAgentList, func(g any) any { return dashboardOr(dashboardGet(g, "at", nil), "") }, true)
	var agentsDone strings.Builder
	for _, g := range doneAgents {
		agentsDone.WriteString(agentRow(g))
	}
	var runs strings.Builder
	for _, r := range dashboardReversed(dashboardTail(dashboardIter(dashboardGet(s, "runs", []any{})), 12)) {
		fmt.Fprintf(&runs, "<tr><td>%s</td><td>%s</td><td><small>%s</small></td>", dashboardEsc(dashboardGet(r, "host", nil)),
			dashboardEsc(dashboardGet(r, "label", nil)), dashboardEsc(dashboardGet(r, "cmd", nil)))
		fmt.Fprintf(&runs, "<td>%s</td><td><small>%s</small></td></tr>", dashboardEsc(dashboardGet(r, "status", nil)), dashboardEsc(dashboardGet(r, "started", nil)))
	}
	var openQ, doneQ []any
	for _, q := range qs {
		if Truthy(dashboardGet(q, "answer", nil)) {
			doneQ = append(doneQ, q)
		} else {
			openQ = append(openQ, q)
		}
	}
	var qhtml strings.Builder
	for _, q := range openQ {
		fmt.Fprintf(&qhtml, "<div class='card q'><div><b>Q%s</b> %s</div>", dashboardEsc(Idx(q, "id")), dashboardEsc(dashboardGet(q, "pr", nil)))
		fmt.Fprintf(&qhtml, "<div class=qtext>%s</div>", dashboardEsc(Idx(q, "question")))
		qhtml.WriteString(dashboardQuestionDetails(q))
		if !dashboardReadOnly {
			fmt.Fprintf(&qhtml, "<form method=post action=/answer><input type=hidden name=id value='%s'>", dashboardEsc(Idx(q, "id")))
			fmt.Fprintf(&qhtml, "<input type=hidden name=token value='%s'>", dashboardAnswerToken)
			qhtml.WriteString("<textarea name=answer rows=3></textarea><button>Answer</button></form>")
		}
		qhtml.WriteString("</div>")
	}
	qhtmlText := qhtml.String()
	if qhtmlText == "" {
		qhtmlText = "<p>No open questions.</p>"
	}
	var dq strings.Builder
	for _, q := range dashboardTail(doneQ, 10) {
		fmt.Fprintf(&dq, "<li><b>Q%s</b><div class=qtext>%s</div>&rarr; <i class=qtext>%s</i></li>",
			dashboardEsc(Idx(q, "id")), dashboardEsc(Idx(q, "question")), dashboardEsc(Idx(q, "answer")))
	}
	var logHTML strings.Builder
	for _, entry := range dashboardReversed(dashboardTail(dashboardIter(dashboardGet(s, "log", []any{})), 40)) {
		pair := dashboardIter(entry)
		if len(pair) != 2 {
			if len(pair) < 2 {
				panic(ValueError(fmt.Sprintf("not enough values to unpack (expected 2, got %d)", len(pair))))
			}
			panic(ValueError(fmt.Sprintf("too many values to unpack (expected 2, got %d)", len(pair))))
		}
		fmt.Fprintf(&logHTML, "<li><small>%s</small> %s</li>", dashboardEsc(pair[0]), dashboardEsc(pair[1]))
	}
	counts := newDashboardDict()
	for _, pr := range prs.Values() {
		stage := dashboardGet(pr, "stage", nil)
		if dashboardIsDone(stage) {
			continue
		}
		prev, _ := counts.Get(stage, 0).(int)
		counts.Set(stage, prev+1)
	}
	var summaryParts []string
	for _, k := range counts.SortedKeys() {
		summaryParts = append(summaryParts, fmt.Sprintf("%s: %s", PyStr(k), PyStr(counts.Get(k, 0))))
	}
	summary := strings.Join(summaryParts, " · ")
	azure := azureBudgetStatus(P, time.Time{})
	azureLine := ""
	if !PyEqual(Idx(azure, "status"), "disabled") {
		azureLine = "<p>" + dashboardEsc(azureBudgetSummary(azure)) + "</p>"
	}
	return `<!doctype html><html><head><meta charset=utf-8>
<meta name=viewport content='width=device-width,initial-scale=1'><title>PR backlog coordinator</title>
<style>body{font:14px system-ui;margin:16px;background:#111;color:#ddd}a{color:#8ab4f8}
table{border-collapse:collapse;width:100%}td,th{border-bottom:1px solid #333;padding:4px 6px;text-align:left;vertical-align:top}
.tag{color:#fff;padding:1px 6px;border-radius:8px;font-size:12px;white-space:nowrap}.grid{display:flex;gap:8px;flex-wrap:wrap}
.qtext{white-space:pre-wrap;overflow-wrap:anywhere;margin:6px 0}.q textarea{width:100%;box-sizing:border-box}
.card{background:#1c1c1c;border:1px solid #333;border-radius:6px;padding:8px;min-width:220px;flex:1}
.q{border-color:#ef6c00}textarea{width:100%;background:#000;color:#ddd}h2{margin-top:22px}</style></head><body>
<h1>PR backlog coordinator</h1><nav><a href="/lifecycle">PR lifecycle</a> · <a href="/tests">Tests</a> · <a href="/efficiency">Efficiency</a></nav><div>Updated ` +
		dashboardEsc(dashboardGet(s, "updated", nil)) + ` — ` + dashboardEsc(dashboardGet(s, "headline", nil)) + `</div><div>` + dashboardEsc(summary) + `</div>
` + azureLine + `
<h2>Coordinator events</h2>` + dashboardEventsPanel() + `
` + dashboardReviewPanel(lifecycle) + `
<h2>PR dependency graph</h2><div><small>red arrow = waits for (conflicts with a queued PR or lane holder); ✕ = number of PRs it conflicts with; orange border = priority. Hover/click a PR for details. Updated ` +
		dashboardEsc(dashboardGet(dashboardGet(s, "graph", NewMap()), "at", nil)) + `</small></div>
<div style='overflow-x:auto'>` + dashboardGraphSvg(dashboardGet(s, "graph", NewMap())) + `</div>
<h2>Questions for you (` + strconv.Itoa(len(openQ)) + `)</h2>` + qhtmlText + `
` + agentQ + `
<h2>Active work</h2><table><tr><th>Agent</th><th>Status</th><th>PR / issue</th><th>Doing</th><th>Runs on</th><th>Updated</th></tr>` + agents.String() + `</table>
<details><summary><b>Finished (` + strconv.Itoa(len(doneAgents)) + `)</b></summary><table><tr><th>Agent</th><th>Status</th><th>PR / issue</th><th>Result</th><th>Ran on</th><th>Updated</th></tr>` + agentsDone.String() + `</table></details>
<details><summary>Remote test runs</summary><table><tr><th>Host</th><th>For</th><th>Command</th><th>Status</th><th>Started</th></tr>` + runs.String() + `</table></details>
<h2>GitHub Actions runners</h2>` + dashboardRunnersPanel(s) + `
<h2>Machines</h2><div><small>live leases/processes as of ` + dashboardEsc(dashboardGet(s, "hosts_at", nil)) + `</small></div><div class=grid>` + machines.String() + `</div>
<h2>Certification queue (one run per host)</h2><div class=grid>` + certHostsHTML + `</div>
<details><summary>Recent certification results</summary><table><tr><th>PR</th><th>OS</th><th>SHA</th><th>Result</th><th>At</th></tr>` + recent.String() + `</table></details>
<h2>Pull requests</h2>` + prTables + `
<h2>Answered</h2><ul>` + dq.String() + `</ul><h2>Log</h2><ul>` + logHTML.String() + `</ul>` + dashboardKeepDrafts + `</body></html>`
}

// dashboardTailHead is seq[:n].
func dashboardTailHead(list []any, n int) []any {
	if len(list) > n {
		return list[:n]
	}
	return list
}

// ---- HTTP ----

func dashboardSend(w http.ResponseWriter, code int, body, ctype string) {
	if ctype == "" {
		ctype = "text/html; charset=utf-8"
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	w.WriteHeader(code)
	io.WriteString(w, body)
}

// dashboardSendError is BaseHTTPRequestHandler.send_error for methods
// without a do_METHOD handler.
func dashboardSendError(w http.ResponseWriter, method string) {
	body := fmt.Sprintf(`<!DOCTYPE HTML>
<html lang="en">
    <head>
        <meta charset="utf-8">
        <title>Error response</title>
    </head>
    <body>
        <h1>Error response</h1>
        <p>Error code: 501</p>
        <p>Message: Unsupported method (%s).</p>
        <p>Error code explanation: 501 - Server does not support this operation.</p>
    </body>
</html>
`, HTMLEscapeNoQuote(pyStrRepr(method)))
	h := w.Header()
	h.Set("Connection", "close")
	h.Set("Content-Type", "text/html;charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusNotImplemented)
	if method != "HEAD" {
		io.WriteString(w, body)
	}
}

// dashboardHandler is Handler (do_GET / do_POST).
type dashboardHandler struct{}

func (dashboardHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.RequestURI
	switch r.Method {
	case "GET":
		dashboardDoGet(w, path)
	case "POST":
		dashboardDoPost(w, r, path)
	default:
		dashboardSendError(w, r.Method)
	}
}

func dashboardDoGet(w http.ResponseWriter, path string) {
	switch path {
	case "/state.json":
		payload := NewMap("state", dashboardLoad(dashboardState(), NewMap()), "questions", dashboardLoad(dashboardQuestions(), []any{}))
		if Truthy(P.Get("dashboard", "show_agent_questions", false)) {
			payload.Set("agent_questions", dashboardLoad(dashboardAgentQuestions(), []any{}))
		}
		dashboardSend(w, 200, JSONCompact(payload), "application/json")
	case "/lifecycle":
		dashboardSend(w, 200, lifecyclePagePage(), "")
	case "/tests":
		dashboardSend(w, 200, testsPagePage(), "")
	case "/efficiency":
		dashboardSend(w, 200, efficiencyReportDashboardPage(P.Data), "")
	case "/":
		dashboardSend(w, 200, strings.ReplaceAll(dashboardPage(), "__REPO_WEB__", P.Web), "")
	default:
		dashboardSend(w, 404, "not found", "")
	}
}

// dashboardPyInt is int(text) for a header value (ValueError otherwise).
func dashboardPyInt(text string) (int, bool) {
	s := strings.TrimFunc(text, remoteAgentsWindowsIsSpace)
	if s == "" || strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") {
		return 0, false
	}
	body := strings.TrimLeft(s, "+-")
	if len(s)-len(body) > 1 || strings.HasPrefix(body, "_") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.ReplaceAll(s, "_", ""))
	return n, err == nil
}

// dashboardUnquote is urllib.parse.unquote(s) with errors="replace".
func dashboardUnquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var raw []byte
	isHex := func(c byte) bool {
		return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			v, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
			raw = append(raw, byte(v))
			i += 2
			continue
		}
		raw = append(raw, s[i])
	}
	return remoteAgentsWindowsDecodeReplace(string(raw))
}

// dashboardParseQS is urllib.parse.parse_qs(s) (separator "&", blank values
// dropped).
func dashboardParseQS(s string) map[string][]string {
	out := map[string][]string{}
	for _, part := range strings.Split(s, "&") {
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok || value == "" {
			continue
		}
		name = dashboardUnquote(strings.ReplaceAll(name, "+", " "))
		value = dashboardUnquote(strings.ReplaceAll(value, "+", " "))
		out[name] = append(out[name], value)
	}
	return out
}

func dashboardDoPost(w http.ResponseWriter, r *http.Request, path string) {
	if path != "/answer" || dashboardReadOnly {
		dashboardSend(w, 404, "not found", "")
		return
	}
	header := r.Header.Get("Content-Length")
	if _, present := r.Header["Content-Length"]; !present {
		header = "0"
	}
	length, ok := dashboardPyInt(header)
	if !ok {
		dashboardSend(w, 400, "invalid answer", "")
		return
	}
	if !(0 < length && length <= 20000) {
		dashboardSend(w, 400, "invalid answer length", "")
		return
	}
	body := make([]byte, length)
	n, _ := io.ReadFull(r.Body, body)
	body = body[:n]
	if !utf8.Valid(body) {
		dashboardSend(w, 400, "invalid answer", "")
		return
	}
	form := dashboardParseQS(string(body))
	first := func(key string) string {
		if v := form[key]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	if subtle.ConstantTimeCompare([]byte(first("token")), []byte(dashboardAnswerToken)) != 1 {
		dashboardSend(w, 403, "invalid answer token", "")
		return
	}
	qid := first("id")
	answer := strings.TrimFunc(first("answer"), remoteAgentsWindowsIsSpace)
	if answer == "" {
		dashboardSend(w, 400, "answer is required", "")
		return
	}
	Questions(false, func(qs []any) []any {
		for _, q := range qs {
			if PyStr(Idx(q, "id")) == qid && !Truthy(dashboardGet(q, "answer", nil)) {
				m := q.(*Map)
				m.Set("answer", answer)
				m.Set("answered_at", Strftime("%Y-%m-%d %H:%M", app.Clock.Now()))
			}
		}
		return qs
	})
	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusSeeOther)
}

// dashboardListenError converts a listen failure to Python's OSError text.
func dashboardListenError(err error) *PyErr {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		text := errno.Error()
		if text != "" {
			r, size := utf8.DecodeRuneInString(text)
			text = string(unicode.ToUpper(r)) + text[size:]
		}
		return &PyErr{Type: "OSError", Msg: fmt.Sprintf("[Errno %d] %s", int(errno), text), Cause: err}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return &PyErr{Type: "OSError", Msg: "[Errno 8] nodename nor servname provided, or not known", Cause: err}
	}
	return &PyErr{Type: "OSError", Msg: err.Error(), Cause: err}
}

func dashboardMain(argv []string) int {
	parser := NewParser("Serve all coordinator dashboard pages.")
	parser.Add("--bind").SetDefault(P.Get("dashboard", "host", "127.0.0.1"))
	parser.Add("--port").SetType("int").SetDefault(P.Get("dashboard", "port", 8787))
	parser.Add("--read-only").SetAction("store_true").SetDefault(!Truthy(P.Get("dashboard", "allow_answers", false)))
	args := parser.Parse(argv)
	dashboardReadOnly = args.Bool("read_only")
	bind := PyStr(args["bind"])
	port, _ := AsInt(args["port"])
	listener, err := net.Listen("tcp4", net.JoinHostPort(bind, strconv.Itoa(port)))
	if err != nil {
		panic(dashboardListenError(err))
	}
	defer listener.Close()
	fmt.Fprintf(app.Stdout, "Dashboard: http://%s:%d\n", bind, listener.Addr().(*net.TCPAddr).Port)
	flushStdout()
	server := &http.Server{Handler: dashboardHandler{}, ErrorLog: log.New(io.Discard, "", 0)}
	if err := server.Serve(listener); err != nil {
		panic(dashboardListenError(err))
	}
	return 0
}

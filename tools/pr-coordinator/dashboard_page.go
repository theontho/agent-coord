package prcoord

// The dashboard's main page: PRs, questions, agents, hosts, runners,
// certification, events and the PR dependency graph.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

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

func dashboardOcticon(name string) string {
	icon := dashboardOcticons[name]
	return fmt.Sprintf("<svg title='%s' width=16 height=16 viewBox='0 0 16 16' style='vertical-align:text-bottom' "+
		"fill='%s'><title>%s</title><path d='%s'/></svg>", name, icon[0], name, icon[1])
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

// numText formats a number without a needless fraction or exponent.
func numText(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// deref is the string p points to, or "".
func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// colorOr is colors[key], or #555.
func colorOr(colors map[string]string, key string) string {
	if c, ok := colors[key]; ok {
		return c
	}
	return "#555"
}

// newestFirst sorts by at, newest first, keeping the order of equal ones.
func newestFirst[T any](items []T, at func(T) string) []T {
	out := slices.Clone(items)
	slices.SortStableFunc(out, func(a, b T) int { return strings.Compare(at(b), at(a)) })
	return out
}

func reversed[T any](items []T) []T {
	out := slices.Clone(items)
	slices.Reverse(out)
	return out
}

func isDone(stage string) bool { return stage == "merged" || stage == "closed" }

// ---- graph ----

// dashboardGraphSvg draws the layered SVG (queued/lane → waiting →
// conflicting → free) with hover/click details and a conflict matrix.
func dashboardGraphSvg(g *Graph) string {
	if len(g.Nodes) == 0 {
		return "<p>No graph yet.</p>"
	}
	nodes := map[int]*GraphNode{}
	for i := range g.Nodes {
		nodes[g.Nodes[i].N] = &g.Nodes[i]
	}
	conflicted, waiting := make(map[int]bool, len(nodes)), make(map[int]bool, len(g.Waits))
	degByNode := make(map[int]int, len(nodes))
	for _, c := range g.Conflicts {
		conflicted[c.A], conflicted[c.B] = true, true
		degByNode[c.A]++
		if c.B != c.A {
			degByNode[c.B]++
		}
	}
	for _, w := range g.Waits {
		waiting[w.From] = true
	}
	col := func(n int) int {
		switch v := nodes[n]; {
		case deref(v.Queue) != "" || v.Holder:
			return 0
		case waiting[n]:
			return 1
		case conflicted[n]:
			return 2
		}
		return 3
	}
	numbers := slices.Sorted(maps.Keys(nodes))
	var colOrder []int
	cols := map[int][]int{}
	for _, n := range numbers {
		c := col(n)
		if _, ok := cols[c]; !ok {
			colOrder = append(colOrder, c)
		}
		cols[c] = append(cols[c], n)
	}
	const W, H, CW, RH = 270, 38, 330, 50
	type point struct{ x, y int }
	pos := map[int]point{}
	var placed []int
	longest := 0
	for _, c := range colOrder {
		for i, n := range cols[c] {
			pos[n] = point{20 + c*CW, 44 + i*RH}
			placed = append(placed, n)
		}
		longest = max(longest, len(cols[c]))
	}
	var out strings.Builder
	fmt.Fprintf(&out, "<div style='display:flex;gap:12px;align-items:flex-start'><svg id=pg width='%d' height='%d' "+
		"style='background:#151515;border-radius:6px;flex:none'>", 20+4*CW, 64+longest*RH)
	out.WriteString("<defs><marker id='arr' markerWidth='9' markerHeight='9' refX='9' refY='4.5' orient='auto'>" +
		"<path d='M0,0 L9,4.5 L0,9 z' fill='#ef5350'/></marker></defs>")
	for i, title := range []string{"① In queue / holding lane", "② Waiting on ①", "③ Conflicts with others", "④ Free to land"} {
		fmt.Fprintf(&out, "<text x='%d' y='24' fill='#bbb' font-size='14'>%s</text>", 20+i*CW, title)
	}
	for _, w := range g.Waits {
		p1, ok1 := pos[w.From]
		p2, ok2 := pos[w.To]
		if !ok1 || !ok2 {
			continue // a wait on a PR the graph does not show
		}
		fmt.Fprintf(&out, "<path class='wait' data-a='%d' data-b='%d' d='M%d,%d C%d,%d "+
			"%d,%d %d,%d' fill='none' stroke='#ef5350' stroke-opacity='.55' "+
			"stroke-width='1.6' marker-end='url(#arr)'/>",
			w.From, w.To, p1.x, p1.y+H/2, p1.x-40, p1.y+H/2, p2.x+W+40, p2.y+H/2, p2.x+W, p2.y+H/2)
	}
	for _, n := range placed {
		p, v := pos[n], nodes[n]
		fill, tag := "#2e3b2e", "ready"
		switch {
		case deref(v.Queue) != "":
			fill, tag = "#1565c0", "queued"
		case v.Holder:
			fill, tag = "#6a1b9a", "holds lane"
		case v.Draft:
			fill, tag = "#37474f", "draft"
		case deref(v.Merge) == "DIRTY":
			tag = "conflicts w/ main"
		}
		stroke := "#888"
		if slices.Contains(v.Labels, P.Cfg.Labels.Priority) {
			stroke = "#ff9800"
		}
		deg := degByNode[n]
		degText := ""
		if deg != 0 {
			degText = " · " + strconv.Itoa(deg) + " ✕"
		}
		fmt.Fprintf(&out, "<g class='node' data-n='%d' style='cursor:pointer'>"+
			"<rect x='%d' y='%d' width='%d' height='%d' rx='6' fill='%s' stroke='%s' stroke-width='2'/>"+
			"<text x='%d' y='%d' fill='#fff' font-size='13' font-weight='bold'>#%d · %s"+
			"%s</text>"+
			"<text x='%d' y='%d' fill='#ddd' font-size='12'>%s</text></g>",
			n, p.x, p.y, W, H, fill, stroke, p.x+8, p.y+16, n, esc(tag), degText,
			p.x+8, p.y+31, esc(runePrefix(v.Title, 40)))
	}
	out.WriteString("</svg><div id=pgd class=card style='min-width:320px;max-width:420px;position:sticky;top:8px'>" +
		"<b>Hover or click a PR</b><br><small>Shows what it waits for and every PR it conflicts with, with files.</small></div></div>")
	titles := make(map[int]string, len(nodes))
	for n, v := range nodes {
		titles[n] = v.Title
	}
	conflicts := slices.Clone(g.Conflicts)
	for i := range conflicts {
		conflicts[i].Files = nonNilSlice(conflicts[i].Files)
	}
	data, _ := state.Marshal(struct {
		Titles    map[int]string  `json:"titles"`
		Conflicts []GraphConflict `json:"conflicts"`
		Waits     []GraphWait     `json:"waits"`
	}{titles, nonNilSlice(conflicts), nonNilSlice(g.Waits)})
	out.WriteString("<details id=pgcm style='margin-top:8px'><summary><b>Conflict matrix</b> (hover a cell for files)</summary><div id=pgcmt></div></details>")
	out.WriteString("<script>const PG=" + strings.ReplaceAll(string(data), "</", `<\/`) + dashboardGraphScript)
	return out.String()
}

const dashboardGraphScript = `;
(function(){const svg=document.getElementById('pg'),det=document.getElementById('pgd'),cm=document.getElementById('pgcm'),cmt=document.getElementById('pgcmt');let pinned=null,cmBuilt=false;
function esc(s){return String(s).replace(/[&<>]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;'}[c]));}
function escAttr(s){return String(s).replace(/[&<>'"]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;',"'":'&#39;','"':'&quot;'}[c]));}
const waitsFor=new Map(),blocking=new Map(),conflictsBy=new Map();
for(const x of PG.waits){
 let a=waitsFor.get(x.from);if(!a){a=[];waitsFor.set(x.from,a);}a.push('#'+x.to);
 let b=blocking.get(x.to);if(!b){b=[];blocking.set(x.to,b);}b.push('#'+x.from);
}
for(const c of PG.conflicts){
 let a=conflictsBy.get(c.a);if(!a){a=[];conflictsBy.set(c.a,a);}a.push({o:c.b,files:c.files});
 let b=conflictsBy.get(c.b);if(!b){b=[];conflictsBy.set(c.b,b);}b.push({o:c.a,files:c.files});
}
const nodes=[...svg.querySelectorAll('.node')].map(g=>({g,n:+g.dataset.n}));
const waits=[...svg.querySelectorAll('.wait')].map(p=>({p,a:+p.dataset.a,b:+p.dataset.b}));
function show(n){const rel=new Set([n]);let h='<b>#'+n+'</b> '+esc(PG.titles[n]||'')+'<br>';
 const w=waitsFor.get(n);if(w&&w.length)h+='<p><b style=color:#ef5350>Waits for</b> '+w.join(', ')+'</p>';
 const wb=blocking.get(n);if(wb&&wb.length)h+='<p><b>Blocking</b> '+wb.join(', ')+'</p>';
 const cs=conflictsBy.get(n)||[];h+='<p><b>Conflicts ('+cs.length+')</b></p><ul style=padding-left:16px>';
 for(const c of cs){const o=c.o;rel.add(o);h+='<li><a href="__REPO_WEB__/pull/'+o+'">#'+o+'</a> '+esc((PG.titles[o]||'').slice(0,50))+'<br><small>'+c.files.map(esc).join('<br>')+'</small></li>';}
 h+='</ul><a href="__REPO_WEB__/pull/'+n+'">Open #'+n+' on GitHub</a>';det.innerHTML=h;
 for(const item of nodes)item.g.style.opacity=rel.has(item.n)?1:.25;
 for(const item of waits){const on=item.a===n||item.b===n;item.p.style.strokeOpacity=on?1:.08;item.p.style.strokeWidth=on?3:1.6;}}
function clear(){for(const item of nodes)item.g.style.opacity=1;for(const item of waits){item.p.style.strokeOpacity=.55;item.p.style.strokeWidth=1.6;}}
for(const item of nodes){const g=item.g,n=item.n;
 g.addEventListener('mouseenter',()=>{if(!pinned)show(n);});
 g.addEventListener('mouseleave',()=>{if(!pinned)clear();});
 g.addEventListener('click',()=>{if(pinned===n){pinned=null;clear();}else{pinned=n;show(n);}});}
if(cm&&cmt)cm.addEventListener('toggle',()=>{if(!cm.open||cmBuilt)return;cmBuilt=true;
 const ns=[...conflictsBy.keys()].sort((a,b)=>a-b);
 const pair=(a,b)=>a<b?a+':'+b:b+':'+a;
 const files=new Map();for(const c of PG.conflicts)files.set(pair(c.a,c.b),c.files);
 const parts=["<table style='width:auto;font-size:12px'><tr><th></th>"];
 for(const n of ns)parts.push('<th>#'+n+'</th>');
 parts.push('</tr>');
 for(const r of ns){
  parts.push("<tr><th title='"+escAttr(PG.titles[r]||'')+"'>#"+r+'</th>');
  for(const c of ns){
   if(r===c)parts.push("<td style='background:#2a2a2a'></td>");
   else{const f=files.get(pair(r,c));
    if(f&&f.length)parts.push("<td title='"+escAttr(f.join('\n'))+"' style='background:#b71c1c;text-align:center'>"+f.length+'</td>');
    else parts.push('<td></td>');}}
  parts.push('</tr>');}
 parts.push('</table>');cmt.innerHTML=parts.join('');});})();</script>`

// ---- runners ----

// sumValues is the total of a count map.
func sumValues(m map[string]float64) float64 {
	total := 0.0
	for _, v := range m {
		total += v
	}
	return total
}

func dashboardRunnersPanel(s *state.State) string {
	u := s.Runners
	if u == nil {
		return "<p>No runner data yet.</p>"
	}
	var rows strings.Builder
	oses := slices.Sorted(maps.Keys(u.Running))
	for o := range u.Waiting {
		if _, ok := u.Running[o]; !ok {
			oses = append(oses, o)
		}
	}
	slices.Sort(oses)
	for _, o := range oses {
		fmt.Fprintf(&rows, "<tr><td>%s</td><td>%s</td><td>%s</td></tr>", esc(o), numText(u.Running[o]), numText(u.Waiting[o]))
	}
	kindKeys := slices.Sorted(maps.Keys(u.ByKind))
	slices.SortStableFunc(kindKeys, func(a, b string) int { return cmp.Compare(u.ByKind[b], u.ByKind[a]) })
	kinds := "none"
	if len(kindKeys) > 0 {
		parts := make([]string, len(kindKeys))
		for i, k := range kindKeys {
			parts[i] = esc(k) + ": " + numText(u.ByKind[k])
		}
		kinds = strings.Join(parts, ", ")
	}
	waits := "none"
	if len(u.OldestWaitMin) > 0 {
		var parts []string
		for _, k := range slices.Sorted(maps.Keys(u.OldestWaitMin)) {
			parts = append(parts, esc(k)+" "+numText(u.OldestWaitMin[k])+" min")
		}
		waits = strings.Join(parts, ", ")
	}
	return fmt.Sprintf("<div class=grid><div class=card><b>Hosted runner jobs</b> <small>as of %s</small>", esc(u.At)) +
		fmt.Sprintf("<table style='width:auto'><tr><th>OS</th><th>Running</th><th>Waiting</th></tr>%s", rows.String()) +
		fmt.Sprintf("<tr><th>Total</th><th>%s</th><th>%s</th></tr></table>", numText(sumValues(u.Running)), numText(sumValues(u.Waiting))) +
		fmt.Sprintf("<div><small>Running by kind: %s</small></div><div><small>Longest wait: %s</small></div></div>", kinds, waits) +
		fmt.Sprintf("<div class=card>%s</div></div>", dashboardRunnerSparkline(lastN(s.RunnerHistory, 120)))
}

// dashboardRunnerSparkline plots running and waiting jobs over time.
func dashboardRunnerSparkline(hist []state.RunnerSample) string {
	if len(hist) == 0 {
		return ""
	}
	const W, H = 480, 60
	limit := P.Cfg.Dashboard.RunnerLimit
	peak := math.Inf(-1)
	for _, h := range hist {
		peak = math.Max(peak, h.Running+h.Waiting)
	}
	mx := math.Max(math.Max(peak, limit), 1)
	denom := math.Max(float64(len(hist)-1), 1)
	y := func(v float64) string { return FormatFloat(H-v*H/mx, 1) }
	pts := func(value func(state.RunnerSample) float64) string {
		parts := make([]string, len(hist))
		for i, h := range hist {
			parts[i] = FormatFloat(float64(i)*W/denom, 1) + "," + y(value(h))
		}
		return strings.Join(parts, " ")
	}
	limitLine := ""
	if limit != 0 {
		limitLine = fmt.Sprintf("<line x1=0 x2=%d y1=%s y2=%s stroke='#555' stroke-dasharray='4,3'/>", W, y(limit), y(limit)) +
			fmt.Sprintf("<text x=4 y=%s fill='#888' font-size=10>%s runner limit</text>",
				FormatFloat(math.Max(10, H-limit*H/mx-3), 1), numText(limit))
	}
	return fmt.Sprintf("<svg width=%d height=%d style='background:#151515'>", W, H+14) + limitLine +
		fmt.Sprintf("<polyline fill=none stroke='#66bb6a' stroke-width=2 points='%s'/><polyline fill=none stroke='#ef5350' stroke-width=2 points='%s'/>",
			pts(func(h state.RunnerSample) float64 { return h.Running }), pts(func(h state.RunnerSample) float64 { return h.Waiting })) +
		fmt.Sprintf("<text x=4 y=%d fill='#888' font-size=10>%s → %s: green running, red waiting</text></svg>",
			H+12, esc(hist[0].At), esc(hist[len(hist)-1].At))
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

func dashboardEventsPanel(j *Journal) string {
	consumers := map[string]Consumer{eventsDefaultConsumer: {}}
	maps.Copy(consumers, j.Consumers)
	var statuses strings.Builder
	for _, name := range slices.Sorted(maps.Keys(consumers)) {
		row := consumers[name]
		last := row.LastConsumed
		if last == "" {
			last = "never"
		}
		fmt.Fprintf(&statuses, "<li><b>%s</b>: last consumed %s · %d pending</li>", esc(name), esc(last), len(j.Events)-row.Cursor)
	}
	var recent strings.Builder
	for _, e := range reversed(lastN(j.Events, 20)) {
		fmt.Fprintf(&recent, "<li><small>%s</small> %s</li>", esc(e.At), esc(e.Message))
	}
	resumed := 0
	for _, e := range j.Events {
		if strings.HasPrefix(e.ID, "owner-resume:") {
			resumed++
		}
	}
	heartbeat := "never"
	if j.Supervisor != nil && j.Supervisor.LastHeartbeat != "" {
		heartbeat = j.Supervisor.LastHeartbeat
	}
	out := fmt.Sprintf("<p>Last supervisor heartbeat: %s · Owner-resume incidents: %d</p><ul>%s</ul>",
		esc(heartbeat), resumed, statuses.String())
	if recent.Len() > 0 {
		out += "<ul>" + recent.String() + "</ul>"
	}
	return out
}

// dashboardReviewPanel reports Copilot review rounds; empty without
// weekly figures.
func dashboardReviewPanel(l dashboardLifecycle) string {
	weekly := l.WeeklyReviews
	if weekly == nil {
		return ""
	}
	report := "No tracked merges in the last 7 days."
	if weekly.PRs != 0 {
		p90 := ""
		if weekly.P90 != nil {
			p90 = strconv.Itoa(*weekly.P90)
		}
		report = fmt.Sprintf("Tracked merges, last 7 days: p90 %s rounds; %d/%d (%s%%) with 4+ rounds.",
			p90, weekly.FourOrMore, weekly.PRs, FormatFloat(float64(weekly.FourOrMore)/float64(weekly.PRs)*100, 0))
	}
	var escalated strings.Builder
	for _, row := range l.ReviewRounds {
		if row.Merged == nil && row.Rounds >= lifecycleModelReviewEscalation {
			fmt.Fprintf(&escalated, "<li><a href='%s/pull/%d'>PR #%d</a>: %d Copilot review rounds</li>",
				esc(P.Web), row.PR, row.PR, row.Rounds)
		}
	}
	return fmt.Sprintf("<h2>Copilot review rounds</h2><p>%s</p><ul>%s</ul>", report, escalated.String())
}

// dashboardQuestionDetails is a question's age, what it blocks and its
// default.
func dashboardQuestionDetails(q state.Question) string {
	age := "Age unknown"
	if asked, ok := lcInstant(q.Asked); ok && q.Asked != "" {
		minutes := max(int(math.Floor((UnixNow()-float64(asked))/60)), 0)
		if minutes < 60 {
			age = fmt.Sprintf("Open %dm", minutes)
		} else {
			age = fmt.Sprintf("Open %dh %dm", minutes/60, minutes%60)
		}
	}
	details := "<small>" + age + "</small>"
	if q.Blocks != "" {
		details += "<p>Blocks: " + esc(q.Blocks) + "</p>"
	}
	if q.Default != "" {
		details += "<p>Default if unanswered: " + esc(q.Default) + "</p>"
	}
	return details
}

// dashboardMainPage renders the main page from the data files (read-only).
func dashboardMainPage() (string, error) {
	return dashboardMainPageWithReadOnly(true)
}

// dashboardMainPageWithReadOnly renders the main page from the data files,
// using the (mtime, size) response cache when inputs are unchanged.
func dashboardMainPageWithReadOnly(readOnly bool) (string, error) {
	entry, err := dashboardGetMainPageEntry(readOnly)
	if err != nil {
		return "", err
	}
	return entry.body, nil
}

// dashboardRenderMainPageUncached renders the main page directly from disk and
// reports whether open questions/active agents require minute-bucket expiry
// and any sub-day Azure budget freshness deadline.
func dashboardRenderMainPageUncached(readOnly bool) (page string, hasTimeSensitive bool, hasAzure bool, expiresAt time.Time, err error) {
	d, err := loadDashboardData()
	if err != nil {
		return "", false, false, time.Time{}, err
	}
	for _, q := range d.Questions {
		if q.Answer == "" && q.Asked != "" {
			hasTimeSensitive = true
			break
		}
	}
	if !hasTimeSensitive && P.Cfg.Dashboard.ShowAgentQuestions {
		for _, q := range d.AgentQuestions {
			if q.Answer == "" && q.Asked != "" {
				hasTimeSensitive = true
				break
			}
		}
	}
	if !hasTimeSensitive && d.State != nil {
		for _, a := range d.State.Agents {
			if a.Status == "working" || a.Status == "waiting" {
				hasTimeSensitive = true
				break
			}
		}
	}
	if P.Cfg.AzureBudget.Subscription != "" {
		hasAzure = true
		_, expiresAt = azureBudgetStatusWithExpiry(P, app.Clock.Now().UTC())
	}
	raw, err := d.page(readOnly)
	if err != nil {
		return "", false, false, time.Time{}, err
	}
	return strings.ReplaceAll(raw, "__REPO_WEB__", P.Web), hasTimeSensitive, hasAzure, expiresAt, nil
}

// dashboardPRs is the tracked PRs, in order, with the landing train's
// PRs waiting for readiness capacity.
func (d *dashboardData) dashboardPRs() []state.PR {
	prs := slices.Clone(d.State.PRs)
	idxByPR := make(map[int]int, len(prs))
	for i, pr := range prs {
		if _, exists := idxByPR[pr.Number]; !exists {
			idxByPR[pr.Number] = i
		}
	}
	for _, row := range d.Train {
		if row.Stage != "waiting-capacity" {
			continue
		}
		i, ok := idxByPR[row.PR]
		if !ok {
			pr := state.PR{Number: row.PR}
			if t := d.Triage[row.PR]; t != nil {
				pr.Title = t.Title
			}
			i = len(prs)
			prs = append(prs, pr)
			idxByPR[row.PR] = i
		}
		if !isDone(prs[i].Stage) {
			prs[i].Stage, prs[i].Note, prs[i].Machine = row.Stage, row.Note, "landing train"
		}
	}
	return prs
}

// bucket is the PR's group on the page.
func (d *dashboardData) bucket(pr state.PR) string {
	t := d.Triage[pr.Number]
	switch {
	case isDone(pr.Stage):
		return "done"
	case t != nil && deref(t.Queue) != "":
		return "queue"
	case pr.Stage == "waiting-capacity":
		return "waiting-capacity"
	case t == nil:
		return "unknown"
	case t.Draft:
		return "draft"
	case t.Merge == "DIRTY":
		return "conflict"
	}
	return "ready"
}

// prRow is the PR's table row, numbered i.
func (d *dashboardData) prRow(i int, pr state.PR, rounds map[int]int) string {
	t := d.Triage[pr.Number]
	icon := ""
	switch {
	case isDone(pr.Stage):
		icon = dashboardOcticon(pr.Stage)
	case t == nil:
	case deref(t.Queue) != "":
		icon = dashboardOcticon("queued")
	case t.Draft:
		icon = dashboardOcticon("draft")
	default:
		icon = dashboardOcticon("open")
	}
	var gh []string
	if t != nil && !isDone(pr.Stage) {
		if s := t.Stack; s != nil {
			if s.Unknown {
				gh = append(gh, "stack membership unknown")
			} else {
				gh = append(gh, fmt.Sprintf("stack #%d (%d/%d)", s.Number, s.Position, s.Size))
			}
		}
		gh = append(gh, strings.ToLower(t.Merge))
		if q := deref(t.Queue); q != "" {
			gh = append(gh, "queue: "+strings.ToLower(q))
		}
		if t.Unresolved != 0 {
			gh = append(gh, strconv.Itoa(t.Unresolved)+" open threads")
		}
	}
	if count, ok := rounds[pr.Number]; ok {
		gh = append(gh, strconv.Itoa(count)+" Copilot rounds")
	}
	gh = slices.DeleteFunc(gh, func(s string) bool { return s == "" })
	var issues []string
	if t != nil {
		for _, n := range t.Issues {
			issues = append(issues, fmt.Sprintf("<a href='%s/issues/%d'>#%d</a>", P.Web, n, n))
		}
	}
	return fmt.Sprintf("<tr><td>%d.</td><td><a href='%s/pull/%d'>#%d</a></td>", i, P.Web, pr.Number, pr.Number) +
		fmt.Sprintf("<td>%s</td><td>%s %s</td><td><span class=tag style='background:%s'>%s</span></td>",
			strings.Join(issues, " "), icon, esc(pr.Title), colorOr(dashboardStageColors, pr.Stage), esc(pr.Stage)) +
		fmt.Sprintf("<td><small>%s</small></td>", esc(strings.Join(gh, ", "))) +
		fmt.Sprintf("<td>%s</td><td>%s</td></tr>", esc(pr.Machine), esc(pr.Note))
}

// prTables is the open PRs by group and the merged or closed ones.
func (d *dashboardData) prTables(prs []state.PR) string {
	rounds := map[int]int{}
	for _, row := range d.Lifecycle.ReviewRounds {
		rounds[row.PR] = row.Rounds
	}
	by := map[string][]state.PR{}
	for _, pr := range prs {
		b := d.bucket(pr)
		by[b] = append(by[b], pr)
	}
	const head = "<tr><th></th><th>PR</th><th>Issue</th><th>Title</th><th>Stage</th><th>GitHub</th><th>Machine</th><th>Note</th></tr>"
	var rows strings.Builder
	i := 0
	for _, group := range [][2]string{
		{"queue", "In merge queue"},
		{"ready", "Ready (open, not draft)"},
		{"conflict", "Ready but conflicting with main"},
		{"waiting-capacity", "Waiting for readiness admission"},
		{"draft", "Draft"},
		{"unknown", "Other"},
	} {
		members := by[group[0]]
		if len(members) == 0 {
			continue
		}
		fmt.Fprintf(&rows, "<tr><th colspan=8 style='padding-top:14px;color:#8ab4f8'>%s (%d)</th></tr>", group[1], len(members))
		for _, pr := range members {
			i++
			rows.WriteString(d.prRow(i, pr, rounds))
		}
	}
	done := slices.Clone(by["done"])
	slices.SortStableFunc(done, func(a, b state.PR) int { return cmp.Compare(b.Number, a.Number) })
	var doneRows strings.Builder
	for j, pr := range done {
		doneRows.WriteString(d.prRow(j+1, pr, rounds))
	}
	return fmt.Sprintf("<table>%s%s</table>", head, rows.String()) +
		fmt.Sprintf("<details><summary><b>Merged / closed (%d)</b></summary><table>%s%s</table></details>", len(done), head, doneRows.String())
}

// hostLive is the latest probe of a machine's leases and processes.
func (d *dashboardData) hostLive(name string) string {
	key := name
	for _, h := range P.Cfg.Hosts {
		if h.DisplayName() == name {
			key = h.Key
		}
	}
	h := d.State.Hosts[key]
	if h == nil {
		return ""
	}
	if !h.Reachable {
		return "<div><small>unreachable</small></div>"
	}
	var b strings.Builder
	for _, r := range h.Leases {
		color := "#455a64"
		if r.State == "held" || r.State == "running" {
			color = "#2e7d32"
		}
		mem, minUnit, unit, restarting := "", "", "", ""
		if r.Mem != "" {
			mem = " · " + esc(r.Mem)
		}
		if r.ID != "" {
			minUnit = " min"
		}
		if r.Unit != "" {
			unit = " · " + esc(r.Unit)
		}
		if r.Restarting {
			restarting = " · restarting"
		}
		fmt.Fprintf(&b, "<div><span class=tag style='background:%s'>%s</span> %s <small>%s cores%s · %s%s%s%s</small>",
			color, esc(r.State), esc(r.Label), numText(r.Cores), mem, esc(r.Minutes.String()), minUnit, unit, restarting)
		for _, w := range r.Warnings {
			b.WriteString("<div><small>" + esc(w) + "</small></div>")
		}
		b.WriteString("</div>")
	}
	out := b.String()
	if out == "" {
		out = "<div><small>no leases / heavy processes</small></div>"
	}
	return out + "<div><small>" + esc(h.Summary) + "</small></div>"
}

var dashboardCertColors = map[string]string{
	"pass": "#2e7d32", "fail": "#c62828", "error": "#ef6c00", "running": "#6a1b9a",
	"queued": "#455a64", "skipped": "#9e9e9e", "superseded": "#9e9e9e",
}

// certPanels is the certification queue by host and the recent results.
func (d *dashboardData) certPanels() (queue, recent string) {
	byHost := map[string][]state.Cert{}
	for _, c := range d.State.Certs {
		if c.Status == "queued" || c.Status == "running" {
			host := cmp.Or(c.Host, "?")
			byHost[host] = append(byHost[host], c)
		}
	}
	var b strings.Builder
	for _, host := range slices.Sorted(maps.Keys(byHost)) {
		cs := byHost[host]
		slices.SortStableFunc(cs, func(a, b state.Cert) int {
			return cmp.Compare(boolInt(a.Status != "running"), boolInt(b.Status != "running"))
		})
		b.WriteString("<div class=card><b>" + esc(host) + "</b><br>")
		for _, c := range cs {
			fmt.Fprintf(&b, "<div><span class=tag style='background:%s'>%s</span> ", colorOr(dashboardCertColors, c.Status), esc(c.Status))
			fmt.Fprintf(&b, "#%d %s <small>%s since %s</small></div>", c.PR, esc(c.Target), esc(c.SHA), esc(c.At))
		}
		b.WriteString("</div>")
	}
	queue = b.String()
	if queue == "" {
		queue = "<p>No certification running.</p>"
	}
	var r strings.Builder
	certs := newestFirst(d.State.Certs, func(c state.Cert) string { return c.At })
	for _, c := range certs[:min(len(certs), 30)] {
		fmt.Fprintf(&r, "<tr><td>#%d</td><td>%s</td><td>%s</td>", c.PR, esc(c.Target), esc(c.SHA))
		fmt.Fprintf(&r, "<td><span class=tag style='background:%s'>%s</span></td><td>%s</td></tr>", colorOr(dashboardCertColors, c.Status), esc(c.Status), esc(c.At))
	}
	return queue, r.String()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

var dashboardAgentColors = map[string]string{"working": "#1565c0", "waiting": "#455a64", "done": "#2e7d32", "blocked": "#c62828", "lost": "#c62828"}

// agentTables is the agents at work by status and the finished ones.
func (d *dashboardData) agentTables() (active, finished string, finishedCount int) {
	row := func(g state.Agent) string {
		status, color := g.Status, colorOr(dashboardAgentColors, g.Status)
		if agentStale(&g, P.Cfg) {
			status, color = status+" (stale)", "#757575"
		}
		return fmt.Sprintf("<tr><td>%s</td><td><span class=tag style='background:%s'>%s</span></td>",
			esc(g.Name), color, esc(status)) +
			fmt.Sprintf("<td>%s</td><td>%s</td><td>%s</td><td><small>%s</small></td></tr>",
				esc(g.PR), esc(g.Task), esc(g.Machine), esc(g.At))
	}
	agents := slices.Clone(d.State.Agents)
	slices.SortStableFunc(agents, func(a, b state.Agent) int { return strings.Compare(a.Name, b.Name) })
	var b strings.Builder
	for _, group := range [][2]string{
		{"working", "Working"},
		{"waiting", "Waiting (CI, review, lane, certification)"},
		{"blocked", "Blocked"},
		{"lost", "Lost (stopped without a report)"},
	} {
		var gs []state.Agent
		for _, g := range agents {
			if g.Status == group[0] {
				gs = append(gs, g)
			}
		}
		if len(gs) > 0 {
			fmt.Fprintf(&b, "<tr><th colspan=6 style='padding-top:14px;color:#8ab4f8'>%s (%d)</th></tr>", group[1], len(gs))
			for _, g := range gs {
				b.WriteString(row(g))
			}
		}
	}
	var done []state.Agent
	for _, g := range agents {
		if g.Status == "done" {
			done = append(done, g)
		}
	}
	var f strings.Builder
	for _, g := range newestFirst(done, func(g state.Agent) string { return g.At }) {
		f.WriteString(row(g))
	}
	return b.String(), f.String(), len(done)
}

// questionPanels is the owner's open questions, with the answer form
// unless read-only, and the last answered ones.
func (d *dashboardData) questionPanels(readOnly bool) (open string, openCount int, answered string) {
	var openQ, doneQ []state.Question
	for _, q := range d.Questions {
		if q.Answer != "" {
			doneQ = append(doneQ, q)
		} else {
			openQ = append(openQ, q)
		}
	}
	var b strings.Builder
	for _, q := range openQ {
		id := esc(q.ID.String())
		fmt.Fprintf(&b, "<div class='card q'><div><b>Q%s</b> %s</div>", id, esc(q.PR))
		fmt.Fprintf(&b, "<div class=qtext>%s</div>", esc(q.Question))
		b.WriteString(dashboardQuestionDetails(q))
		if !readOnly {
			fmt.Fprintf(&b, "<form method=post action=/answer><input type=hidden name=id value='%s'>", id)
			fmt.Fprintf(&b, "<input type=hidden name=token value='%s'>", dashboardAnswerToken)
			b.WriteString("<textarea name=answer rows=3></textarea><button>Answer</button></form>")
		}
		b.WriteString("</div>")
	}
	open = b.String()
	if open == "" {
		open = "<p>No open questions.</p>"
	}
	var a strings.Builder
	for _, q := range lastN(doneQ, 10) {
		fmt.Fprintf(&a, "<li><b>Q%s</b><div class=qtext>%s</div>&rarr; <i class=qtext>%s</i></li>",
			esc(q.ID.String()), esc(q.Question), esc(q.Answer))
	}
	return open, len(openQ), a.String()
}

// agentQuestions is the coordinator's unanswered agent questions, when
// the dashboard shows them.
func (d *dashboardData) agentQuestions() string {
	if !P.Cfg.Dashboard.ShowAgentQuestions {
		return ""
	}
	var rows strings.Builder
	n := 0
	for _, q := range d.AgentQuestions {
		if q.Answer == "" {
			n++
			fmt.Fprintf(&rows, "<li><b>%s</b> %s: <div class=qtext>%s</div>%s</li>",
				esc(q.Agent), esc(q.PR), esc(q.Question), dashboardQuestionDetails(q))
		}
	}
	return fmt.Sprintf("<h2>Questions for the coordinator (%d)</h2><ul>%s</ul>", n, rows.String())
}

// page renders the main page.
func (d *dashboardData) page(readOnly bool) (string, error) {
	s := d.State
	var graph Graph
	if len(s.Graph) > 0 {
		if err := json.Unmarshal(s.Graph, &graph); err != nil {
			return "", fmt.Errorf("state.json graph: %w", err)
		}
	}
	prs := d.dashboardPRs()
	var machines strings.Builder
	for _, m := range s.Machines {
		color := "#757575"
		if m.Status == "busy" {
			color = "#2e7d32"
		}
		fmt.Fprintf(&machines, "<div class=card><b>%s</b> <small>%s</small><br>", esc(m.Name), esc(m.OS))
		fmt.Fprintf(&machines, "<span class=tag style='background:%s'>%s</span>", color, esc(m.Status))
		fmt.Fprintf(&machines, "<div>%s</div>%s</div>", esc(m.Task), d.hostLive(m.Name))
	}
	certQueue, certRecent := d.certPanels()
	agents, agentsDone, doneAgents := d.agentTables()
	var runs strings.Builder
	for _, r := range reversed(lastN(s.Runs, 12)) {
		fmt.Fprintf(&runs, "<tr><td>%s</td><td>%s</td><td><small>%s</small></td>", esc(r.Host), esc(r.Label), esc(r.Cmd))
		fmt.Fprintf(&runs, "<td>%s</td><td><small>%s</small></td></tr>", esc(r.Status), esc(r.Started))
	}
	questions, openQuestions, answered := d.questionPanels(readOnly)
	var logHTML strings.Builder
	for _, entry := range reversed(lastN(s.Log, 40)) {
		fmt.Fprintf(&logHTML, "<li><small>%s</small> %s</li>", esc(entry.At), esc(entry.Text))
	}
	counts := map[string]int{}
	for _, pr := range prs {
		if !isDone(pr.Stage) {
			counts[pr.Stage]++
		}
	}
	var summary []string
	for _, stage := range slices.Sorted(maps.Keys(counts)) {
		summary = append(summary, fmt.Sprintf("%s: %d", stage, counts[stage]))
	}
	azureLine := ""
	if azure := azureBudgetStatus(P, app.Clock.Now().UTC()); azure.Status != "disabled" {
		azureLine = "<p>" + esc(azure.summary()) + "</p>"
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
		esc(s.Updated) + ` — ` + esc(s.Headline) + `</div><div>` + esc(strings.Join(summary, " · ")) + `</div>
` + azureLine + `
<h2>Coordinator events</h2>` + dashboardEventsPanel(d.Journal) + `
` + dashboardReviewPanel(d.Lifecycle) + `
<h2>PR dependency graph</h2><div><small>red arrow = waits for (conflicts with a queued PR or lane holder); ✕ = number of PRs it conflicts with; orange border = priority. Hover/click a PR for details. Updated ` +
		esc(graph.At) + `</small></div>
<div style='overflow-x:auto'>` + dashboardGraphSvg(&graph) + `</div>
<h2>Questions for you (` + strconv.Itoa(openQuestions) + `)</h2>` + questions + `
` + d.agentQuestions() + `
<h2>Active work</h2><table><tr><th>Agent</th><th>Status</th><th>PR / issue</th><th>Doing</th><th>Runs on</th><th>Updated</th></tr>` + agents + `</table>
<details><summary><b>Finished (` + strconv.Itoa(doneAgents) + `)</b></summary><table><tr><th>Agent</th><th>Status</th><th>PR / issue</th><th>Result</th><th>Ran on</th><th>Updated</th></tr>` + agentsDone + `</table></details>
<details><summary>Remote test runs</summary><table><tr><th>Host</th><th>For</th><th>Command</th><th>Status</th><th>Started</th></tr>` + runs.String() + `</table></details>
<h2>GitHub Actions runners</h2>` + dashboardRunnersPanel(s) + `
<h2>Machines</h2><div><small>live leases/processes as of ` + esc(s.HostsAt) + `</small></div><div class=grid>` + machines.String() + `</div>
<h2>Certification queue (one run per host)</h2><div class=grid>` + certQueue + `</div>
<details><summary>Recent certification results</summary><table><tr><th>PR</th><th>OS</th><th>SHA</th><th>Result</th><th>At</th></tr>` + certRecent + `</table></details>
<h2>Pull requests</h2>` + d.prTables(prs) + `
<h2>Answered</h2><ul>` + answered + `</ul><h2>Log</h2><ul>` + logHTML.String() + `</ul>` + dashboardKeepDrafts + `</body></html>`, nil
}

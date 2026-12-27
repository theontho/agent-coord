package prcoord

// Go-only checks for the evidence helpers that replace Python built-ins:
// the ast-based import scan, the Jobs API client and number formatting.
// (The scanner was also checked against ast.walk on ~22,000 real files.)

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestEvidencePythonImportsMatchAst(t *testing.T) {
	t.Parallel()
	cases := []struct {
		src  string
		want []string // nil: rejected like ast.parse's SyntaxError
	}{
		{"import a.b as c, d\n", []string{"a.b", "d"}},
		{"from x.y import (p,\n  q as r,)\n", []string{"x.y", "x.y.p", "x.y.q"}},
		{"from . import a\nfrom ..m import b\nfrom m import *\n", []string{"m", "m.*"}},
		{"def f():\n    if x: import inner; import other\n", []string{"inner", "other"}},
		{"'''import fake'''\nx = \"from y import z\"  # import comment\n", []string{}},
		{"s = f'{x!r:>{w}} {d[\"k\"]:#x}'\nimport real\n", []string{"real"}},
		{"x = rb'\\\\' + br\"\\\"\"\nimport \\\n  cont\n", []string{"cont"}},
		{"lazy import a\nlazy from b import c\n", []string{"a", "b", "b.c"}},
		{"try:\n    import a\nexcept ImportError:\n    a = None\nelse: from b import c\n", []string{"a", "b", "b.c"}},
		{"x = (\nimport a\n", nil},
		{"s = 'unterminated\nimport a\n", nil},
		{"import a\n$x\n", nil},
		{"import a\x00\n", nil},
		{"import a\\", nil},
	}
	for _, c := range cases {
		names, ok := pythonImports([]byte(c.src))
		if c.want == nil {
			if ok {
				t.Errorf("%q: accepted, want SyntaxError", c.src)
			}
			continue
		}
		set := map[string]bool{}
		for _, n := range names {
			set[n] = true
		}
		got := []string{}
		for n := range set {
			got = append(got, n)
		}
		sort.Strings(got)
		want := append([]string{}, c.want...)
		sort.Strings(want)
		if !ok || strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%q: got %v (ok=%v), want %v", c.src, got, ok, want)
		}
	}
}

func TestJobsAPIPagesRetriesAndKeepsJobFields(t *testing.T) {
	evidenceProject(t, "[github]\nrepo = \"example/gadgets\"\nowner = \"owner\"\n")
	c := NewFixture(t)
	c.Handle("gh", Reply("tok\n", 0))
	a := *app
	a.Runner, a.Clock = c.Runner, c.Clock
	Patch(t, &app, &a)
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		switch r.URL.Query().Get("page") {
		case "1":
			if hits == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(503)
				return
			}
			w.Header().Set("Link", `<x>; rel="next"`)
			fmt.Fprint(w, `{"jobs":[{"id":1,"name":"a","extra":true}]}`)
		case "2":
			fmt.Fprint(w, `{"jobs":[{"id":2,"name":"b","conclusion":"success"}]}`)
		}
	}))
	defer server.Close()
	Patch(t, &jobsAPIHost, server.URL)
	ctx := context.Background()
	api, err := newJobsAPI(ctx)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := api.Jobs(ctx, 7, 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := []actionsJob{{ID: 1, Name: "a"}, {ID: 2, Name: "b", Conclusion: "success"}}; !reflect.DeepEqual(jobs, want) || hits != 3 {
		t.Fatalf("%+v after %d requests", jobs, hits)
	}
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	if _, err := api.Jobs(ctx, 7, 1); err == nil || err.Error() != "Jobs API HTTP 404" {
		t.Fatal(err)
	}
}

func TestEvidenceNumberFormatting(t *testing.T) {
	t.Parallel()
	for v, want := range map[float64]string{0: "0", 1234.5: "1,234.5", 0.125: "0.12", 2.0: "2", 100: "100", -1234567.891: "-1,234,567.89"} {
		if got := showNumber(v); got != want {
			t.Errorf("showNumber(%v) = %q, want %q", v, got, want)
		}
	}
	if got := showOptional(nil); got != "—" {
		t.Error(got)
	}
	if got := formatMetric(num(-1.5)); got != "-1.5" {
		t.Error(got)
	}
	if got := groupedDecimal(95.88, 2); got != "95.88" {
		t.Error(got)
	}
}

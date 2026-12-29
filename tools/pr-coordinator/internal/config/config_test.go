package config

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestExampleConfigLoads(t *testing.T) {
	t.Parallel()
	c, err := Load("../../config.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.HostKeys(); !reflect.DeepEqual(got, []string{"controller", "worker"}) {
		t.Fatal(got)
	}
	worker, _ := c.Host("worker")
	if worker.SSH != "worker-alias" || worker.Slots != 1 || !worker.IdleAlert || worker.RTRoot != "scratch" ||
		!reflect.DeepEqual(worker.RTPrefix, Command{"agent-coord", "run", "--cores", "2", "--mem", "4G", "--"}) ||
		!reflect.DeepEqual(worker.JUnit.RTWorktrees, []string{"~/src/project/scratch/rt-*"}) {
		t.Fatalf("%+v", worker)
	}
	if got := c.SlotKeys(); !reflect.DeepEqual(got, []string{"generic", "linux"}) {
		t.Fatal(got)
	}
	if !reflect.DeepEqual(c.Certification.TargetArgs, map[string]Command{
		"generic": {"--generic-only"}, "linux": {"--platform-only"}}) {
		t.Fatal(c.Certification.TargetArgs)
	}
	if c.Certification.Layer("linux") != "platform" || c.Certification.Layer("generic") != "generic" {
		t.Fatal(c.Certification.Layers)
	}
	if c.Tests.HostedWorkflows["checks.yml"]["merge_group"] != "queue" {
		t.Fatal(c.Tests.HostedWorkflows)
	}
	if got := Ordered(c, c.Tests.HostedWorkflows, "tests", "hosted_workflows"); !reflect.DeepEqual(got, []string{"checks.yml", "nightly.yml"}) {
		t.Fatal(got)
	}
	// Defaults survive alongside file values.
	if c.Landing.EnqueueRetrySeconds != 15 || c.Landing.MainHistoryCommits != 10 || c.Drafts.PollSeconds != 120 {
		t.Fatalf("%+v", c.Landing)
	}
}

func TestDefaultsAndPresence(t *testing.T) {
	t.Parallel()
	c, err := Parse("[remote_tests]\nprefix = []\n[landing]\nmerge_flags = []\n[dashboard]\nheadline_hours = 2\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.RemoteTests.Prefix == nil || len(c.Landing.MergeFlags) != 0 || c.Dashboard.HeadlineHours != 2 {
		t.Fatalf("%+v %+v", c.RemoteTests, c.Landing)
	}
	if c.GitHub.Repo != "example/project" || c.Defined("github", "repo") || !c.Defined("landing", "merge_flags") {
		t.Fatal(c.GitHub)
	}
	if d, _ := Parse(""); d.RemoteTests.Prefix != nil || !reflect.DeepEqual(d.Certification.LocalCommand, Command{"just", "certify"}) {
		t.Fatal(d.RemoteTests)
	}
}

func TestHostOrderFollowsTheFile(t *testing.T) {
	t.Parallel()
	c, err := Parse("[hosts.zeta.junit]\nrt_xml = \"x\"\n[hosts.alpha]\nslots = 2\n[hosts.mid]\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.HostKeys(); !reflect.DeepEqual(got, []string{"zeta", "alpha", "mid"}) {
		t.Fatal(got)
	}
	if h, _ := c.Host("alpha"); h.Slots != 2 {
		t.Fatal(h)
	}
	if h, _ := c.Host("zeta"); !h.JUnit.Configured() {
		t.Fatal(h)
	}
	if h, _ := c.Host("mid"); h.JUnit.Configured() {
		t.Fatal(h)
	}
}

func TestInvalidConfigurations(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"[github]\nrepo = \"nope\"\n":                         "github.repo must be owner/name",
		"[labels]\ncreator_only = 42\n":                       "labels.creator_only",
		"[landing]\nbot_branches = {\"bot\" = [\"x\"]}\n":     "landing.bot_branches must map",
		"[landing]\nbot_branches = {\"app/b\" = [\"a b\"]}\n": "landing.bot_branches must map",
		"[events]\ninterval = 0\n":                            "events.interval must be a positive integer",
		"[events]\ninterval = 1.5\n":                          "events.interval",
		"[hosts.w]\naliases = [\" \"]\n":                      "invalid aliases for w",
		"[hosts.w]\nssh = \"-oProxyCommand=x\"\n":             "invalid ssh alias for w",
		"[hosts.\"-x\"]\n":                                    "invalid host entry",
		"[hosts.w]\nshh = \"typo\"\n":                         "unknown configuration keys: hosts.w.shh",
		"[landing]\nquick_gate = \"make test\"\n":             "landing.quick_gate",
		"[lane]\ngenerated = ['(']\n":                         "invalid lane.generated pattern",
		"[certification]\nlinux_args = \"--x\"\n":             "certification.linux_args must be an array of strings",
		"[certification]\nlinux_args = [\"--x\"]\ntypo = 1\n": "unknown configuration keys: certification.typo",
		"[certification]\nlinux_args.foo = 1\n":               "unknown configuration keys: certification.linux_args.foo",
		"[certification.linux_args.bar]\nfoo = 1\n":           "unknown configuration keys: certification.linux_args.bar, certification.linux_args.bar.foo",
		"[azure_budget]\nsubscription = \"nope\"\n":           "azure_budget.subscription must be an Azure subscription UUID",
		"[azure_budget]\nsubscription = \"00000000-0000-0000-0000-000000000001\"\nmonthly_credit_usd = 0\nexpected_burn_usd_per_day = 1\n": "azure_budget.monthly_credit_usd must be at least $0.01",
		"[githbu]\nrepo = \"a/b\"\n":                    "unknown configuration keys: githbu",
		"[dashboard]\nurl = \"ftp://example.com\"\n":    "dashboard.url must be an http:// or https:// URL",
		"[dashboard]\nurl = \"http://bad host:8787\"\n": "dashboard.url must be an http:// or https:// URL",
		"[dashboard]\nurl = \"https://\"\n":             "dashboard.url must be an http:// or https:// URL",
	} {
		_, err := Parse(text)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", text, err, want)
		}
	}
}

func TestTestsTablesDecodeIntoTypes(t *testing.T) {
	t.Parallel()
	c, err := Parse("[tests.stage_workflows]\nready = \"checks.yml lint.yml\"\nqueue = [\"queue.yml\"]\n" +
		"[tests.stage_workflows.nightly]\n\"nightly.yml\" = true\n" +
		"[tests.stage_descriptions]\nready = [\"Ready\", \"Checks the head.\"]\n" +
		"[tests.areas]\nzeta = \"z\"\nalpha = \"a\"\n" +
		"[efficiency.targets]\n\"polling_hours.read_bash\" = 0\nreview_rounds_p50 = 1.5\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Efficiency.Targets["review_rounds_p50"] != 1.5 {
		t.Fatalf("%+v", c.Efficiency)
	}
	sel := c.Tests.StageWorkflows
	if !sel["ready"].Selects("lint.yml") || sel["ready"].Selects("other.yml") || !sel["queue"].Selects("queue.yml") ||
		!sel["nightly"].Selects("nightly.yml") || sel["nightly"].Selects("checks.yml") {
		t.Fatalf("%+v", sel)
	}
	if c.Tests.StageDescriptions["ready"] != (StageTitle{"Ready", "Checks the head."}) {
		t.Fatalf("%+v", c.Tests.StageDescriptions)
	}
	if got := c.TestAreas(); !reflect.DeepEqual(got, []Area{{"zeta", "z"}, {"alpha", "a"}}) {
		t.Fatal(got)
	}
	for text, want := range map[string]string{
		"[tests.stage_workflows]\nready = 3\n":             "tests.stage_workflows entries must be",
		"[tests.stage_descriptions]\nready = [\"only\"]\n": "tests.stage_descriptions entries must be",
		"[tests.areas]\nbad = \"(?<=x)\"\n":                "invalid tests.areas.bad pattern",
		"[tests]\nrelease_branch_pattern = \"(\"\n":        "invalid tests.release_branch_pattern pattern",
	} {
		if _, err := Parse(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", text, err, want)
		}
	}
}

func TestCommandExpand(t *testing.T) {
	t.Parallel()
	got := Command{"run", "{pr}", "--sha={sha}", "{unknown}", "{Upper}"}.Expand(map[string]string{"pr": "7", "sha": "abc"})
	if !reflect.DeepEqual(got, []string{"run", "7", "--sha=abc", "{unknown}", "{Upper}"}) {
		t.Fatal(got)
	}
}

func TestLoadReportsMissingFiles(t *testing.T) {
	t.Parallel()
	if _, err := Load("/nonexistent/project.toml"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

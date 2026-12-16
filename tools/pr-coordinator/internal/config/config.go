// Package config loads and validates a pr-coord project configuration
// (~/.config/pr-coordinator/<project>.toml).
//
// Every TOML section is a typed struct; Default holds the default of every
// setting, Load decodes a file over those defaults and rejects unknown keys,
// and Validate checks values the types cannot express.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

var (
	slugRe        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	repoSlugRe    = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	botLoginRe    = regexp.MustCompile(`^app/[A-Za-z0-9-]+$`)
	sshAliasRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@:-]*$`)
	placeholderRe = regexp.MustCompile(`\{([a-z_]+)\}`)
	uuidHexRe     = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
)

// Command is a trusted argv template whose arguments may contain {name}
// placeholders.
type Command []string

// Expand substitutes {name} placeholders that vars defines; unknown
// placeholders are left as written.
func (c Command) Expand(vars map[string]string) []string {
	out := make([]string, len(c))
	for i, arg := range c {
		out[i] = placeholderRe.ReplaceAllStringFunc(arg, func(m string) string {
			if v, ok := vars[m[1:len(m)-1]]; ok {
				return v
			}
			return m
		})
	}
	return out
}

// Config is one project's configuration.
type Config struct {
	GitHub        GitHub        `toml:"github"`
	Paths         Paths         `toml:"paths"`
	Dashboard     Dashboard     `toml:"dashboard"`
	AzureBudget   AzureBudget   `toml:"azure_budget"`
	Labels        Labels        `toml:"labels"`
	Lane          Lane          `toml:"lane"`
	Landing       Landing       `toml:"landing"`
	Drafts        Drafts        `toml:"drafts"`
	RemoteAgents  RemoteAgents  `toml:"remote_agents"`
	Events        Events        `toml:"events"`
	Loops         Loops         `toml:"loops"`
	Retries       Retries       `toml:"retries"`
	Retention     Retention     `toml:"retention"`
	Efficiency    Efficiency    `toml:"efficiency"`
	Certification Certification `toml:"certification"`
	RemoteTests   RemoteTests   `toml:"remote_tests"`
	Tests         Tests         `toml:"tests"`
	Cleanup       Cleanup       `toml:"cleanup"`
	// Hosts are the [hosts.KEY] tables in file order.
	Hosts []*Host `toml:"-"`

	// order lists each table's keys in file order, by dotted path.
	order map[string][]string

	// generatedRe caches the compiled lane.generated regexp for generatedSrc.
	generatedSrc []string
	generatedRe  *regexp.Regexp
}

// GitHub is [github].
type GitHub struct {
	Repo           string   `toml:"repo"`
	Owner          string   `toml:"owner"`
	TrackedAuthors []string `toml:"tracked_authors"`
	BaseBranch     string   `toml:"base_branch"`
	Remote         string   `toml:"remote"`
}

// Paths is [paths]. Checkout defaults to the working directory and
// WorktreeRoot to the checkout's parent (see the caller).
type Paths struct {
	Checkout        string `toml:"checkout"`
	WorktreeRoot    string `toml:"worktree_root"`
	WorktreePattern string `toml:"worktree_pattern"`
	CertPattern     string `toml:"cert_pattern"`
	DataDir         string `toml:"data_dir"`
}

// Dashboard is [dashboard].
type Dashboard struct {
	Host               string  `toml:"host"`
	Port               int     `toml:"port"`
	URL                string  `toml:"url"`
	AllowAnswers       bool    `toml:"allow_answers"`
	ShowAgentQuestions bool    `toml:"show_agent_questions"`
	HeadlineHours      float64 `toml:"headline_hours"`
	HeadlineSince      string  `toml:"headline_since"`
	RunnerLimit        float64 `toml:"runner_limit"`
}

// AzureBudget is [azure_budget]; it is enabled by a subscription.
type AzureBudget struct {
	Subscription          string  `toml:"subscription"`
	MonthlyCreditUSD      float64 `toml:"monthly_credit_usd"`
	ExpectedBurnUSDPerDay float64 `toml:"expected_burn_usd_per_day"`
}

// Labels is [labels].
type Labels struct {
	Priority      string `toml:"priority"`
	HandsOff      string `toml:"hands_off"`
	LandAsap      string `toml:"land_asap"`
	MachinePrefix string `toml:"machine_prefix"`
	CreatorOnly   string `toml:"creator_only"`
}

// Lane is [lane].
type Lane struct {
	Generated   []string `toml:"generated"`
	Priority    []int    `toml:"priority"`
	Top         []int    `toml:"top"`
	HoldSeconds float64  `toml:"hold_seconds"`
}

// Landing is [landing].
type Landing struct {
	// BotBranches maps app/<login> to the head branches that bot may land.
	BotBranches         map[string][]string `toml:"bot_branches"`
	MergeFlags          Command             `toml:"merge_flags"`
	StackMergeAction    string              `toml:"stack_merge_action"`
	StackMergeMethod    string              `toml:"stack_merge_method"`
	RequiredChecks      []string            `toml:"required_checks"`
	AggregateChecks     []string            `toml:"aggregate_checks"`
	RequireApproval     bool                `toml:"require_approval"`
	YieldGraceMinutes   float64             `toml:"yield_grace_minutes"`
	PRChecksReady       Command             `toml:"pr_checks_ready"`
	CICapacity          Command             `toml:"ci_capacity"`
	EnqueueRetrySeconds float64             `toml:"enqueue_retry_seconds"`
	// AutoMergeHours is how long a submitted PR may wait outside the merge
	// queue (0: forever). It is no input of a landing attempt, so it stays
	// out of the retry fingerprints.
	AutoMergeHours     float64  `toml:"auto_merge_hours" json:"-"`
	MainHistoryCommits int      `toml:"main_history_commits"`
	QuickTests         []string `toml:"quick_tests"`
	QuickGate          Command  `toml:"quick_gate"`
	QuickHost          string   `toml:"quick_host"`
	QuickLocalPrefix   Command  `toml:"quick_local_prefix"`
	Provision          Command  `toml:"provision"`
	Regenerate         Command  `toml:"regenerate"`
}

// Drafts is [drafts].
type Drafts struct {
	RequiredStatuses   []string          `toml:"required_statuses"`
	Reviewer           string            `toml:"reviewer"`
	ReviewerPattern    string            `toml:"reviewer_pattern"`
	ReviewStartSeconds float64           `toml:"review_start_seconds"`
	StatusTargets      map[string]string `toml:"status_targets"`
	CapacityArgs       Command           `toml:"capacity_args"`
	ReadyWorkflow      string            `toml:"ready_workflow"`
	ReadyRunSuffix     string            `toml:"ready_run_suffix"`
	PollSeconds        float64           `toml:"poll_seconds"`
	IdleSeconds        float64           `toml:"idle_seconds"`
	WatchTimeout       float64           `toml:"watch_timeout"`
}

// RemoteAgents is [remote_agents].
type RemoteAgents struct {
	Command Command `toml:"command"`
	Report  Command `toml:"report"`
	Runbook string  `toml:"runbook"`
}

// Events is [events].
type Events struct {
	Interval              int `toml:"interval"`
	IdleMinutes           int `toml:"idle_minutes"`
	SupervisorIdleMinutes int `toml:"supervisor_idle_minutes"`
	// AgentStaleHours is how long after its last report a working agent still
	// makes its host busy, unless its launcher confirms it runs (0: always).
	AgentStaleHours float64 `toml:"agent_stale_hours"`
	// PausedMinutes is how long landing may be paused before an event says so.
	PausedMinutes int    `toml:"paused_minutes"`
	QueueSearch   string `toml:"queue_search"`
	// IgnoredCheckPrefixes defaults (nil) to the certification status prefix.
	IgnoredCheckPrefixes []string `toml:"ignored_check_prefixes"`
	KnownChecks          []string `toml:"known_checks"`
}

// Loops is [loops].
type Loops struct {
	SuperviseSeconds float64 `toml:"supervise_seconds"`
	CollectSeconds   float64 `toml:"collect_seconds"`
}

// Retries is [retries].
type Retries struct {
	// ExpireDays is how long after its latest failure a retry record still
	// refuses an unchanged attempt (0: always).
	ExpireDays float64 `toml:"expire_days"`
}

// Retention is [retention]: how many days prune keeps the records of
// finished work (0: forever).
type Retention struct {
	ClosedPRDays float64 `toml:"closed_pr_days"`
	FileDays     float64 `toml:"file_days"`
}

// Efficiency is [efficiency].
type Efficiency struct {
	Weekly             bool     `toml:"weekly"`
	RepoReportDir      string   `toml:"repo_report_dir"`
	SupervisorSessions []string `toml:"supervisor_sessions"`
	IdleGapMinutes     float64  `toml:"idle_gap_minutes"`
	RepositoryAliases  []string `toml:"repository_aliases"`
	// LeaseAgentPattern defaults ("") to the project and checkout names.
	LeaseAgentPattern  string   `toml:"lease_agent_pattern"`
	LeaseHistoryFiles  []string `toml:"lease_history_files"`
	SessionMetricsFile string   `toml:"session_metrics_file"`
	CopilotDir         string   `toml:"copilot_dir"`
	// Targets are upper bounds per report metric.
	Targets map[string]float64 `toml:"targets"`
}

// Certification is [certification].
type Certification struct {
	ReadyRouter          Command  `toml:"ready_router"`
	ReadyRouterFormat    string   `toml:"ready_router_format"`
	DefaultTargets       []string `toml:"default_targets"`
	MustRun              []string `toml:"must_run"`
	SlotTimeout          float64  `toml:"slot_timeout"`
	CertHostWait         float64  `toml:"cert_host_wait"`
	CertHostPoll         float64  `toml:"cert_host_poll"`
	LongHoldSeconds      float64  `toml:"long_hold_seconds"`
	BusyMarkers          []string `toml:"busy_markers"`
	TestFailureMarkers   []string `toml:"test_failure_markers"`
	BusyRetries          float64  `toml:"busy_retries"`
	BusyRetrySeconds     float64  `toml:"busy_retry_seconds"`
	StatusPrefix         string   `toml:"status_prefix"`
	RemoteConfig         string   `toml:"remote_config"`
	CancelProcessMatches []string `toml:"cancel_process_matches"`

	LocalCommand          Command `toml:"local_command"`
	RemoteCommand         Command `toml:"remote_command"`
	RoutedLocalArgs       Command `toml:"routed_local_args"`
	RoutedRemoteArgs      Command `toml:"routed_remote_args"`
	Environments          Command `toml:"environments"`
	ControllerPrepare     Command `toml:"controller_prepare"`
	LocalPrepare          Command `toml:"local_prepare"`
	RemotePrepare         Command `toml:"remote_prepare"`
	LocalCheckoutPrepare  Command `toml:"local_checkout_prepare"`
	RemoteCheckoutPrepare Command `toml:"remote_checkout_prepare"`
	LocalAdmission        Command `toml:"local_admission"`
	RemoteAdmission       Command `toml:"remote_admission"`
	LocalCleanup          Command `toml:"local_cleanup"`
	RemoteCleanup         Command `toml:"remote_cleanup"`
	Notify                Command `toml:"notify"`

	// Layers maps a target to its attestation layer ("platform" means the
	// host's platform).
	Layers map[string]string `toml:"layers"`
	// Slots maps a target to its candidate hosts; SlotKeys gives file order.
	Slots map[string][]string `toml:"slots"`
	// TargetArgs are the TARGET_args arguments added for each target.
	TargetArgs map[string]Command `toml:"-"`
}

// Hook is the project's local_HOOK or remote_HOOK command (hook is
// prepare, checkout_prepare, cleanup or admission).
func (c *Certification) Hook(remote bool, hook string) Command {
	type pair struct{ local, remote Command }
	hooks := map[string]pair{
		"prepare":          {c.LocalPrepare, c.RemotePrepare},
		"checkout_prepare": {c.LocalCheckoutPrepare, c.RemoteCheckoutPrepare},
		"cleanup":          {c.LocalCleanup, c.RemoteCleanup},
		"admission":        {c.LocalAdmission, c.RemoteAdmission},
	}
	if remote {
		return hooks[hook].remote
	}
	return hooks[hook].local
}

// Layer is the attestation layer of target ("platform" for host platforms).
func (c *Certification) Layer(target string) string {
	if l, ok := c.Layers[target]; ok {
		return l
	}
	return target
}

// RemoteTests is [remote_tests].
type RemoteTests struct {
	Prepare   Command  `toml:"prepare"`
	Envs      string   `toml:"envs"`
	Provision Command  `toml:"provision"`
	Excludes  []string `toml:"excludes"`
	// Prefix (nil when unset) overrides each host's rt_prefix.
	Prefix Command `toml:"prefix"`
}

// Tests is [tests].
type Tests struct {
	NearestCommand         Command  `toml:"nearest_command"`
	NearestTimeout         float64  `toml:"nearest_timeout"`
	TiersCommand           Command  `toml:"tiers_command"`
	ActivityDays           float64  `toml:"activity_days"`
	ReportDays             float64  `toml:"report_days"`
	ArtifactPattern        string   `toml:"artifact_pattern"`
	ArtifactXMLNames       []string `toml:"artifact_xml_names"`
	TestRoots              []string `toml:"test_roots"`
	TestFilePattern        string   `toml:"test_file_pattern"`
	SourceRoots            []string `toml:"source_roots"`
	PythonImportRoots      []string `toml:"python_import_roots"`
	NightlyWorkflows       []string `toml:"nightly_workflows"`
	ReleaseWorkflows       []string `toml:"release_workflows"`
	ReleaseAlways          []string `toml:"release_always"`
	ReleaseBranchPattern   string   `toml:"release_branch_pattern"`
	SuiteWorkflows         []string `toml:"suite_workflows"`
	PriorityWorkflows      []string `toml:"priority_workflows"`
	WorkflowGlob           string   `toml:"workflow_glob"`
	PolicyNote             string   `toml:"policy_note"`
	JUnitClassPattern      string   `toml:"junit_class_pattern"`
	JUnitFilePattern       string   `toml:"junit_file_pattern"`
	JUnitPathPrefix        string   `toml:"junit_path_prefix"`
	MaxHostedRunsPerStage  int      `toml:"max_hosted_runs_per_stage"`
	MaxLocalReportsPerHost int      `toml:"max_local_reports_per_host"`

	// HostedWorkflows maps a workflow file to event -> stage.
	HostedWorkflows map[string]map[string]string `toml:"hosted_workflows"`
	// Areas maps a product area to a test-file regex, matched in file order
	// (Config.TestAreas).
	Areas map[string]string `toml:"areas"`
	// StageDescriptions maps a stage to [title, description].
	StageDescriptions map[string]StageTitle `toml:"stage_descriptions"`
	StageDetails      map[string]string     `toml:"stage_details"`
	StageHighlights   map[string]string     `toml:"stage_highlights"`
	WorkflowPurpose   map[string]string     `toml:"workflow_purpose"`
	JobPurpose        map[string]string     `toml:"job_purpose"`
	EventStages       map[string]string     `toml:"event_stages"`
	WorkflowEvents    map[string][]string   `toml:"workflow_events"`
	// StageWorkflows maps a stage to the workflows that run in it.
	StageWorkflows map[string]WorkflowSelector `toml:"stage_workflows"`
}

// StageTitle is a [tests.stage_descriptions] entry, written as a
// ["title", "description"] array.
type StageTitle struct {
	Title, Description string
}

// UnmarshalTOML implements toml.Unmarshaler.
func (s *StageTitle) UnmarshalTOML(v any) error {
	if list, ok := v.([]any); ok && len(list) == 2 {
		title, ok1 := list[0].(string)
		desc, ok2 := list[1].(string)
		if ok1 && ok2 {
			*s = StageTitle{title, desc}
			return nil
		}
	}
	return errors.New("tests.stage_descriptions entries must be [title, description] string pairs")
}

// WorkflowSelector names the workflow files of a stage in
// [tests.stage_workflows]: a string that contains their names, an array of
// names, or a table keyed by name.
type WorkflowSelector struct {
	Contains string   // a string value
	Files    []string // an array's items or a table's keys
}

// UnmarshalTOML implements toml.Unmarshaler.
func (w *WorkflowSelector) UnmarshalTOML(v any) error {
	switch x := v.(type) {
	case string:
		*w = WorkflowSelector{Contains: x}
		return nil
	case []any:
		files, ok := stringList(x)
		if ok {
			*w = WorkflowSelector{Files: files}
			return nil
		}
	case map[string]any:
		files := make([]string, 0, len(x))
		for k := range x {
			files = append(files, k)
		}
		sort.Strings(files)
		*w = WorkflowSelector{Files: files}
		return nil
	}
	return errors.New("tests.stage_workflows entries must be a string, an array of workflow names or a table")
}

// Selects reports whether the stage runs workflow file.
func (w WorkflowSelector) Selects(file string) bool {
	return slices.Contains(w.Files, file) || (w.Contains != "" && strings.Contains(w.Contains, file))
}

// Area is a [tests.areas] entry: a product area and its test-file regexp.
type Area struct {
	Name, Pattern string
}

// TestAreas lists tests.areas in file order.
func (c *Config) TestAreas() []Area {
	keys := Ordered(c, c.Tests.Areas, "tests", "areas")
	out := make([]Area, len(keys))
	for i, k := range keys {
		out[i] = Area{k, c.Tests.Areas[k]}
	}
	return out
}

// Cleanup is [cleanup].
type Cleanup struct {
	OutputDirectory string   `toml:"output_directory"`
	LinkScanRoots   []string `toml:"link_scan_roots"`
}

// Host is one [hosts.KEY] table.
type Host struct {
	Key             string   `toml:"-"`
	Display         string   `toml:"display"`
	Description     string   `toml:"description"`
	Checkout        string   `toml:"checkout"`
	Platform        string   `toml:"platform"`
	Cores           int      `toml:"cores"`
	Roles           []string `toml:"roles"`
	Windows         bool     `toml:"windows"`
	AgentCoord      bool     `toml:"agent_coord"`
	Slots           int      `toml:"slots"`
	SSH             string   `toml:"ssh"`
	ProcessProbeSSH string   `toml:"process_probe_ssh"`
	ProcessProbe    string   `toml:"process_probe"`
	Aliases         []string `toml:"aliases"`
	IdleAlert       bool     `toml:"idle_alert"`
	Dashboard       bool     `toml:"dashboard"`
	ShellPrefix     string   `toml:"shell_prefix"`
	RsyncPath       string   `toml:"rsync_path"`

	RT          bool    `toml:"rt"`
	RTRoot      string  `toml:"rt_root"`
	RTPrefix    Command `toml:"rt_prefix"`
	RTAdmission Command `toml:"rt_admission"`

	CertPriority        string  `toml:"cert_priority"`
	CertRoot            string  `toml:"cert_root"`
	CertArgs            Command `toml:"cert_args"`
	CertWorkerLock      string  `toml:"cert_worker_lock"`
	CertPrepare         Command `toml:"cert_prepare"`
	CertCheckoutPrepare Command `toml:"cert_checkout_prepare"`
	CertCleanup         Command `toml:"cert_cleanup"`
	CertAdmission       Command `toml:"cert_admission"`

	RemoteAgents    bool    `toml:"remote_agents"`
	AgentEnvSession string  `toml:"agent_env_session"`
	AgentRoot       string  `toml:"agent_root"`
	AgentCommand    Command `toml:"agent_command"`
	AgentReport     Command `toml:"agent_report"`

	JUnit *JUnit `toml:"junit"`
}

// DisplayName is the host's display name, or its key.
func (h *Host) DisplayName() string {
	if h.Display != "" {
		return h.Display
	}
	return h.Key
}

// CertHook is the host's cert_HOOK override (nil when unset).
func (h *Host) CertHook(hook string) Command {
	switch hook {
	case "prepare":
		return h.CertPrepare
	case "checkout_prepare":
		return h.CertCheckoutPrepare
	case "cleanup":
		return h.CertCleanup
	case "admission":
		return h.CertAdmission
	}
	return nil
}

// JUnit is [hosts.KEY.junit]: where the host keeps test reports. It is
// passed as JSON to the report scanner, which applies its own defaults.
type JUnit struct {
	CertWorktrees    []string `toml:"cert_worktrees" json:"cert_worktrees,omitempty"`
	CertXML          string   `toml:"cert_xml" json:"cert_xml,omitempty"`
	CertLog          string   `toml:"cert_log" json:"cert_log,omitempty"`
	CertResultMarker string   `toml:"cert_result_marker" json:"cert_result_marker,omitempty"`
	RemoteCertLog    string   `toml:"remote_cert_log" json:"remote_cert_log,omitempty"`
	RTWorktrees      []string `toml:"rt_worktrees" json:"rt_worktrees,omitempty"`
	RTXML            string   `toml:"rt_xml" json:"rt_xml,omitempty"`
	RTLog            string   `toml:"rt_log" json:"rt_log,omitempty"`
}

// Configured reports whether the table names anything.
func (j *JUnit) Configured() bool {
	return j != nil && (len(j.CertWorktrees) > 0 || j.CertXML != "" || j.CertLog != "" ||
		j.CertResultMarker != "" || j.RemoteCertLog != "" || len(j.RTWorktrees) > 0 || j.RTXML != "" || j.RTLog != "")
}

// Default is the configuration of an empty file.
func Default() *Config {
	return &Config{
		GitHub:    GitHub{Repo: "example/project", BaseBranch: "main", Remote: "origin"},
		Paths:     Paths{WorktreePattern: "wt-pr{pr}", CertPattern: "wt-cert{pr}"},
		Dashboard: Dashboard{Host: "127.0.0.1", Port: 8787, HeadlineHours: 24},
		Labels: Labels{Priority: "priority", HandsOff: "hands-off", LandAsap: "land-asap",
			MachinePrefix: "machine-", CreatorOnly: "creator-only"},
		Lane: Lane{HoldSeconds: 7200},
		Landing: Landing{
			MergeFlags:          Command{"--squash", "--auto"},
			StackMergeAction:    "merge_queue",
			RequiredChecks:      []string{"required"},
			AggregateChecks:     []string{"required"},
			YieldGraceMinutes:   3,
			EnqueueRetrySeconds: 15,
			AutoMergeHours:      24,
			MainHistoryCommits:  10,
		},
		Drafts: Drafts{
			Reviewer:           "@copilot",
			ReviewerPattern:    `(?i)^(?:app/)?copilot(?:-pull-request-reviewer)?(?:\[bot\])?$`,
			ReviewStartSeconds: 1800,
			ReadyRunSuffix:     "/ ready",
			PollSeconds:        120,
			IdleSeconds:        480,
			WatchTimeout:       21600,
		},
		Events:     Events{Interval: 90, IdleMinutes: 45, SupervisorIdleMinutes: 30, PausedMinutes: 60, AgentStaleHours: 6},
		Loops:      Loops{SuperviseSeconds: 300, CollectSeconds: 60},
		Retries:    Retries{ExpireDays: 7},
		Retention:  Retention{ClosedPRDays: 14, FileDays: 30},
		Efficiency: Efficiency{IdleGapMinutes: 30, CopilotDir: "~/.copilot"},
		Certification: Certification{
			ReadyRouterFormat: "json",
			SlotTimeout:       2700,
			CertHostWait:      2700,
			CertHostPoll:      30,
			LongHoldSeconds:   3600,
			BusyRetries:       1,
			BusyRetrySeconds:  120,
			StatusPrefix:      "local-ci/",
			LocalCommand:      Command{"just", "certify"},
		},
		RemoteTests: RemoteTests{Excludes: []string{".git", "out", ".venv", "node_modules", "target"}},
		Tests: Tests{
			NearestTimeout:         120,
			ActivityDays:           7,
			ReportDays:             14,
			ArtifactPattern:        `tests(?:-(.*))?`,
			ArtifactXMLNames:       []string{"pytest.xml"},
			TestRoots:              []string{"tests"},
			TestFilePattern:        `tests/(?:[^/]+/)*test_[^/]+\.py`,
			SourceRoots:            []string{"src", "scripts"},
			PythonImportRoots:      []string{"src", "."},
			ReleaseBranchPattern:   `v\d+\.\d+\.\d+(?:[-+][\w.-]+)?`,
			WorkflowGlob:           ".github/workflows/*.y*ml",
			JUnitClassPattern:      `((?:tests\.)?(?:[\w-]+\.)*test_[\w-]+)(?:\.(.+))?`,
			JUnitFilePattern:       `tests/[\w./-]+\.py`,
			JUnitPathPrefix:        "tests/",
			MaxHostedRunsPerStage:  54,
			MaxLocalReportsPerHost: 240,
		},
		Cleanup: Cleanup{OutputDirectory: "out", LinkScanRoots: []string{"."}},
	}
}

// DefaultHost is a [hosts.KEY] table with no keys.
func DefaultHost(key string) *Host {
	return &Host{Key: key, Slots: 1, IdleAlert: true, Dashboard: true, RTRoot: "scratch", CertRoot: "scratch"}
}

// file is the decoded document: the typed sections plus the host tables
// (each decoded over DefaultHost) and certification (decoded separately so
// dynamic *_args keys do not require re-parsing the whole TOML file).
type file struct {
	*Config
	HostTables    map[string]toml.Primitive `toml:"hosts"`
	Certification toml.Primitive            `toml:"certification"`
}

// Parse decodes TOML text over the defaults and validates it.
func Parse(text string) (*Config, error) {
	c := Default()
	doc := file{Config: c}
	md, err := toml.Decode(text, &doc)
	if err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	if md.IsDefined("certification") {
		if err := md.PrimitiveDecode(doc.Certification, &c.Certification); err != nil {
			return nil, fmt.Errorf("invalid configuration: %w", err)
		}
	}
	c.order = tableOrder(md.Keys())
	for _, key := range c.Keys("hosts") {
		if !slugRe.MatchString(key) {
			return nil, fmt.Errorf("invalid host entry: %q", key)
		}
		prim, ok := doc.HostTables[key]
		if !ok {
			continue
		}
		h := DefaultHost(key)
		if err := md.PrimitiveDecode(prim, h); err != nil {
			return nil, fmt.Errorf("invalid hosts.%s: %w", key, err)
		}
		c.Hosts = append(c.Hosts, h)
	}
	var targetArgKeys []string
	var unknown []string
	for _, key := range md.Undecoded() {
		if len(key) >= 2 && key[0] == "certification" && strings.HasSuffix(key[1], "_args") {
			if len(key) == 2 {
				targetArgKeys = append(targetArgKeys, key[1])
			}
			continue
		}
		unknown = append(unknown, key.String())
	}
	if len(targetArgKeys) > 0 {
		var rawCert map[string]any
		if err := md.PrimitiveDecode(doc.Certification, &rawCert); err != nil {
			return nil, fmt.Errorf("invalid configuration: %w", err)
		}
		c.Certification.TargetArgs = make(map[string]Command, len(targetArgKeys))
		for _, k := range targetArgKeys {
			target := strings.TrimSuffix(k, "_args")
			args, ok := stringList(rawCert[k])
			if !ok {
				return nil, fmt.Errorf("certification.%s must be an array of strings", k)
			}
			c.Certification.TargetArgs[target] = args
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("unknown configuration keys: %s", strings.Join(unknown, ", "))
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Load reads and parses a configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func stringList(v any) (Command, bool) {
	list, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make(Command, len(list))
	for i, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

// tableOrder records each table's keys in the order they first appear
// (an implicit parent table takes the position of its first descendant).
func tableOrder(keys []toml.Key) map[string][]string {
	order := map[string][]string{}
	seen := map[string]bool{}
	for _, k := range keys {
		for j := 1; j <= len(k); j++ {
			path := strings.Join(k[:j], "\x00")
			if seen[path] {
				continue
			}
			seen[path] = true
			parent := strings.Join(k[:j-1], "\x00")
			order[parent] = append(order[parent], k[j-1])
		}
	}
	return order
}

// Keys lists the keys of the table at path in file order.
func (c *Config) Keys(path ...string) []string {
	return c.order[strings.Join(path, "\x00")]
}

// Ordered returns m's keys: those at path in file order, then any others
// (set by code rather than read from a file) sorted.
func Ordered[V any](c *Config, m map[string]V, path ...string) []string {
	out := make([]string, 0, len(m))
	seen := map[string]bool{}
	for _, k := range c.Keys(path...) {
		if _, ok := m[k]; ok && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	var rest []string
	for k := range m {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

// Defined reports whether the file set the key at path.
func (c *Config) Defined(path ...string) bool {
	if len(path) == 0 {
		return true
	}
	for _, k := range c.Keys(path[:len(path)-1]...) {
		if k == path[len(path)-1] {
			return true
		}
	}
	return false
}

// Host returns the host table for key.
func (c *Config) Host(key string) (*Host, bool) {
	for _, h := range c.Hosts {
		if h.Key == key {
			return h, true
		}
	}
	return nil, false
}

// HostKeys lists the host keys in file order.
func (c *Config) HostKeys() []string {
	out := make([]string, len(c.Hosts))
	for i, h := range c.Hosts {
		out[i] = h.Key
	}
	return out
}

// SlotKeys lists the certification targets in file order.
func (c *Config) SlotKeys() []string {
	return Ordered(c, c.Certification.Slots, "certification", "slots")
}

// Validate checks values that the types do not constrain.
func (c *Config) Validate() error {
	var errs []error
	if !repoSlugRe.MatchString(c.GitHub.Repo) {
		errs = append(errs, errors.New("github.repo must be owner/name"))
	}
	for login, branches := range c.Landing.BotBranches {
		valid := botLoginRe.MatchString(login)
		for _, b := range branches {
			if f := strings.Fields(b); len(f) != 1 || f[0] != b {
				valid = false
			}
		}
		if !valid {
			errs = append(errs, errors.New("landing.bot_branches must map app/<login> keys to arrays of branch names"))
			break
		}
	}
	for _, e := range []struct {
		key string
		n   int
	}{{"idle_minutes", c.Events.IdleMinutes}, {"supervisor_idle_minutes", c.Events.SupervisorIdleMinutes}, {"paused_minutes", c.Events.PausedMinutes}, {"interval", c.Events.Interval}} {
		if e.n < 1 {
			errs = append(errs, fmt.Errorf("events.%s must be a positive integer", e.key))
		}
	}
	for _, h := range c.Hosts {
		for _, a := range h.Aliases {
			if strings.TrimSpace(a) == "" {
				errs = append(errs, fmt.Errorf("invalid aliases for %s: expected an array of names", h.Key))
				break
			}
		}
		for _, f := range []struct{ name, value string }{{"ssh", h.SSH}, {"process_probe_ssh", h.ProcessProbeSSH}} {
			if f.value != "" && !sshAliasRe.MatchString(f.value) {
				errs = append(errs, fmt.Errorf("invalid %s alias for %s", f.name, h.Key))
			}
		}
	}
	if _, err := c.GeneratedPattern(); err != nil {
		errs = append(errs, err)
	}
	patterns := []struct {
		key, re string
		defined bool
	}{
		{"tests.artifact_pattern", c.Tests.ArtifactPattern, c.Defined("tests", "artifact_pattern")},
		{"tests.test_file_pattern", c.Tests.TestFilePattern, c.Defined("tests", "test_file_pattern")},
		{"tests.release_branch_pattern", c.Tests.ReleaseBranchPattern, c.Defined("tests", "release_branch_pattern")},
		{"tests.junit_class_pattern", c.Tests.JUnitClassPattern, c.Defined("tests", "junit_class_pattern")},
		{"tests.junit_file_pattern", c.Tests.JUnitFilePattern, c.Defined("tests", "junit_file_pattern")},
		{"efficiency.lease_agent_pattern", c.Efficiency.LeaseAgentPattern, c.Defined("efficiency", "lease_agent_pattern")},
	}
	for _, a := range c.TestAreas() {
		patterns = append(patterns, struct {
			key, re string
			defined bool
		}{"tests.areas." + a.Name, a.Pattern, true})
	}
	for _, p := range patterns {
		if !p.defined || p.re == "" {
			continue
		}
		if _, err := regexp.Compile(p.re); err != nil {
			errs = append(errs, fmt.Errorf("invalid %s pattern: %w", p.key, err))
		}
	}
	if raw := strings.TrimSpace(c.Dashboard.URL); raw != "" {
		u, err := url.Parse(raw)
		bad := err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == ""
		if !bad {
			for i := 0; i < len(raw); i++ {
				if raw[i] <= 0x20 || raw[i] >= 0x7f {
					bad = true
					break
				}
			}
		}
		if bad {
			errs = append(errs, errors.New("dashboard.url must be an http:// or https:// URL"))
		}
	}
	if c.AzureBudget.Subscription != "" {
		if _, err := c.AzureBudget.SubscriptionID(); err != nil {
			errs = append(errs, err)
		}
		for _, a := range []struct {
			key string
			v   float64
		}{{"monthly_credit_usd", c.AzureBudget.MonthlyCreditUSD}, {"expected_burn_usd_per_day", c.AzureBudget.ExpectedBurnUSDPerDay}} {
			if !(a.v >= 0.01) || a.v > 1e300 {
				errs = append(errs, fmt.Errorf("azure_budget.%s must be at least $0.01", a.key))
			}
		}
	}
	return errors.Join(errs...)
}

// GeneratedPattern compiles lane.generated into one full-match regexp (nil
// when there are no patterns).
func (c *Config) GeneratedPattern() (*regexp.Regexp, error) {
	if len(c.Lane.Generated) == 0 {
		return nil, nil
	}
	if c.generatedRe != nil && slices.Equal(c.generatedSrc, c.Lane.Generated) {
		return c.generatedRe, nil
	}
	parts := make([]string, len(c.Lane.Generated))
	for i, r := range c.Lane.Generated {
		parts[i] = "(?:" + r + ")"
	}
	re, err := regexp.Compile(`\A(?:` + strings.Join(parts, "|") + `)\z`)
	if err != nil {
		return nil, fmt.Errorf("invalid lane.generated pattern: %w", err)
	}
	c.generatedSrc = slices.Clone(c.Lane.Generated)
	c.generatedRe = re
	return re, nil
}

// SubscriptionID is the canonical form of the subscription UUID.
func (a AzureBudget) SubscriptionID() (string, error) {
	s := strings.ReplaceAll(strings.ReplaceAll(a.Subscription, "urn:", ""), "uuid:", "")
	s = strings.ReplaceAll(strings.Trim(s, "{}"), "-", "")
	if !uuidHexRe.MatchString(s) {
		return "", errors.New("azure_budget.subscription must be an Azure subscription UUID")
	}
	h := strings.ToLower(s)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

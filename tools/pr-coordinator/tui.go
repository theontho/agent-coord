package prcoord

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func init() {
	registerCommand("tui", tuiMain)
	registerCommand("top", tuiMain)
}

// ---------------------------------------------------------------- tabs, keys & palette

type tuiTab int

const (
	tuiTabOverview tuiTab = iota
	tuiTabPRs
	tuiTabIssues
	tuiTabHosts
	tuiTabEvents
	tuiTabReports
	tuiTabGraph
	tuiTabCount
)

var tuiTabNames = [tuiTabCount]string{
	"Overview",
	"PRs",
	"Issues",
	"Hosts",
	"Events",
	"Reports",
	"Graph",
}

var tuiTabShort = [tuiTabCount]string{
	"Ov",
	"PR",
	"Is",
	"Ho",
	"Ev",
	"Rp",
	"Gr",
}

type tuiKey int

const (
	keyNone tuiKey = iota
	keyChar
	keyUp
	keyDown
	keyLeft
	keyRight
	keyPgUp
	keyPgDn
	keyHome
	keyEnd
	keyTab
	keyBacktab
	keyEnter
	keyEsc
	keyBackspace
	keyDelete
	keyCtrlA
	keyCtrlE
	keyCtrlK
	keyCtrlU
	keyCtrlW
	keyCtrlC
	keyCtrlL
	keyMouse
)

type tuiKeyEvent struct {
	kind         tuiKey
	ch           rune
	mouseBtn     int
	mouseCol     int
	mouseRow     int
	mouseRelease bool
}

type tuiPalette struct {
	color      bool
	reset      string
	bold       string
	dim        string
	border     string
	title      string
	cyan       string
	green      string
	yellow     string
	red        string
	magenta    string
	accent     string
	sel        string
	devBar     string
	devBarBold string
}

func makeTuiPalette(color bool) tuiPalette {
	if !color {
		return tuiPalette{}
	}
	return tuiPalette{
		color:      true,
		reset:      "\x1b[0m",
		bold:       "\x1b[1m",
		dim:        tuiColorMuted.FG(),
		border:     tuiColorBorder.FG(),
		title:      tuiColorTitle.BoldFG(),
		cyan:       tuiRGB{0x5c, 0xc8, 0xf0}.FG(),
		green:      tuiRGB{0x5f, 0xd3, 0xa0}.FG(),
		yellow:     tuiColorAmber.FG(),
		red:        tuiRGB{0xff, 0x5c, 0x5c}.FG(),
		magenta:    tuiRGB{0xc4, 0xb5, 0xfd}.FG(),
		accent:     tuiColorAmber.BoldFG(),
		sel:        "\x1b[1;38;2;240;244;248;48;2;42;52;68m",
		devBar:     "\x1b[38;2;64;43;8;48;2;246;196;83m",
		devBarBold: "\x1b[1;38;2;64;43;8;48;2;246;196;83m",
	}
}

// ---------------------------------------------------------------- domain view models

type tuiPRConflict struct {
	Other      int
	OtherTitle string
	Files      []string
}

type tuiPRCertRow struct {
	Cert     state.Cert
	SHAMatch int // 1 = matches PR head, -1 = mismatch, 0 = unknown
}

type tuiPRRow struct {
	Number         int
	Title          string
	Stage          string
	Bucket         string
	Machine        string
	Note           string
	Author         string
	Branch         string
	Head           string
	Draft          bool
	Merge          string
	Mergeable      string
	Auto           bool
	Queue          string
	Stack          *TriageStack
	Unresolved     int
	CopilotOnHead  bool
	CopilotReviews int
	ReviewRounds   int
	Rollup         string
	Local          map[string]string
	Failing        []string
	Labels         []string
	Issues         []int
	Priority       bool
	Train          *state.TrainEntry
	Certs          []state.Cert
	CertRows       []tuiPRCertRow
	WaitsFor       []int
	Blocking       []int
	Conflicts      []tuiPRConflict
	LaneHolder     bool
	Lifecycle      *lcSeries
}

type tuiIssueRow struct {
	Number       int
	Title        string
	State        string
	Author       string
	Assignees    []string
	Labels       []string
	UpdatedAt    string
	URL          string
	Eligibility  string // ELIGIBLE, PRIORITY, PARKED, ASSIGNED, CREATOR-ONLY, IN-PR, ACTIVE
	EligDetail   string
	AssignedHost string
	LinkedPRs    []int
	ActiveAgent  string
	FromTriage   bool
}

type tuiHostRow struct {
	Key          string
	Display      string
	Platform     string
	Description  string
	SSH          string
	Roles        []string
	Cores        int
	Slots        int
	CertPriority string
	RemoteAgents bool
	IdleAlert    bool
	Status       string // busy, idle, offline, unknown
	BusyCores    float64
	Task         string
	IdleMinutes  int
	IdleWarn     bool
	Probe        *state.Host
	Certs        []state.Cert
	Runs         []state.Run
	Agents       []state.Agent
}

type tuiEventRow struct {
	Kind       string // owner_ask, agent_ask, event, log
	ID         string
	QuestionID string // raw state.Question.ID.String() for owner_ask / agent_ask
	At         string
	Severity   string // critical, warn, info, ok, dim
	Badge      string
	Unseen     bool
	PR         string
	Agent      string
	Title      string
	Default    string
	Blocks     string
	Answer     string
	AnsweredAt string
	URL        string
}

type tuiSnapshot struct {
	rev                 uint64
	now                 time.Time
	projectName         string
	repo                string
	baseBranch          string
	webURL              string
	dashURL             string
	dashDialAddr        string
	dataDir             string
	configFile          string
	noConfig            bool
	formatBanner        string
	loadErr             string
	stateErr            string
	triageErr           string
	questionsErr        string
	trainErr            string
	journalErr          string
	lifecycleErr        string
	graphErr            string
	locksErr            string
	loadedLocal         bool
	state               *state.State
	questions           []state.Question
	agentQuestions      []state.Question
	train               []state.TrainEntry
	triage              map[int]*TriageRow
	journal             *Journal
	lifecycle           lcSnapshot
	graph               *Graph
	azure               azureBudgetValue
	azureValidUntil     time.Time
	azureEvalDay        int64
	azureCreditUSD      float64
	holdActive          bool
	yieldActive         bool
	laneHolders         []int
	runnerLimit         float64
	idleThresholdMin    int
	supIdleThresholdMin int
	certPrefix          string
	priorityLabel       string
	landAsapLabel       string
	machinePrefix       string
	prs                 []tuiPRRow
	hosts               []tuiHostRow
	events              []tuiEventRow
	unseenEvents        int
	ownerResumeCount    int
	supHeartbeat        string
	supHeartbeatAgeMin  int
	supHeartbeatStale   bool
	openOwnerAsks       int
	openAgentAsks       int
	issues              []tuiIssueRow
	issuesSource        string // "loading", "github", "local/triage", "error"
	issuesErr           string
	issuesViewer        string
	issuesLoaded        bool
	efficiencyReports   []tuiEfficiencyReportItem
	efficiencyErr       string
	lifecycleFlow       *lcFlow
	remoteProbes        map[string]tuiRemoteAgentProbe
}

// ---------------------------------------------------------------- project discovery & read-only resolution

type tuiLaunchOpts struct {
	Project         string
	ProjectExplicit bool
	ConfigFile      string
	DataDir         string
}

// tuiDiscoverProjects returns all configured project names from
// ~/.config/pr-coordinator/*.toml sorted alphabetically.
func tuiDiscoverProjects() []string {
	dir := filepath.Join(homePath("XDG_CONFIG_HOME", ".config"), "pr-coordinator")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".toml") {
			continue
		}
		base := strings.TrimSuffix(name, ".toml")
		if slugRe.MatchString(base) {
			names = append(names, base)
		}
	}
	sort.Strings(names)
	return names
}

// tuiResolveProject resolves a read-only *Project for the TUI without mutating
// any directory or file. It returns the project, whether config is missing, the
// discovered project list, and any fatal config error (only for explicit bad
// --config or corrupt TOML).
func tuiResolveProject(o tuiLaunchOpts) (proj *Project, noConfig bool, discovered []string, err error) {
	discovered = tuiDiscoverProjects()
	explicit := o.ProjectExplicit || o.ConfigFile != "" || o.DataDir != ""

	name := o.Project
	if name == "" {
		name = "default"
	}

	if !explicit {
		defaultFile := filepath.Join(homePath("XDG_CONFIG_HOME", ".config"), "pr-coordinator", "default.toml")
		if !Exists(defaultFile) && len(discovered) > 0 {
			name = discovered[0]
		}
	}

	p, err := NewProject(name, ProjectOpts{
		ConfigFile: o.ConfigFile,
		DataDir:    o.DataDir,
		Required:   false,
		ReadConfig: true,
	})
	if err != nil {
		return nil, false, discovered, err
	}
	if !Exists(p.ConfigFile) && o.DataDir == "" {
		noConfig = true
	}
	return p, noConfig, discovered, nil
}

// ---------------------------------------------------------------- immutable-Project local & async loaders

var tuiPRFilters = []string{"active", "all", "queue", "ready", "conflict", "draft", "failing"}
var tuiPRSorts = []string{"bucket", "number", "ci", "rounds"}
var tuiIssueFilters = []string{"eligible", "all", "priority", "assigned", "parked", "linked-pr"}
var tuiEventFilters = []string{"all", "asks", "events", "log"}

type tuiFileStat struct {
	exists  bool
	modNano int64
	size    int64
	isDir   bool
	dev     uint64
	ino     uint64
}

func tuiFileStatFromInfo(fi fs.FileInfo) tuiFileStat {
	if fi == nil {
		return tuiFileStat{}
	}
	dev, ino := tuiFileDevIno(fi)
	return tuiFileStat{
		exists:  true,
		modNano: fi.ModTime().UnixNano(),
		size:    fi.Size(),
		isDir:   fi.IsDir(),
		dev:     dev,
		ino:     ino,
	}
}

func tuiStatFile(path string) tuiFileStat {
	fi, err := os.Stat(path)
	if err != nil {
		return tuiFileStat{}
	}
	return tuiFileStatFromInfo(fi)
}

type tuiDatasetFingerprint struct {
	dataDir        string
	formatJSON     tuiFileStat
	dataDirStat    tuiFileStat
	stateJSON      tuiFileStat
	questions      tuiFileStat
	agentQuestions tuiFileStat
	trainJSON      tuiFileStat
	triageJSONL    tuiFileStat
	eventsJournal  tuiFileStat
	lifecycleJSON  tuiFileStat
	efficiencyDir  tuiFileStat
	azureBudget    tuiFileStat
	lockHold       tuiFileStat
	lockYield      tuiFileStat
	lockLane       tuiFileStat
}

func tuiStatDataset(proj *Project) tuiDatasetFingerprint {
	if proj == nil || proj.Data == "" {
		return tuiDatasetFingerprint{}
	}
	d := proj.Data
	fp := tuiDatasetFingerprint{
		dataDir:        d,
		formatJSON:     tuiStatFile(filepath.Join(d, formatFile)),
		stateJSON:      tuiStatFile(filepath.Join(d, "state.json")),
		questions:      tuiStatFile(filepath.Join(d, "questions.json")),
		agentQuestions: tuiStatFile(filepath.Join(d, "agent_questions.json")),
		trainJSON:      tuiStatFile(filepath.Join(d, "train.json")),
		triageJSONL:    tuiStatFile(filepath.Join(d, "triage.jsonl")),
		eventsJournal:  tuiStatFile(filepath.Join(d, eventsJournal)),
		lifecycleJSON:  tuiStatFile(filepath.Join(d, "lifecycle.json")),
		efficiencyDir:  tuiStatFile(filepath.Join(d, "efficiency")),
		azureBudget:    tuiStatFile(filepath.Join(d, "azure-budget.json")),
		lockHold:       tuiStatFile(filepath.Join(d, "locks", "hold")),
		lockYield:      tuiStatFile(filepath.Join(d, "locks", "yield")),
		lockLane:       tuiStatFile(filepath.Join(d, "locks", "lane.holders")),
	}
	if !fp.formatJSON.exists {
		fp.dataDirStat = tuiStatFile(d)
	}
	return fp
}

type tuiExtraLogStat struct {
	path string
	stat tuiFileStat
}

type tuiPRLogFingerprint struct {
	dataDir   string
	prNum     int
	logsDir   tuiFileStat
	activeLog tuiFileStat
	logPath   string
	prNote    string
	trainNote string
	extraLogs []tuiExtraLogStat
}

func (a tuiPRLogFingerprint) dirAndRefsEqual(b tuiPRLogFingerprint) bool {
	return a.dataDir == b.dataDir &&
		a.prNum == b.prNum &&
		a.logsDir == b.logsDir &&
		a.prNote == b.prNote &&
		a.trainNote == b.trainNote &&
		slices.Equal(a.extraLogs, b.extraLogs)
}

func (a tuiPRLogFingerprint) equal(b tuiPRLogFingerprint) bool {
	return a.dirAndRefsEqual(b) &&
		a.logPath == b.logPath &&
		a.activeLog == b.activeLog
}

func tuiStatPRLog(dataDir string, prNum int, activeLogPath, prNote, trainNote string) tuiPRLogFingerprint {
	fp := tuiPRLogFingerprint{
		dataDir:   dataDir,
		prNum:     prNum,
		logPath:   activeLogPath,
		prNote:    prNote,
		trainNote: trainNote,
	}
	if dataDir != "" {
		fp.logsDir = tuiStatFile(filepath.Join(dataDir, "logs"))
		_, outside := tuiRetryLogCandidates(dataDir, prNote, trainNote)
		if len(outside) > 0 {
			fp.extraLogs = make([]tuiExtraLogStat, len(outside))
			for i, p := range outside {
				fp.extraLogs[i] = tuiExtraLogStat{path: p, stat: tuiStatFile(p)}
			}
		}
	}
	if activeLogPath != "" {
		fp.activeLog = tuiStatFile(activeLogPath)
	}
	return fp
}

type tuiLocalFileCache struct {
	dataDir string

	stateStat tuiFileStat
	stateVal  *state.State

	questionsStat tuiFileStat
	questionsVal  []state.Question

	agentQStat tuiFileStat
	agentQVal  []state.Question

	trainStat tuiFileStat
	trainVal  []state.TrainEntry

	triageStat tuiFileStat
	triageVal  map[int]*TriageRow

	journalStat tuiFileStat
	journalVal  *Journal

	lifecycleStat tuiFileStat
	lifecycleVal  lcSnapshot

	effDirStat tuiFileStat
	effReports []tuiEfficiencyReportItem
	effErr     string

	azureStat      tuiFileStat
	azureCache     *azureBudgetCache
	azureErr       error
	azureHasCached bool
}

var tuiSnapRevCounter atomic.Uint64

const tuiLifecycleTailBytes int64 = 128 * 1024

type tuiLifecycleReviewOnly struct {
	ReviewRounds []lcReviewRound `json:"review_rounds"`
}

type tuiLifecycleRevKey struct {
	path string
	stat tuiFileStat
	head [64]byte
	tail [64]byte
}

type tuiLifecycleRevEntry struct {
	key    tuiLifecycleRevKey
	rounds []lcReviewRound
	err    error
	seq    uint64
}

var (
	tuiLifecycleRevMu    sync.Mutex
	tuiLifecycleRevSeq   uint64
	tuiLifecycleRevCache = map[string]tuiLifecycleRevEntry{}
)

// tuiLoadLifecycleReviewRounds reads review_rounds from lifecycle.json while
// preserving full-document JSON syntax validation. For files larger than
// tuiLifecycleTailBytes it validates each distinct file revision (path, stat,
// head/tail bytes) once and caches its validated review_rounds.
func tuiLoadLifecycleReviewRounds(path string) ([]lcReviewRound, error) {
	clean := filepath.Clean(path)
	f, err := os.Open(clean)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}

	if fi.Size() > tuiLifecycleTailBytes {
		var key tuiLifecycleRevKey
		key.path = clean
		key.stat = tuiFileStatFromInfo(fi)
		hn, herr := f.ReadAt(key.head[:], 0)
		tn, terr := f.ReadAt(key.tail[:], fi.Size()-int64(len(key.tail)))
		if (herr == nil || errors.Is(herr, io.EOF)) && hn > 0 &&
			(terr == nil || errors.Is(terr, io.EOF)) && tn > 0 {
			tuiLifecycleRevMu.Lock()
			cached, ok := tuiLifecycleRevCache[clean]
			tuiLifecycleRevMu.Unlock()
			if ok && cached.key == key {
				if cached.err != nil {
					return nil, cached.err
				}
				return slices.Clone(cached.rounds), nil
			}

			raw, rerr := io.ReadAll(f)
			if rerr != nil {
				return nil, rerr
			}
			var partial tuiLifecycleReviewOnly
			uerr := json.Unmarshal(raw, &partial)

			tuiLifecycleRevMu.Lock()
			tuiLifecycleRevSeq++
			if len(tuiLifecycleRevCache) >= 16 {
				var oldestK string
				var oldestSeq uint64 = ^uint64(0)
				for k, v := range tuiLifecycleRevCache {
					if v.seq < oldestSeq {
						oldestSeq = v.seq
						oldestK = k
					}
				}
				if oldestK != "" {
					delete(tuiLifecycleRevCache, oldestK)
				}
			}
			tuiLifecycleRevCache[clean] = tuiLifecycleRevEntry{
				key:    key,
				rounds: slices.Clone(partial.ReviewRounds),
				err:    uerr,
				seq:    tuiLifecycleRevSeq,
			}
			tuiLifecycleRevMu.Unlock()

			if uerr != nil {
				return nil, uerr
			}
			return partial.ReviewRounds, nil
		}
	}

	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	var partial tuiLifecycleReviewOnly
	if uerr := json.Unmarshal(raw, &partial); uerr != nil {
		return nil, uerr
	}
	return partial.ReviewRounds, nil
}

// tuiLoadLocalSnapshot reads all local coordinator datasets for proj without
// reading global P or mutating any file on disk.
func tuiLoadLocalSnapshot(proj *Project, noConfig bool, now time.Time) tuiSnapshot {
	return tuiLoadLocalSnapshotWithCache(proj, noConfig, now, nil)
}

func tuiLoadLocalSnapshotWithCache(proj *Project, noConfig bool, now time.Time, cache *tuiLocalFileCache) tuiSnapshot {
	if now.IsZero() {
		now = time.Now()
	}
	snap := tuiSnapshot{
		rev:                tuiSnapRevCounter.Add(1),
		now:                now,
		noConfig:           noConfig,
		loadedLocal:        true,
		state:              &state.State{},
		triage:             map[int]*TriageRow{},
		journal:            &Journal{},
		supHeartbeatAgeMin: -1,
		issuesSource:       "local/triage",
	}
	if proj == nil {
		return snap
	}
	if cache != nil && cache.dataDir != proj.Data {
		*cache = tuiLocalFileCache{dataDir: proj.Data}
	}
	snap.projectName = proj.Name
	snap.repo = proj.Repo
	snap.baseBranch = proj.Base
	snap.webURL = proj.Web
	snap.dashURL, snap.dashDialAddr = tuiDeriveDashboardURL(proj, noConfig)
	snap.dataDir = proj.Data
	snap.configFile = proj.ConfigFile
	if proj.Cfg != nil {
		snap.runnerLimit = proj.Cfg.Dashboard.RunnerLimit
		snap.idleThresholdMin = proj.Cfg.Events.IdleMinutes
		snap.supIdleThresholdMin = proj.Cfg.Events.SupervisorIdleMinutes
		snap.certPrefix = proj.Cfg.Certification.StatusPrefix
		snap.priorityLabel = proj.Cfg.Labels.Priority
		snap.landAsapLabel = proj.Cfg.Labels.LandAsap
		snap.machinePrefix = proj.Cfg.Labels.MachinePrefix
		snap.azureCreditUSD = proj.Cfg.AzureBudget.MonthlyCreditUSD
	}

	// Read-only data format check (never writes format.json).
	if ver, hasData, err := readDataFormat(proj.Data); err != nil {
		snap.formatBanner = err.Error()
	} else if hasData && ver < dataFormatVersion {
		snap.formatBanner = fmt.Sprintf("Data dir is format %d; run: pr-coord --project %s migrate-data", ver, proj.Name)
	} else if hasData && ver > dataFormatVersion {
		snap.formatBanner = fmt.Sprintf("Data dir is format %d (newer than %d); update pr-coord", ver, dataFormatVersion)
	}

	var errs []string
	recordErr := func(label string, err error) string {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			msg := label + ": " + err.Error()
			errs = append(errs, msg)
			return msg
		}
		return ""
	}

	// state.json
	statePath := filepath.Join(proj.Data, "state.json")
	var stStat tuiFileStat
	if cache != nil {
		stStat = tuiStatFile(statePath)
	}
	if cache != nil && stStat.exists && stStat == cache.stateStat && cache.stateVal != nil {
		snap.state = cache.stateVal
	} else if st, err := state.Load(statePath); err == nil && st != nil {
		snap.state = st
		if cache != nil && stStat.exists {
			cache.stateStat = stStat
			cache.stateVal = st
		}
	} else {
		snap.stateErr = recordErr("state.json", err)
		if cache != nil {
			cache.stateStat = tuiFileStat{}
			cache.stateVal = nil
		}
	}

	// questions.json & agent_questions.json
	var qErrs []string
	qPath := filepath.Join(proj.Data, "questions.json")
	var qStat tuiFileStat
	if cache != nil {
		qStat = tuiStatFile(qPath)
	}
	if cache != nil && qStat.exists && qStat == cache.questionsStat {
		snap.questions = cache.questionsVal
	} else if qs, err := state.LoadQuestions(qPath); err == nil {
		snap.questions = qs
		if cache != nil && qStat.exists {
			cache.questionsStat = qStat
			cache.questionsVal = qs
		}
	} else if m := recordErr("questions.json", err); m != "" {
		qErrs = append(qErrs, m)
		if cache != nil {
			cache.questionsStat = tuiFileStat{}
			cache.questionsVal = nil
		}
	}
	aqPath := filepath.Join(proj.Data, "agent_questions.json")
	var aqStat tuiFileStat
	if cache != nil {
		aqStat = tuiStatFile(aqPath)
	}
	if cache != nil && aqStat.exists && aqStat == cache.agentQStat {
		snap.agentQuestions = cache.agentQVal
	} else if aqs, err := state.LoadQuestions(aqPath); err == nil {
		snap.agentQuestions = aqs
		if cache != nil && aqStat.exists {
			cache.agentQStat = aqStat
			cache.agentQVal = aqs
		}
	} else if m := recordErr("agent_questions.json", err); m != "" {
		qErrs = append(qErrs, m)
		if cache != nil {
			cache.agentQStat = tuiFileStat{}
			cache.agentQVal = nil
		}
	}
	if len(qErrs) > 0 {
		snap.questionsErr = strings.Join(qErrs, "; ")
	}

	// train.json
	trPath := filepath.Join(proj.Data, "train.json")
	var trStat tuiFileStat
	if cache != nil {
		trStat = tuiStatFile(trPath)
	}
	if cache != nil && trStat.exists && trStat == cache.trainStat {
		snap.train = cache.trainVal
	} else if tr, err := state.LoadTrain(trPath); err == nil {
		snap.train = tr
		if cache != nil && trStat.exists {
			cache.trainStat = trStat
			cache.trainVal = tr
		}
	} else {
		snap.trainErr = recordErr("train.json", err)
		if cache != nil {
			cache.trainStat = tuiFileStat{}
			cache.trainVal = nil
		}
	}

	// triage.jsonl (tolerates partial last line just like loadTriageRows,
	// but surfaces read errors or completely corrupt files).
	triagePath := filepath.Join(proj.Data, "triage.jsonl")
	var triageStat tuiFileStat
	if cache != nil {
		triageStat = tuiStatFile(triagePath)
	}
	if cache != nil && triageStat.exists && triageStat == cache.triageStat && cache.triageVal != nil {
		snap.triage = cache.triageVal
	} else if raw, err := os.ReadFile(triagePath); err == nil {
		var firstParseErr error
		nonEmptyLines := 0
		for _, line := range splitLines(string(raw)) {
			if strings.TrimSpace(line) == "" {
				continue
			}
			nonEmptyLines++
			row := &TriageRow{}
			if uerr := json.Unmarshal([]byte(line), row); uerr == nil && row.N > 0 {
				snap.triage[row.N] = row
			} else if uerr != nil && firstParseErr == nil {
				firstParseErr = uerr
			}
		}
		if len(snap.triage) == 0 && nonEmptyLines > 0 && firstParseErr != nil {
			snap.triageErr = recordErr("triage.jsonl", firstParseErr)
			if cache != nil {
				cache.triageStat = tuiFileStat{}
				cache.triageVal = nil
			}
		} else if cache != nil && triageStat.exists {
			cache.triageStat = triageStat
			cache.triageVal = snap.triage
		}
	} else {
		snap.triageErr = recordErr("triage.jsonl", err)
		if cache != nil {
			cache.triageStat = tuiFileStat{}
			cache.triageVal = nil
		}
	}

	// events_journal.json (strictly read-only).
	jPath := filepath.Join(proj.Data, eventsJournal)
	var jStat tuiFileStat
	if cache != nil {
		jStat = tuiStatFile(jPath)
	}
	if cache != nil && jStat.exists && jStat == cache.journalStat && cache.journalVal != nil {
		snap.journal = cache.journalVal
	} else {
		j := &Journal{}
		if err := state.ReadJSON(jPath, j); err == nil {
			snap.journal = j
			if cache != nil && jStat.exists {
				cache.journalStat = jStat
				cache.journalVal = j
			}
		} else {
			snap.journalErr = recordErr(eventsJournal, err)
			if cache != nil {
				cache.journalStat = tuiFileStat{}
				cache.journalVal = nil
			}
		}
	}

	// lifecycle.json (read-only; cache validated review_rounds by stat and lazy-load
	// full lifecycle flow / per-PR segments only when 6:Reports flow or PR View opens;
	// surface non-ErrNotExist read/parse errors).
	lcPath := filepath.Join(proj.Data, "lifecycle.json")
	var lcStat tuiFileStat
	if cache != nil {
		lcStat = tuiStatFile(lcPath)
	}
	if cache != nil && lcStat.exists && lcStat == cache.lifecycleStat {
		snap.lifecycle = cache.lifecycleVal
	} else if rounds, err := tuiLoadLifecycleReviewRounds(lcPath); err == nil {
		lc := lcSnapshot{ReviewRounds: rounds}
		snap.lifecycle = lc
		if cache != nil && lcStat.exists {
			cache.lifecycleStat = lcStat
			cache.lifecycleVal = lc
		}
	} else {
		snap.lifecycleErr = recordErr("lifecycle.json", err)
		if cache != nil {
			cache.lifecycleStat = tuiFileStat{}
			cache.lifecycleVal = lcSnapshot{}
		}
	}

	// efficiency/*.json (read-only).
	effDirStat := tuiStatFile(filepath.Join(proj.Data, "efficiency"))
	if cache != nil && effDirStat.exists && effDirStat == cache.effDirStat && cache.effErr == "" {
		snap.efficiencyReports = cache.effReports
	} else {
		reps, effErr := tuiLoadEfficiencyReports(proj.Data)
		snap.efficiencyReports = reps
		if effErr != "" {
			snap.efficiencyErr = effErr
			errs = append(errs, effErr)
		}
		if cache != nil {
			cache.effDirStat = effDirStat
			cache.effReports = reps
			cache.effErr = effErr
		}
	}

	// azure-budget.json (read-only).
	if proj.Cfg != nil && proj.Cfg.AzureBudget.Subscription != "" {
		azPath := azureBudgetPath(proj)
		var azStat tuiFileStat
		if cache != nil {
			azStat = tuiStatFile(azPath)
		}
		if cache != nil && cache.azureHasCached && azStat == cache.azureStat {
			snap.azure, snap.azureValidUntil = azureBudgetStatusFromCache(proj, cache.azureCache, cache.azureErr, now.UTC())
		} else {
			var az azureBudgetCache
			err := state.ReadJSON(azPath, &az)
			var azPtr *azureBudgetCache
			if err == nil {
				azPtr = &az
			}
			snap.azure, snap.azureValidUntil = azureBudgetStatusFromCache(proj, azPtr, err, now.UTC())
			if cache != nil {
				cache.azureStat = azStat
				cache.azureCache = azPtr
				cache.azureErr = err
				cache.azureHasCached = true
			}
		}
		snap.azureEvalDay = now.UTC().Unix() / 86400
	} else if proj.Cfg != nil {
		snap.azure = azureBudgetValue{Status: "disabled"}
	}

	// Live lock markers (read-only).
	snap.holdActive = Exists(filepath.Join(proj.Data, "locks", "hold"))
	if fi, err := os.Stat(filepath.Join(proj.Data, "locks", "yield")); err == nil {
		snap.yieldActive = !yieldRunnersStale(fi)
	}
	if raw, err := os.ReadFile(filepath.Join(proj.Data, "locks", "lane.holders")); err == nil {
		nonEmpty := 0
		var firstParseErr error
		for _, line := range splitLines(string(raw)) {
			if fields := strings.Fields(line); len(fields) > 0 {
				nonEmpty++
				if n, aerr := strconv.Atoi(fields[0]); aerr == nil && n > 0 {
					snap.laneHolders = append(snap.laneHolders, n)
				} else if firstParseErr == nil {
					if aerr != nil {
						firstParseErr = aerr
					} else {
						firstParseErr = fmt.Errorf("invalid lane holder %q", fields[0])
					}
				}
			}
		}
		if len(snap.laneHolders) == 0 && nonEmpty > 0 && firstParseErr != nil {
			snap.locksErr = recordErr("locks/lane.holders", firstParseErr)
		}
	} else {
		snap.locksErr = recordErr("locks/lane.holders", err)
	}

	// Decode graph from state.Graph.
	if len(snap.state.Graph) > 0 {
		var g Graph
		if uerr := json.Unmarshal(snap.state.Graph, &g); uerr == nil {
			snap.graph = &g
		} else {
			snap.graphErr = recordErr("state.graph", uerr)
		}
	}

	if len(errs) > 0 {
		snap.loadErr = strings.Join(errs, "; ")
	}

	// Derive joined PRs, hosts, events, and triage fallback issues.
	snap.prs = tuiBuildPRRows(&snap)
	snap.hosts = tuiBuildHostRows(proj, &snap)
	tuiBuildEvents(&snap)
	snap.issues = tuiBuildTriageFallbackIssues(&snap)
	tuiSanitizeSnapshot(&snap)

	return snap
}

func tuiComputeSHAMatch(certSHA, headSHA string) int {
	certSHA = strings.TrimSpace(certSHA)
	headSHA = strings.TrimSpace(headSHA)
	if certSHA == "" || headSHA == "" {
		return 0
	}
	if strings.HasPrefix(headSHA, certSHA) || strings.HasPrefix(certSHA, headSHA) {
		return 1
	}
	return -1
}

func tuiSanitizeSnapshot(snap *tuiSnapshot) {
	if snap == nil {
		return
	}
	snap.formatBanner = tuiSanitizeText(snap.formatBanner)
	snap.loadErr = tuiSanitizeText(snap.loadErr)
	snap.stateErr = tuiSanitizeText(snap.stateErr)
	snap.triageErr = tuiSanitizeText(snap.triageErr)
	snap.questionsErr = tuiSanitizeText(snap.questionsErr)
	snap.trainErr = tuiSanitizeText(snap.trainErr)
	snap.journalErr = tuiSanitizeText(snap.journalErr)
	snap.lifecycleErr = tuiSanitizeText(snap.lifecycleErr)
	snap.graphErr = tuiSanitizeText(snap.graphErr)
	snap.locksErr = tuiSanitizeText(snap.locksErr)
	snap.issuesErr = tuiSanitizeText(snap.issuesErr)
	snap.efficiencyErr = tuiSanitizeText(snap.efficiencyErr)
	for i := range snap.efficiencyReports {
		notes := snap.efficiencyReports[i].Report.CoverageNotes
		for j := range notes {
			notes[j] = tuiSanitizeText(notes[j])
		}
	}
	if snap.lifecycleFlow != nil {
		for i := range snap.lifecycleFlow.Rows {
			snap.lifecycleFlow.Rows[i].Title = tuiSanitizeText(snap.lifecycleFlow.Rows[i].Title)
			snap.lifecycleFlow.Rows[i].URL = tuiSanitizeText(snap.lifecycleFlow.Rows[i].URL)
		}
	}
	for k, rp := range snap.remoteProbes {
		rp.Output = tuiSanitizeText(rp.Output)
		rp.Err = tuiSanitizeText(rp.Err)
		snap.remoteProbes[k] = rp
	}
	snap.projectName = tuiSanitizeText(snap.projectName)
	snap.repo = tuiSanitizeText(snap.repo)
	snap.baseBranch = tuiSanitizeText(snap.baseBranch)
	snap.dashURL = tuiSanitizeText(snap.dashURL)
	snap.dashDialAddr = tuiSanitizeText(snap.dashDialAddr)
	if snap.state != nil {
		snap.state.Headline = tuiSanitizeText(snap.state.Headline)
		for i := range snap.state.Agents {
			snap.state.Agents[i].Name = tuiSanitizeText(snap.state.Agents[i].Name)
			snap.state.Agents[i].PR = tuiSanitizeText(snap.state.Agents[i].PR)
			snap.state.Agents[i].Task = tuiSanitizeText(snap.state.Agents[i].Task)
			snap.state.Agents[i].Machine = tuiSanitizeText(snap.state.Agents[i].Machine)
		}
		for i := range snap.state.Runs {
			snap.state.Runs[i].Label = tuiSanitizeText(snap.state.Runs[i].Label)
			snap.state.Runs[i].Cmd = tuiSanitizeText(snap.state.Runs[i].Cmd)
			snap.state.Runs[i].Host = tuiSanitizeText(snap.state.Runs[i].Host)
		}
		for i := range snap.state.Log {
			snap.state.Log[i].At = tuiSanitizeText(snap.state.Log[i].At)
			snap.state.Log[i].Text = tuiSanitizeText(snap.state.Log[i].Text)
		}
	}
	for i := range snap.questions {
		snap.questions[i].PR = tuiSanitizeText(snap.questions[i].PR)
		snap.questions[i].Question = tuiSanitizeText(snap.questions[i].Question)
		snap.questions[i].Default = tuiSanitizeText(snap.questions[i].Default)
		snap.questions[i].Blocks = tuiSanitizeText(snap.questions[i].Blocks)
		snap.questions[i].Answer = tuiSanitizeText(snap.questions[i].Answer)
	}
	for i := range snap.agentQuestions {
		snap.agentQuestions[i].Agent = tuiSanitizeText(snap.agentQuestions[i].Agent)
		snap.agentQuestions[i].PR = tuiSanitizeText(snap.agentQuestions[i].PR)
		snap.agentQuestions[i].Question = tuiSanitizeText(snap.agentQuestions[i].Question)
		snap.agentQuestions[i].Default = tuiSanitizeText(snap.agentQuestions[i].Default)
		snap.agentQuestions[i].Blocks = tuiSanitizeText(snap.agentQuestions[i].Blocks)
		snap.agentQuestions[i].Answer = tuiSanitizeText(snap.agentQuestions[i].Answer)
	}
	for i := range snap.prs {
		p := &snap.prs[i]
		p.Title = tuiSanitizeText(p.Title)
		p.Stage = tuiSanitizeText(p.Stage)
		p.Machine = tuiSanitizeText(p.Machine)
		p.Note = tuiSanitizeText(p.Note)
		p.Author = tuiSanitizeText(p.Author)
		p.Branch = tuiSanitizeText(p.Branch)
		p.Head = tuiSanitizeText(p.Head)
		for j := range p.Labels {
			p.Labels[j] = tuiSanitizeText(p.Labels[j])
		}
		for j := range p.Failing {
			p.Failing[j] = tuiSanitizeText(p.Failing[j])
		}
		if p.Train != nil {
			tr := *p.Train
			tr.Stage = tuiSanitizeText(tr.Stage)
			tr.Worktree = tuiSanitizeText(tr.Worktree)
			tr.Note = tuiSanitizeText(tr.Note)
			p.Train = &tr
		}
		for j := range p.Conflicts {
			p.Conflicts[j].OtherTitle = tuiSanitizeText(p.Conflicts[j].OtherTitle)
			for k := range p.Conflicts[j].Files {
				p.Conflicts[j].Files[k] = tuiSanitizeText(p.Conflicts[j].Files[k])
			}
		}
		for j := range p.Certs {
			p.Certs[j].Target = tuiSanitizeText(p.Certs[j].Target)
			p.Certs[j].Status = tuiSanitizeText(p.Certs[j].Status)
			p.Certs[j].Host = tuiSanitizeText(p.Certs[j].Host)
			p.Certs[j].SHA = tuiSanitizeText(p.Certs[j].SHA)
		}
		for j := range p.CertRows {
			p.CertRows[j].Cert.Target = tuiSanitizeText(p.CertRows[j].Cert.Target)
			p.CertRows[j].Cert.Status = tuiSanitizeText(p.CertRows[j].Cert.Status)
			p.CertRows[j].Cert.Host = tuiSanitizeText(p.CertRows[j].Cert.Host)
			p.CertRows[j].Cert.SHA = tuiSanitizeText(p.CertRows[j].Cert.SHA)
		}
	}
	for i := range snap.hosts {
		h := &snap.hosts[i]
		h.Display = tuiSanitizeText(h.Display)
		h.Platform = tuiSanitizeText(h.Platform)
		h.Description = tuiSanitizeText(h.Description)
		h.Task = tuiSanitizeText(h.Task)
		if h.Probe != nil {
			pr := *h.Probe
			pr.Summary = tuiSanitizeText(pr.Summary)
			if len(pr.Leases) > 0 {
				ls := make([]state.Lease, len(pr.Leases))
				for j, l := range pr.Leases {
					l.Label = tuiSanitizeText(l.Label)
					l.Unit = tuiSanitizeText(l.Unit)
					for k := range l.Warnings {
						l.Warnings[k] = tuiSanitizeText(l.Warnings[k])
					}
					ls[j] = l
				}
				pr.Leases = ls
			}
			h.Probe = &pr
		}
	}
	for i := range snap.events {
		e := &snap.events[i]
		e.ID = tuiSanitizeText(e.ID)
		e.At = tuiSanitizeText(e.At)
		e.PR = tuiSanitizeText(e.PR)
		e.Agent = tuiSanitizeText(e.Agent)
		e.Title = tuiSanitizeText(e.Title)
		e.Default = tuiSanitizeText(e.Default)
		e.Blocks = tuiSanitizeText(e.Blocks)
		e.Answer = tuiSanitizeText(e.Answer)
		e.URL = tuiSanitizeText(e.URL)
	}
	for i := range snap.issues {
		tuiSanitizeIssue(&snap.issues[i])
	}
}

func tuiSanitizeIssue(is *tuiIssueRow) {
	is.Title = tuiSanitizeText(is.Title)
	is.Author = tuiSanitizeText(is.Author)
	is.EligDetail = tuiSanitizeText(is.EligDetail)
	is.AssignedHost = tuiSanitizeText(is.AssignedHost)
	is.ActiveAgent = tuiSanitizeText(is.ActiveAgent)
	is.URL = tuiSanitizeText(is.URL)
	for i := range is.Assignees {
		is.Assignees[i] = tuiSanitizeText(is.Assignees[i])
	}
	for i := range is.Labels {
		is.Labels[i] = tuiSanitizeText(is.Labels[i])
	}
}

func tuiPRBucketOrder(b string) int {
	switch b {
	case "queue":
		return 0
	case "ready":
		return 1
	case "conflict":
		return 2
	case "waiting-capacity":
		return 3
	case "draft":
		return 4
	case "unknown":
		return 5
	case "done":
		return 6
	default:
		return 7
	}
}

func tuiBuildPRRows(snap *tuiSnapshot) []tuiPRRow {
	dd := &dashboardData{
		State:  snap.state,
		Triage: snap.triage,
		Train:  snap.train,
	}
	basePRs := dd.dashboardPRs()
	seen := make(map[int]bool, len(basePRs))
	for _, p := range basePRs {
		seen[p.Number] = true
	}
	// Include any PR present in triage.jsonl that hasn't been synced into state.PRs yet.
	var extraNums []int
	for n := range snap.triage {
		if !seen[n] {
			extraNums = append(extraNums, n)
		}
	}
	sort.Ints(extraNums)
	for _, n := range extraNums {
		t := snap.triage[n]
		stage := "todo"
		if t.Draft {
			stage = "draft"
		} else if deref(t.Queue) != "" {
			stage = "queued"
		} else if t.Merge == "DIRTY" {
			stage = "conflict"
		}
		basePRs = append(basePRs, state.PR{
			Number: n,
			Title:  t.Title,
			Stage:  stage,
		})
	}

	trainByPR := map[int]*state.TrainEntry{}
	for i := range snap.train {
		e := snap.train[i]
		trainByPR[e.PR] = &e
	}
	certsByPR := map[int][]state.Cert{}
	for _, c := range snap.state.Certs {
		certsByPR[c.PR] = append(certsByPR[c.PR], c)
	}
	roundsByPR := map[int]int{}
	for _, r := range snap.lifecycle.ReviewRounds {
		roundsByPR[r.PR] = r.Rounds
	}
	lcByPR := map[int]*lcSeries{}
	for _, s := range snap.lifecycle.PRs {
		if s != nil {
			lcByPR[s.Number] = s
		}
	}
	holderSet := map[int]bool{}
	for _, n := range snap.laneHolders {
		holderSet[n] = true
	}
	titleByPR := map[int]string{}
	for _, p := range basePRs {
		titleByPR[p.Number] = p.Title
	}
	waitsByPR := map[int][]int{}
	blockingByPR := map[int][]int{}
	conflictsByPR := map[int][]tuiPRConflict{}
	if snap.graph != nil {
		for _, gn := range snap.graph.Nodes {
			if gn.Holder {
				holderSet[gn.N] = true
			}
			if titleByPR[gn.N] == "" && gn.Title != "" {
				titleByPR[gn.N] = gn.Title
			}
		}
		for _, w := range snap.graph.Waits {
			waitsByPR[w.From] = append(waitsByPR[w.From], w.To)
			blockingByPR[w.To] = append(blockingByPR[w.To], w.From)
		}
		for _, c := range snap.graph.Conflicts {
			conflictsByPR[c.A] = append(conflictsByPR[c.A], tuiPRConflict{
				Other:      c.B,
				OtherTitle: titleByPR[c.B],
				Files:      slices.Clone(c.Files),
			})
			conflictsByPR[c.B] = append(conflictsByPR[c.B], tuiPRConflict{
				Other:      c.A,
				OtherTitle: titleByPR[c.A],
				Files:      slices.Clone(c.Files),
			})
		}
	}

	out := make([]tuiPRRow, 0, len(basePRs))
	for _, p := range basePRs {
		t := snap.triage[p.Number]
		row := tuiPRRow{
			Number:     p.Number,
			Title:      p.Title,
			Stage:      p.Stage,
			Bucket:     dd.bucket(p),
			Machine:    p.Machine,
			Note:       p.Note,
			Train:      trainByPR[p.Number],
			Certs:      certsByPR[p.Number],
			WaitsFor:   waitsByPR[p.Number],
			Blocking:   blockingByPR[p.Number],
			Conflicts:  conflictsByPR[p.Number],
			LaneHolder: holderSet[p.Number],
			Lifecycle:  lcByPR[p.Number],
		}
		if t != nil {
			if row.Title == "" {
				row.Title = t.Title
			}
			row.Author = deref(t.Author)
			row.Branch = t.Branch
			row.Head = t.Head
			row.Draft = t.Draft
			row.Merge = t.Merge
			row.Mergeable = t.Mergeable
			row.Auto = t.Auto
			row.Queue = deref(t.Queue)
			row.Stack = t.Stack
			row.Unresolved = t.Unresolved
			row.CopilotOnHead = t.CopilotOnHead
			row.CopilotReviews = t.CopilotReviews
			row.Rollup = deref(t.Rollup)
			row.Local = t.Local
			row.Failing = slices.Clone(t.Failing)
			row.Labels = slices.Clone(t.Labels)
			row.Issues = slices.Clone(t.Issues)
			for _, lab := range t.Labels {
				if (snap.priorityLabel != "" && lab == snap.priorityLabel) ||
					(snap.landAsapLabel != "" && lab == snap.landAsapLabel) {
					row.Priority = true
				}
			}
		}
		row.ReviewRounds = max(roundsByPR[p.Number], row.CopilotReviews)
		if len(row.Certs) > 0 {
			row.CertRows = make([]tuiPRCertRow, len(row.Certs))
			for ci, c := range row.Certs {
				row.CertRows[ci] = tuiPRCertRow{
					Cert:     c,
					SHAMatch: tuiComputeSHAMatch(c.SHA, row.Head),
				}
			}
		}
		out = append(out, row)
	}
	return out
}

func tuiBuildHostRows(proj *Project, snap *tuiSnapshot) []tuiHostRow {
	var specs []*config.Host
	if proj != nil && proj.Cfg != nil {
		specs = proj.Cfg.Hosts
	}
	var cfg *config.Config
	if proj != nil {
		cfg = proj.Cfg
	}
	busy := hostActivityBusyHosts(snap.state, cfg)
	nowUnix := float64(snap.now.Unix())
	idleWarnMin := 0
	if snap.idleThresholdMin > 0 {
		idleWarnMin = max(1, (snap.idleThresholdMin*3)/4)
	}

	buildRow := func(spec *config.Host) tuiHostRow {
		key := spec.Key
		probe := snap.state.Hosts[key]
		row := tuiHostRow{
			Key:          key,
			Display:      spec.DisplayName(),
			Platform:     spec.Platform,
			Description:  spec.Description,
			SSH:          spec.SSH,
			Roles:        slices.Clone(spec.Roles),
			Cores:        spec.Cores,
			Slots:        spec.Slots,
			CertPriority: spec.CertPriority,
			RemoteAgents: spec.RemoteAgents,
			IdleAlert:    spec.IdleAlert,
			IdleMinutes:  -1,
			Probe:        probe,
		}
		var parts []string
		for _, c := range snap.state.Certs {
			if c.Host == key {
				row.Certs = append(row.Certs, c)
				if c.Status == "running" {
					parts = append(parts, fmt.Sprintf("cert #%d %s", c.PR, c.Target))
				}
			}
		}
		for _, r := range snap.state.Runs {
			if r.Host == key {
				row.Runs = append(row.Runs, r)
				if r.Status == "running" {
					parts = append(parts, "rt "+r.Label)
				}
			}
		}
		matchHost := func(m string) bool {
			mc := casefold(strings.TrimSpace(m))
			if mc == "" {
				return false
			}
			for _, al := range append([]string{key, spec.Display, spec.SSH, spec.ProcessProbeSSH}, spec.Aliases...) {
				if al != "" && casefold(strings.TrimSpace(al)) == mc {
					return true
				}
			}
			return false
		}
		for _, a := range snap.state.Agents {
			if matchHost(a.Machine) {
				row.Agents = append(row.Agents, a)
				if agentWorking(&a) && !agentStale(&a, cfg) {
					task := a.Name
					if a.PR != "" {
						task += " (" + a.PR + ")"
					}
					parts = append(parts, task)
				}
			}
		}
		if probe != nil {
			for _, l := range probe.Leases {
				if l.State == "held" || l.State == "running" {
					row.BusyCores += l.Cores
				}
				if l.State == "held" || l.State == "running" || l.Detached {
					parts = append(parts, l.Label)
				}
			}
		}
		switch {
		case probe != nil && !probe.Reachable:
			row.Status = "offline"
		case busy[key] || row.BusyCores > 0:
			row.Status = "busy"
		case probe != nil && probe.Activity():
			row.Status = "idle"
		default:
			row.Status = "unknown"
		}
		if ep := snap.state.HostIdle[key]; row.Status == "idle" && ep != nil && ep.Since != nil {
			mins := max(0, int(math.Floor((nowUnix-*ep.Since)/60)))
			row.IdleMinutes = mins
			if spec.IdleAlert && idleWarnMin > 0 && mins >= idleWarnMin {
				row.IdleWarn = true
			}
			parts = append(parts, fmt.Sprintf("idle %dm", mins))
		}
		row.Task = strings.Join(parts, "; ")
		if row.Task == "" && probe != nil && probe.Summary != "" {
			row.Task = probe.Summary
		}
		return row
	}

	seen := map[string]bool{}
	var out []tuiHostRow
	for _, spec := range specs {
		seen[spec.Key] = true
		out = append(out, buildRow(spec))
	}
	// Include any host probed in state.Hosts not present in config.
	extraKeys := make([]string, 0)
	for k := range snap.state.Hosts {
		if !seen[k] {
			extraKeys = append(extraKeys, k)
		}
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		out = append(out, buildRow(config.DefaultHost(k)))
	}
	// If no hosts configured or probed, fall back to state.Machines cards.
	if len(out) == 0 && len(snap.state.Machines) > 0 {
		for _, mc := range snap.state.Machines {
			out = append(out, tuiHostRow{
				Key:         mc.Name,
				Display:     mc.Name,
				Platform:    mc.OS,
				Status:      cmp.Or(mc.Status, "unknown"),
				Task:        mc.Task,
				IdleMinutes: -1,
			})
		}
	}
	return out
}

func hasPrefixASCIIFold(s, upperPrefix string) bool {
	if len(s) < len(upperPrefix) {
		return false
	}
	for i := 0; i < len(upperPrefix); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c != upperPrefix[i] {
			return false
		}
	}
	return true
}

func tuiClassifyEvent(msg string) (badge, severity string) {
	switch {
	case hasPrefixASCIIFold(msg, "MAIN RED"):
		return "MAIN RED", "critical"
	case hasPrefixASCIIFold(msg, "DROPPED"):
		return "DROPPED", "critical"
	case hasPrefixASCIIFold(msg, "OWNER-RESUME"):
		return "OWNER-RESUME", "warn"
	case hasPrefixASCIIFold(msg, "SUPERVISOR-IDLE"):
		return "SUP-IDLE", "warn"
	case hasPrefixASCIIFold(msg, "REVIEW ESCALATION"):
		return "REVIEW ESC", "warn"
	case hasPrefixASCIIFold(msg, "IDLE:"):
		return "IDLE", "warn"
	case hasPrefixASCIIFold(msg, "AGENT QUESTION"):
		return "AGENT-Q", "info"
	case hasPrefixASCIIFold(msg, "ANSWER"):
		return "ANSWER", "ok"
	default:
		return "EVENT", "info"
	}
}

func tuiExtractURL(s string) string {
	idx := strings.Index(s, "https://")
	if idx < 0 {
		idx = strings.Index(s, "http://")
	}
	if idx < 0 {
		return ""
	}
	rest := s[idx:]
	if sp := strings.IndexAny(rest, " \t\r\n)]}>\"'"); sp >= 0 {
		rest = rest[:sp]
	}
	return rest
}

func tuiBuildEvents(snap *tuiSnapshot) {
	j := snap.journal
	if j == nil {
		j = &Journal{}
	}
	supCursor := 0
	if c, ok := j.Consumers[eventsDefaultConsumer]; ok {
		supCursor = c.Cursor
	}
	snap.unseenEvents = max(0, len(j.Events)-supCursor)
	for _, e := range j.Events {
		if strings.HasPrefix(e.ID, "owner-resume:") {
			snap.ownerResumeCount++
		}
	}
	if j.Supervisor != nil {
		snap.supHeartbeat = j.Supervisor.LastHeartbeat
		if act := j.Supervisor.ActivitySince(); act != "" {
			if t, _, ok := ParseISO(act); ok {
				mins := max(0, int(math.Floor(snap.now.Sub(t).Minutes())))
				snap.supHeartbeatAgeMin = mins
				if snap.supIdleThresholdMin > 0 && mins >= snap.supIdleThresholdMin {
					snap.supHeartbeatStale = true
				}
			}
		}
	}

	qCap := len(snap.questions) + len(snap.agentQuestions)
	openAsks := make([]tuiEventRow, 0, qCap)
	answeredAsks := make([]tuiEventRow, 0, qCap)

	for _, q := range snap.questions {
		r := tuiEventRow{
			Kind:       "owner_ask",
			ID:         "Q" + q.ID.String(),
			QuestionID: q.ID.String(),
			At:         q.Asked,
			PR:         q.PR,
			Title:      q.Question,
			Default:    q.Default,
			Blocks:     q.Blocks,
			Answer:     q.Answer,
			AnsweredAt: q.AnsweredAt,
			Badge:      "OWNER-ASK",
			Severity:   "warn",
		}
		if q.Answer == "" {
			snap.openOwnerAsks++
			r.Unseen = true
			openAsks = append(openAsks, r)
		} else {
			r.Badge = "ANSWERED"
			r.Severity = "ok"
			answeredAsks = append(answeredAsks, r)
		}
	}
	for _, q := range snap.agentQuestions {
		r := tuiEventRow{
			Kind:       "agent_ask",
			ID:         q.ID.String(),
			QuestionID: q.ID.String(),
			At:         q.Asked,
			PR:         q.PR,
			Agent:      q.Agent,
			Title:      q.Question,
			Default:    q.Default,
			Blocks:     q.Blocks,
			Answer:     q.Answer,
			AnsweredAt: q.AnsweredAt,
			Badge:      "AGENT-Q",
			Severity:   "info",
		}
		if q.Answer == "" {
			snap.openAgentAsks++
			r.Unseen = true
			openAsks = append(openAsks, r)
		} else {
			r.Badge = "AGENT-ANS"
			r.Severity = "dim"
			answeredAsks = append(answeredAsks, r)
		}
	}

	all := make([]tuiEventRow, 0, len(openAsks)+len(j.Events)+len(snap.state.Log)+len(answeredAsks))
	all = append(all, openAsks...)

	// Journal events newest-first.
	for idx := len(j.Events) - 1; idx >= 0; idx-- {
		e := j.Events[idx]
		badge, sev := tuiClassifyEvent(e.Message)
		all = append(all, tuiEventRow{
			Kind:     "event",
			ID:       e.ID,
			At:       e.At,
			Severity: sev,
			Badge:    badge,
			Unseen:   idx >= supCursor,
			Title:    e.Message,
			URL:      tuiExtractURL(e.Message),
		})
	}

	// Coordinator log newest-first.
	for idx := len(snap.state.Log) - 1; idx >= 0; idx-- {
		e := snap.state.Log[idx]
		all = append(all, tuiEventRow{
			Kind:     "log",
			ID:       "log-" + strconv.Itoa(idx+1),
			At:       e.At,
			Severity: "dim",
			Badge:    "LOG",
			Title:    e.Text,
		})
	}

	all = append(all, answeredAsks...)
	snap.events = all
}

// tuiBuildTriageFallbackIssues synthesizes PR-linked issue rows from local
// triage.jsonl when offline or before GitHub issues load.
func tuiBuildTriageFallbackIssues(snap *tuiSnapshot) []tuiIssueRow {
	byIssue := map[int]*tuiIssueRow{}
	for _, pr := range snap.prs {
		for _, num := range pr.Issues {
			if num <= 0 {
				continue
			}
			row, ok := byIssue[num]
			if !ok {
				url := ""
				if snap.webURL != "" {
					url = fmt.Sprintf("%s/issues/%d", snap.webURL, num)
				}
				row = &tuiIssueRow{
					Number:      num,
					Title:       fmt.Sprintf("Linked to PR #%d: %s", pr.Number, pr.Title),
					State:       "OPEN",
					URL:         url,
					Eligibility: "IN-PR",
					EligDetail:  fmt.Sprintf("#%d (%s)", pr.Number, pr.Stage),
					FromTriage:  true,
				}
				byIssue[num] = row
			}
			if !slices.Contains(row.LinkedPRs, pr.Number) {
				row.LinkedPRs = append(row.LinkedPRs, pr.Number)
			}
		}
	}
	nums := make([]int, 0, len(byIssue))
	for n := range byIssue {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	out := make([]tuiIssueRow, 0, len(nums))
	for _, n := range nums {
		out = append(out, *byIssue[n])
	}
	return out
}

// ---------------------------------------------------------------- async GitHub issue loader

type tuiGHIssue struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	State     string `json:"state"`
	UpdatedAt string `json:"updatedAt"`
	Labels    []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Author *struct {
		Login string `json:"login"`
	} `json:"author"`
	Assignees []struct {
		Login string `json:"login"`
	} `json:"assignees"`
}

type tuiIssueFetchResult struct {
	seq    int
	proj   string
	issues []tuiIssueRow
	viewer string
	err    string
}

func tuiRunCmdWithRunner(ctx context.Context, runner Runner, environ []string, argv []string, timeout time.Duration) (*Proc, error) {
	if runner == nil {
		runner = ExecRunner{}
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var stdout, stderr bytes.Buffer
	code, err := RunCmd(ctx, runner, &Cmd{
		Args:   argv,
		Env:    environ,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		return nil, err
	}
	return &Proc{Args: argv, Code: code, Stdout: stdout.String(), Stderr: stderr.String()}, nil
}

// tuiFetchGitHubIssues runs `gh issue list` against proj.Repo using explicit
// runner/environ/proj (never reading package globals P or app) and evaluates
// each issue using the exact eligibility rules from events.go.
func tuiFetchGitHubIssues(
	ctx context.Context,
	runner Runner,
	environ []string,
	proj *Project,
	triage map[int]*TriageRow,
	agents []state.Agent,
	cachedViewer string,
) ([]tuiIssueRow, string, error) {
	if proj == nil || proj.Repo == "" {
		return nil, cachedViewer, errors.New("no repository configured")
	}
	argv := []string{
		"gh", "issue", "list",
		"--repo", proj.Repo,
		"--state", "open",
		"--limit", "200",
		"--json", "number,title,state,labels,author,assignees,updatedAt",
	}
	if proj.Cfg != nil && proj.Cfg.Events.QueueSearch != "" {
		argv = append(argv, "--search", proj.Cfg.Events.QueueSearch)
	}
	proc, err := tuiRunCmdWithRunner(ctx, runner, environ, argv, 25*time.Second)
	if err != nil {
		return nil, cachedViewer, err
	}
	if proc.Code != 0 {
		msg := strings.TrimSpace(proc.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("gh issue list exited %d", proc.Code)
		}
		return nil, cachedViewer, errors.New(msg)
	}
	var rawIssues []tuiGHIssue
	if err := json.Unmarshal([]byte(proc.Stdout), &rawIssues); err != nil {
		return nil, cachedViewer, fmt.Errorf("parse gh issues: %w", err)
	}

	// Build cross-reference maps from triage & active agents.
	linkedPRsByIssue := map[int][]int{}
	for _, tr := range triage {
		for _, num := range tr.Issues {
			linkedPRsByIssue[num] = append(linkedPRsByIssue[num], tr.N)
		}
	}
	for k := range linkedPRsByIssue {
		sort.Ints(linkedPRsByIssue[k])
	}

	activeAgentByIssue := map[int]string{}
	for _, a := range agents {
		if a.Status != "working" && a.Status != "waiting" {
			continue
		}
		for _, txt := range []string{a.PR, a.Task} {
			for _, num := range tuiExtractIssueNums(txt) {
				if _, ok := activeAgentByIssue[num]; !ok {
					activeAgentByIssue[num] = a.Name
				}
			}
		}
	}

	machinePrefix := ""
	creatorOnly := ""
	handsOff := ""
	priorityLab := ""
	landAsapLab := ""
	if proj.Cfg != nil {
		machinePrefix = casefold(proj.Cfg.Labels.MachinePrefix)
		creatorOnly = casefold(proj.Cfg.Labels.CreatorOnly)
		handsOff = casefold(proj.Cfg.Labels.HandsOff)
		priorityLab = casefold(proj.Cfg.Labels.Priority)
		landAsapLab = casefold(proj.Cfg.Labels.LandAsap)
	}

	viewer := cachedViewer
	viewerChecked := cachedViewer != ""
	lookupViewer := func() string {
		if viewerChecked {
			return viewer
		}
		viewerChecked = true
		p, err := tuiRunCmdWithRunner(ctx, runner, environ, []string{"gh", "api", "user", "--jq", ".login"}, 10*time.Second)
		if err != nil || p.Code != 0 {
			return ""
		}
		login := strings.TrimSpace(p.Stdout)
		if login == "" || login == "null" || strings.IndexFunc(login, unicode.IsSpace) >= 0 {
			return ""
		}
		viewer = casefold(login)
		return viewer
	}

	out := make([]tuiIssueRow, 0, len(rawIssues))
	for _, is := range rawIssues {
		if is.State != "" && !strings.EqualFold(is.State, "OPEN") {
			continue
		}
		row := tuiIssueRow{
			Number:      is.Number,
			Title:       is.Title,
			State:       cmp.Or(is.State, "OPEN"),
			UpdatedAt:   is.UpdatedAt,
			LinkedPRs:   slices.Clone(linkedPRsByIssue[is.Number]),
			ActiveAgent: activeAgentByIssue[is.Number],
		}
		if proj.Web != "" {
			row.URL = fmt.Sprintf("%s/issues/%d", proj.Web, is.Number)
		}
		if is.Author != nil {
			row.Author = is.Author.Login
		}
		for _, as := range is.Assignees {
			if as.Login != "" {
				row.Assignees = append(row.Assignees, as.Login)
			}
		}
		labelsFold := map[string]bool{}
		var parkedReason, assignedHost string
		isPriority := false
		for _, lab := range is.Labels {
			row.Labels = append(row.Labels, lab.Name)
			lf := casefold(lab.Name)
			labelsFold[lf] = true
			if eventsParkedLabels[lf] || (handsOff != "" && lf == handsOff) {
				if parkedReason == "" {
					parkedReason = lab.Name
				}
			}
			if machinePrefix != "" && strings.HasPrefix(lf, machinePrefix) && assignedHost == "" {
				assignedHost = lab.Name[len(machinePrefix):]
			}
			if (priorityLab != "" && lf == priorityLab) || (landAsapLab != "" && lf == landAsapLab) {
				isPriority = true
			}
		}
		row.AssignedHost = assignedHost

		// Evaluate eligibility using exact events.go semantics.
		setBasicEligibility := func() {
			switch {
			case len(row.LinkedPRs) > 0:
				row.Eligibility = "IN-PR"
				row.EligDetail = fmt.Sprintf("#%d", row.LinkedPRs[0])
			case row.ActiveAgent != "":
				row.Eligibility = "ACTIVE"
				row.EligDetail = row.ActiveAgent
			case isPriority:
				row.Eligibility = "PRIORITY"
				row.EligDetail = "priority"
			default:
				row.Eligibility = "ELIGIBLE"
			}
		}
		switch {
		case parkedReason != "":
			row.Eligibility = "PARKED"
			row.EligDetail = parkedReason
		case assignedHost != "":
			row.Eligibility = "ASSIGNED"
			row.EligDetail = assignedHost
		case creatorOnly != "" && labelsFold[creatorOnly]:
			v := lookupViewer()
			if v == "" || row.Author == "" || casefold(row.Author) != v {
				row.Eligibility = "CREATOR-ONLY"
				if v == "" {
					row.EligDetail = "viewer unknown"
				} else {
					row.EligDetail = "author:" + row.Author
				}
			} else {
				setBasicEligibility()
				if row.Eligibility == "ELIGIBLE" {
					row.EligDetail = "creator-ok"
				}
			}
		default:
			setBasicEligibility()
		}
		tuiSanitizeIssue(&row)
		out = append(out, row)
	}
	return out, viewer, nil
}

func tuiExtractIssueNums(s string) []int {
	var nums []int
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
			j := i + 1
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			if n, err := strconv.Atoi(s[i+1 : j]); err == nil && n > 0 {
				nums = append(nums, n)
			}
			i = j - 1
		}
	}
	return nums
}

// ---------------------------------------------------------------- model

type tuiSnapIdentity struct {
	rev              uint64
	seq              uint64
	state            *state.State
	prsLen           int
	prsFirst         *tuiPRRow
	hostsLen         int
	hostsFirst       *tuiHostRow
	eventsLen        int
	eventsFirst      *tuiEventRow
	issuesLen        int
	issuesFirst      *tuiIssueRow
	issuesSource     string
	issuesErr        string
	issuesLoaded     bool
	questionsLen     int
	questionsFirst   *state.Question
	aQuestionsLen    int
	aQuestionsFirst  *state.Question
	loadedLocal      bool
	projectName      string
	repo             string
	dashURL          string
	loadErr          string
	formatBanner     string
	holdActive       bool
	yieldActive      bool
	efficiencyErr    string
	effReportsLen    int
	hasLifecycleFlow bool
	trainLen         int
	remoteProbesLen  int
	remoteProbeAt    int64
}

type tuiFilteredEventsCache struct {
	valid     bool
	rev       uint64
	seq       uint64
	priv      int
	first     *tuiEventRow
	srcLen    int
	filterIdx int
	rows      []tuiEventRow
}

type tuiFilteredPRsCache struct {
	valid     bool
	rev       uint64
	seq       uint64
	priv      int
	first     *tuiPRRow
	srcLen    int
	filterIdx int
	sortIdx   int
	rows      []tuiPRRow
}

type tuiFilteredIssuesCache struct {
	valid     bool
	rev       uint64
	seq       uint64
	priv      int
	first     *tuiIssueRow
	srcLen    int
	filterIdx int
	rows      []tuiIssueRow
}

type tuiModel struct {
	tab                 tuiTab
	projects            []string
	projIdx             int
	proj                *Project
	noConfig            bool
	snap                tuiSnapshot
	snapSeq             uint64
	lastDataFP          tuiDatasetFingerprint
	hasDataFP           bool
	lastPRLogFP         tuiPRLogFingerprint
	hasPRLogFP          bool
	fileCache           *tuiLocalFileCache
	redactedKey         tuiSnapIdentity
	redactedPriv        int
	redactedSnap        tuiSnapshot
	redactor            *tuiPrivacyRedactor
	hasRedacted         bool
	evFilterCache       [2]tuiFilteredEventsCache
	evFilterNext        int
	prFilterCache       [2]tuiFilteredPRsCache
	prFilterNext        int
	isFilterCache       [2]tuiFilteredIssuesCache
	isFilterNext        int
	prFilterIdx         int
	prSortIdx           int
	issueFilterIdx      int
	eventFilterIdx      int
	cursor              [tuiTabCount]int
	scroll              [tuiTabCount]int
	detailOpen          [tuiTabCount]bool
	showHelp            bool
	helpScroll          int
	prViewOpen          bool
	prViewNum           int
	prViewLogs          []tuiLogFile
	prViewLogErr        string
	prViewLogIdx        int
	prViewLogPath       string
	prViewTail          *tuiLogTail
	prViewFollow        bool
	prViewScroll        int
	prViewLifecycleNum  int
	prViewLifecycleData string
	prViewLifecycleStat tuiFileStat
	prViewLifecycle     *lcSeries
	answer              tuiAnswerModal
	offline             bool
	liveGH              bool
	privacy             int
	mouseEnabled        bool
	noColor             bool
	interval            time.Duration
	devBar              string
	devBarLoc           *time.Location
	notice              string
	dashStatus          string // "", "checking", "online", "offline", "configured"
	dashProbedAddr      string
	openURL             func(string) error
	openURLDone         func(error)
	dashProbe           func(context.Context, string) bool
	refreshingGH        bool
	viewerCache         string
	layout              tuiLayout
	quit                bool
	reportsMode         int
	reportWeekIdx       int
	refreshingReport    bool
	refreshingBudget    bool
	reportsLastMsg      string
	reportsLastErr      string
	graphFocusTrain     bool
	refreshingGraph     bool
	modal               tuiActionModal
	pendingOpExec       *tuiPendingOp
	probingHostKey      string
	remoteProbes        map[string]tuiRemoteAgentProbe
	refreshReportReq    bool
	refreshBudgetReq    bool
	reportsFlowStat     tuiFileStat
	reportsFlowCache    *lcFlow
	reportsFlowErr      string
	reportsFlowLoaded   bool
}

type tuiFlags struct {
	tab      string
	interval time.Duration
	offline  bool
	liveGH   bool
	dump     string
	dumpANSI string
	keys     string
	noColor  bool
	noMouse  bool
	privacy  int
}

func parseTuiTab(s string) tuiTab {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "prs", "pr", "2":
		return tuiTabPRs
	case "issues", "issue", "queue", "3":
		return tuiTabIssues
	case "hosts", "host", "machines", "4":
		return tuiTabHosts
	case "events", "event", "asks", "log", "5":
		return tuiTabEvents
	case "reports", "report", "lifecycle", "budget", "6":
		return tuiTabReports
	case "graph", "train", "dag", "7":
		return tuiTabGraph
	default:
		return tuiTabOverview
	}
}

func newTuiModel(proj *Project, noConfig bool, projects []string, fl tuiFlags) *tuiModel {
	priv := fl.privacy
	if priv < 0 {
		priv = 0
	} else if priv > 2 {
		priv = 2
	}
	projIdx := 0
	if proj != nil {
		for i, name := range projects {
			if name == proj.Name {
				projIdx = i
				break
			}
		}
	}
	return &tuiModel{
		tab:          parseTuiTab(fl.tab),
		projects:     projects,
		projIdx:      projIdx,
		proj:         proj,
		noConfig:     noConfig,
		offline:      fl.offline,
		liveGH:       fl.liveGH,
		privacy:      priv,
		mouseEnabled: !fl.noMouse,
		noColor:      fl.noColor,
		interval:     fl.interval,
		devBar:       devBuildBarSpec(),
		prViewFollow: true,
		dashProbe:    tuiDashProbeFn,
	}
}

func (m *tuiModel) prFilter() string { return tuiPRFilters[m.prFilterIdx%len(tuiPRFilters)] }
func (m *tuiModel) prSort() string   { return tuiPRSorts[m.prSortIdx%len(tuiPRSorts)] }
func (m *tuiModel) issueFilter() string {
	return tuiIssueFilters[m.issueFilterIdx%len(tuiIssueFilters)]
}
func (m *tuiModel) eventFilter() string {
	return tuiEventFilters[m.eventFilterIdx%len(tuiEventFilters)]
}

func (m *tuiModel) snapIdentity() tuiSnapIdentity {
	id := tuiSnapIdentity{
		rev:              m.snap.rev,
		seq:              m.snapSeq,
		state:            m.snap.state,
		prsLen:           len(m.snap.prs),
		hostsLen:         len(m.snap.hosts),
		eventsLen:        len(m.snap.events),
		issuesLen:        len(m.snap.issues),
		issuesSource:     m.snap.issuesSource,
		issuesErr:        m.snap.issuesErr,
		issuesLoaded:     m.snap.issuesLoaded,
		questionsLen:     len(m.snap.questions),
		aQuestionsLen:    len(m.snap.agentQuestions),
		loadedLocal:      m.snap.loadedLocal,
		projectName:      m.snap.projectName,
		repo:             m.snap.repo,
		dashURL:          m.snap.dashURL,
		loadErr:          m.snap.loadErr,
		formatBanner:     m.snap.formatBanner,
		holdActive:       m.snap.holdActive,
		yieldActive:      m.snap.yieldActive,
		efficiencyErr:    m.snap.efficiencyErr,
		effReportsLen:    len(m.snap.efficiencyReports),
		hasLifecycleFlow: m.snap.lifecycleFlow != nil,
		trainLen:         len(m.snap.train),
		remoteProbesLen:  len(m.snap.remoteProbes),
	}
	for _, rp := range m.snap.remoteProbes {
		if ts := rp.At.UnixNano(); ts > id.remoteProbeAt {
			id.remoteProbeAt = ts
		}
	}
	if len(m.snap.prs) > 0 {
		id.prsFirst = &m.snap.prs[0]
	}
	if len(m.snap.hosts) > 0 {
		id.hostsFirst = &m.snap.hosts[0]
	}
	if len(m.snap.events) > 0 {
		id.eventsFirst = &m.snap.events[0]
	}
	if len(m.snap.issues) > 0 {
		id.issuesFirst = &m.snap.issues[0]
	}
	if len(m.snap.questions) > 0 {
		id.questionsFirst = &m.snap.questions[0]
	}
	if len(m.snap.agentQuestions) > 0 {
		id.aQuestionsFirst = &m.snap.agentQuestions[0]
	}
	return id
}

func (m *tuiModel) ensureFileCache() *tuiLocalFileCache {
	if m.fileCache == nil {
		m.fileCache = &tuiLocalFileCache{}
	}
	return m.fileCache
}

func (m *tuiModel) loadLocalInitial(now time.Time) {
	m.lastDataFP = tuiStatDataset(m.proj)
	m.hasDataFP = true
	m.snap = tuiLoadLocalSnapshotWithCache(m.proj, m.noConfig, now, m.ensureFileCache())
	m.snapSeq++
}

func tuiUpdateIdleTask(task string, mins int) string {
	idx := strings.LastIndex(task, "idle ")
	if idx < 0 {
		return task
	}
	if idx > 0 && (idx < 2 || task[idx-2:idx] != "; ") {
		return task
	}
	rest := task[idx+len("idle "):]
	if len(rest) < 2 || rest[len(rest)-1] != 'm' {
		return task
	}
	for i := 0; i < len(rest)-1; i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return task
		}
	}
	return task[:idx] + "idle " + strconv.Itoa(mins) + "m"
}

func (m *tuiModel) syncRedactedTimeOnlyFields() {
	if !m.hasRedacted {
		return
	}
	m.redactedSnap.now = m.snap.now
	m.redactedSnap.yieldActive = m.snap.yieldActive
	m.redactedSnap.supHeartbeatAgeMin = m.snap.supHeartbeatAgeMin
	m.redactedSnap.supHeartbeatStale = m.snap.supHeartbeatStale
	m.redactedSnap.azure = m.snap.azure
	m.redactedSnap.azureValidUntil = m.snap.azureValidUntil
	m.redactedSnap.azureEvalDay = m.snap.azureEvalDay
	if len(m.redactedSnap.hosts) == len(m.snap.hosts) {
		for i := range m.snap.hosts {
			rh := &m.redactedSnap.hosts[i]
			sh := m.snap.hosts[i]
			rh.IdleMinutes = sh.IdleMinutes
			rh.IdleWarn = sh.IdleWarn
			if sh.Status == "idle" && sh.IdleMinutes >= 0 {
				rh.Task = tuiUpdateIdleTask(rh.Task, sh.IdleMinutes)
			}
		}
	}
}

func (m *tuiModel) refreshTimeOnlyFields(now time.Time) {
	m.snap.now = now
	if m.hasDataFP && m.lastDataFP.lockYield.exists && m.proj != nil && m.proj.Data != "" {
		if fi, err := os.Stat(filepath.Join(m.proj.Data, "locks", "yield")); err == nil {
			m.snap.yieldActive = !yieldRunnersStale(fi)
		} else {
			m.snap.yieldActive = false
		}
	}
	if m.snap.journal != nil && m.snap.journal.Supervisor != nil {
		if act := m.snap.journal.Supervisor.ActivitySince(); act != "" {
			if t, _, ok := ParseISO(act); ok {
				mins := max(0, int(math.Floor(now.Sub(t).Minutes())))
				m.snap.supHeartbeatAgeMin = mins
				m.snap.supHeartbeatStale = m.snap.supIdleThresholdMin > 0 && mins >= m.snap.supIdleThresholdMin
			}
		}
	}
	if m.snap.state != nil && len(m.snap.state.HostIdle) > 0 {
		nowUnix := float64(now.Unix())
		idleWarnMin := 0
		if m.snap.idleThresholdMin > 0 {
			idleWarnMin = max(1, (m.snap.idleThresholdMin*3)/4)
		}
		for i := range m.snap.hosts {
			h := &m.snap.hosts[i]
			if ep := m.snap.state.HostIdle[h.Key]; h.Status == "idle" && ep != nil && ep.Since != nil {
				mins := max(0, int(math.Floor((nowUnix-*ep.Since)/60)))
				h.IdleMinutes = mins
				h.IdleWarn = h.IdleAlert && idleWarnMin > 0 && mins >= idleWarnMin
				h.Task = tuiUpdateIdleTask(h.Task, mins)
			}
		}
	}
	if m.proj != nil && m.proj.Cfg != nil && m.proj.Cfg.AzureBudget.Subscription != "" {
		nowUTC := now.UTC()
		day := nowUTC.Unix() / 86400
		if m.snap.azureEvalDay == 0 || day != m.snap.azureEvalDay ||
			(!m.snap.azureValidUntil.IsZero() && nowUTC.After(m.snap.azureValidUntil)) {
			fc := m.ensureFileCache()
			azPath := azureBudgetPath(m.proj)
			azStat := tuiStatFile(azPath)
			if !fc.azureHasCached || azStat != fc.azureStat {
				var az azureBudgetCache
				err := state.ReadJSON(azPath, &az)
				var azPtr *azureBudgetCache
				if err == nil {
					azPtr = &az
				}
				fc.azureStat = azStat
				fc.azureCache = azPtr
				fc.azureErr = err
				fc.azureHasCached = true
			}
			m.snap.azure, m.snap.azureValidUntil = azureBudgetStatusFromCache(m.proj, fc.azureCache, fc.azureErr, nowUTC)
			m.snap.azureEvalDay = day
		}
	}
	m.syncRedactedTimeOnlyFields()
}

// reloadOnTick checks file (mtime, size) fingerprints for all coordinator
// datasets and skips disk reads + JSON parsing completely when nothing changed.
// When only a subset of files changed, unchanged files are served from the
// per-file parsed cache. Returns true if a local reload occurred.
func (m *tuiModel) reloadOnTick(now time.Time) bool {
	fp := tuiStatDataset(m.proj)
	refreshPRLogs := func() {
		if !m.prViewOpen {
			return
		}
		pr, ok := m.findPR(m.prViewNum)
		var prNote, trainNote string
		if ok {
			prNote = pr.Note
			if pr.Train != nil {
				trainNote = pr.Train.Note
			}
		}
		logFP := tuiStatPRLog(m.snap.dataDir, m.prViewNum, m.prViewLogPath, prNote, trainNote)
		if !m.hasPRLogFP || !logFP.equal(m.lastPRLogFP) {
			if ok {
				m.reloadPRViewLogs(pr)
			}
		}
	}
	if m.hasDataFP && fp == m.lastDataFP {
		m.refreshTimeOnlyFields(now)
		refreshPRLogs()
		return false
	}
	prevIssues := m.snap.issues
	prevSource := m.snap.issuesSource
	prevErr := m.snap.issuesErr
	prevLoaded := m.snap.issuesLoaded
	prevViewer := m.snap.issuesViewer
	m.snap = tuiLoadLocalSnapshotWithCache(m.proj, m.noConfig, now, m.ensureFileCache())
	if len(m.remoteProbes) > 0 {
		m.snap.remoteProbes = maps.Clone(m.remoteProbes)
	}
	m.lastDataFP = fp
	m.hasDataFP = true
	m.snapSeq++
	if prevLoaded || prevSource == "loading" || prevSource == "github" || prevSource == "error" {
		m.snap.issues = prevIssues
		m.snap.issuesSource = prevSource
		m.snap.issuesErr = prevErr
		m.snap.issuesLoaded = prevLoaded
		m.snap.issuesViewer = prevViewer
	}
	refreshPRLogs()
	return true
}

func (m *tuiModel) forceReloadLocal(now time.Time, preserveGH bool) {
	prevIssues := m.snap.issues
	prevSource := m.snap.issuesSource
	prevErr := m.snap.issuesErr
	prevLoaded := m.snap.issuesLoaded
	prevViewer := m.snap.issuesViewer
	m.hasDataFP = false
	m.hasPRLogFP = false
	m.reportsFlowLoaded = false
	m.reportsFlowStat = tuiFileStat{}
	m.fileCache = &tuiLocalFileCache{}
	m.lastDataFP = tuiStatDataset(m.proj)
	m.hasDataFP = true
	m.snap = tuiLoadLocalSnapshotWithCache(m.proj, m.noConfig, now, m.fileCache)
	if len(m.remoteProbes) > 0 {
		m.snap.remoteProbes = maps.Clone(m.remoteProbes)
	}
	m.snapSeq++
	if prevLoaded || (preserveGH && (prevSource == "loading" || prevSource == "github" || prevSource == "error")) {
		m.snap.issues = prevIssues
		m.snap.issuesSource = prevSource
		m.snap.issuesErr = prevErr
		m.snap.issuesLoaded = prevLoaded
		m.snap.issuesViewer = prevViewer
	}
}

func (m *tuiModel) filteredPRs() []tuiPRRow {
	if len(m.snap.prs) == 0 {
		return nil
	}
	first := &m.snap.prs[0]
	srcLen := len(m.snap.prs)
	fIdx := m.prFilterIdx % len(tuiPRFilters)
	sIdx := m.prSortIdx % len(tuiPRSorts)
	for i := range m.prFilterCache {
		c := &m.prFilterCache[i]
		if c.valid && c.rev == m.snap.rev && c.seq == m.snapSeq && c.priv == m.privacy && c.first == first && c.srcLen == srcLen && c.filterIdx == fIdx && c.sortIdx == sIdx {
			return c.rows
		}
	}
	f := tuiPRFilters[fIdx]
	out := make([]tuiPRRow, 0, srcLen)
	for _, p := range m.snap.prs {
		switch f {
		case "active":
			if p.Bucket == "done" {
				continue
			}
		case "all":
		case "queue":
			if p.Bucket != "queue" {
				continue
			}
		case "ready":
			if p.Bucket != "ready" {
				continue
			}
		case "conflict":
			if p.Bucket != "conflict" && len(p.Conflicts) == 0 {
				continue
			}
		case "draft":
			if p.Bucket != "draft" && !p.Draft {
				continue
			}
		case "failing":
			if len(p.Failing) == 0 && p.Rollup != "FAILURE" && p.Rollup != "ERROR" {
				continue
			}
		}
		out = append(out, p)
	}
	switch tuiPRSorts[sIdx] {
	case "number":
		sort.SliceStable(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	case "ci":
		sort.SliceStable(out, func(i, j int) bool {
			fi, fj := len(out[i].Failing), len(out[j].Failing)
			if fi != fj {
				return fi > fj
			}
			return out[i].Number < out[j].Number
		})
	case "rounds":
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].ReviewRounds != out[j].ReviewRounds {
				return out[i].ReviewRounds > out[j].ReviewRounds
			}
			return out[i].Number < out[j].Number
		})
	default: // bucket
		sort.SliceStable(out, func(i, j int) bool {
			bi, bj := tuiPRBucketOrder(out[i].Bucket), tuiPRBucketOrder(out[j].Bucket)
			if bi != bj {
				return bi < bj
			}
			if out[i].Priority != out[j].Priority {
				return out[i].Priority
			}
			return out[i].Number < out[j].Number
		})
	}
	slot := m.prFilterNext & 1
	m.prFilterNext++
	m.prFilterCache[slot] = tuiFilteredPRsCache{
		valid:     true,
		rev:       m.snap.rev,
		seq:       m.snapSeq,
		priv:      m.privacy,
		first:     first,
		srcLen:    srcLen,
		filterIdx: fIdx,
		sortIdx:   sIdx,
		rows:      out,
	}
	return out
}

func (m *tuiModel) filteredIssues() []tuiIssueRow {
	if len(m.snap.issues) == 0 {
		return nil
	}
	fIdx := m.issueFilterIdx % len(tuiIssueFilters)
	f := tuiIssueFilters[fIdx]
	if f == "all" {
		return m.snap.issues
	}
	first := &m.snap.issues[0]
	srcLen := len(m.snap.issues)
	for i := range m.isFilterCache {
		c := &m.isFilterCache[i]
		if c.valid && c.rev == m.snap.rev && c.seq == m.snapSeq && c.priv == m.privacy && c.first == first && c.srcLen == srcLen && c.filterIdx == fIdx {
			return c.rows
		}
	}
	var out []tuiIssueRow
	for _, is := range m.snap.issues {
		switch f {
		case "eligible":
			if is.Eligibility != "ELIGIBLE" && is.Eligibility != "PRIORITY" {
				continue
			}
		case "priority":
			if is.Eligibility != "PRIORITY" {
				continue
			}
		case "assigned":
			if is.Eligibility != "ASSIGNED" && is.Eligibility != "ACTIVE" {
				continue
			}
		case "parked":
			if is.Eligibility != "PARKED" && is.Eligibility != "CREATOR-ONLY" {
				continue
			}
		case "linked-pr":
			if len(is.LinkedPRs) == 0 {
				continue
			}
		}
		out = append(out, is)
	}
	slot := m.isFilterNext & 1
	m.isFilterNext++
	m.isFilterCache[slot] = tuiFilteredIssuesCache{
		valid:     true,
		rev:       m.snap.rev,
		seq:       m.snapSeq,
		priv:      m.privacy,
		first:     first,
		srcLen:    srcLen,
		filterIdx: fIdx,
		rows:      out,
	}
	return out
}

func (m *tuiModel) filteredEvents() []tuiEventRow {
	if len(m.snap.events) == 0 {
		return nil
	}
	fIdx := m.eventFilterIdx % len(tuiEventFilters)
	f := tuiEventFilters[fIdx]
	if f == "all" {
		return m.snap.events
	}
	first := &m.snap.events[0]
	srcLen := len(m.snap.events)
	for i := range m.evFilterCache {
		c := &m.evFilterCache[i]
		if c.valid && c.rev == m.snap.rev && c.seq == m.snapSeq && c.priv == m.privacy && c.first == first && c.srcLen == srcLen && c.filterIdx == fIdx {
			return c.rows
		}
	}
	var out []tuiEventRow
	for _, ev := range m.snap.events {
		switch f {
		case "asks":
			if ev.Kind != "owner_ask" && ev.Kind != "agent_ask" {
				continue
			}
		case "events":
			if ev.Kind != "event" {
				continue
			}
		case "log":
			if ev.Kind != "log" {
				continue
			}
		}
		out = append(out, ev)
	}
	slot := m.evFilterNext & 1
	m.evFilterNext++
	m.evFilterCache[slot] = tuiFilteredEventsCache{
		valid:     true,
		rev:       m.snap.rev,
		seq:       m.snapSeq,
		priv:      m.privacy,
		first:     first,
		srcLen:    srcLen,
		filterIdx: fIdx,
		rows:      out,
	}
	return out
}

func (m *tuiModel) loadPRViewLifecycle(dataDir string, prNum int) *lcSeries {
	if dataDir == "" || prNum <= 0 {
		m.prViewLifecycle = nil
		m.prViewLifecycleNum = 0
		m.prViewLifecycleData = ""
		m.prViewLifecycleStat = tuiFileStat{}
		return nil
	}
	lcStat := tuiStatFile(filepath.Join(dataDir, "lifecycle.json"))
	if !lcStat.exists {
		m.prViewLifecycle = nil
		m.prViewLifecycleNum = prNum
		m.prViewLifecycleData = dataDir
		m.prViewLifecycleStat = tuiFileStat{}
		return nil
	}
	if m.prViewLifecycleNum == prNum &&
		m.prViewLifecycleData == dataDir &&
		m.prViewLifecycleStat == lcStat {
		return m.prViewLifecycle
	}
	m.prViewLifecycle = tuiLoadPRLifecycle(dataDir, prNum)
	m.prViewLifecycleNum = prNum
	m.prViewLifecycleData = dataDir
	m.prViewLifecycleStat = lcStat
	return m.prViewLifecycle
}

func (m *tuiModel) openPRView(pr tuiPRRow) {
	m.prViewOpen = true
	m.prViewNum = pr.Number
	m.prViewLogIdx = 0
	m.prViewLogPath = ""
	m.prViewFollow = true
	m.prViewScroll = 0
	m.hasPRLogFP = false
	m.loadPRViewLifecycle(m.snap.dataDir, pr.Number)
	m.reloadPRViewLogs(pr)
}

func (m *tuiModel) findPR(num int) (tuiPRRow, bool) {
	for _, p := range m.snap.prs {
		if p.Number == num {
			return p, true
		}
	}
	return tuiPRRow{}, false
}

func (m *tuiModel) reloadPRViewLogs(pr tuiPRRow) {
	var notes []string
	var trainNote string
	if pr.Note != "" {
		notes = append(notes, pr.Note)
	}
	if pr.Train != nil && pr.Train.Note != "" {
		trainNote = pr.Train.Note
		notes = append(notes, trainNote)
	}
	dataDir := m.snap.dataDir

	// Fast stat-skip path: when logsDir, any external retry-log paths inside
	// dataDir, PR notes, and active log stat (size, mtime, dev/ino) are all
	// unchanged, skip directory scanning and tail reading.
	if m.hasPRLogFP && m.prViewLogErr == "" && dataDir != "" {
		fp := tuiStatPRLog(dataDir, pr.Number, m.prViewLogPath, pr.Note, trainNote)
		if fp.dirAndRefsEqual(m.lastPRLogFP) {
			if fp.logPath == m.lastPRLogFP.logPath && fp.activeLog == m.lastPRLogFP.activeLog {
				if fp.logPath == "" || (m.prViewTail != nil && m.prViewTail.Err == "") {
					return
				}
			}
			// Directory and external refs unchanged, active log modified/truncated/rotated:
			// re-read tail only when the active log file still exists.
			if fp.logPath != "" && fp.logPath == m.lastPRLogFP.logPath && fp.activeLog.exists && !fp.activeLog.isDir {
				t := tuiReadLogTail(m.prViewLogPath, tuiDefaultLogMaxBytes, tuiDefaultLogMaxLines)
				m.prViewTail = &t
				if m.prViewLogIdx >= 0 && m.prViewLogIdx < len(m.prViewLogs) && m.prViewLogs[m.prViewLogIdx].Path == m.prViewLogPath {
					m.prViewLogs[m.prViewLogIdx].Size = t.TotalBytes
					m.prViewLogs[m.prViewLogIdx].ModTime = t.ModTime
					m.prViewLogs[m.prViewLogIdx].Stat = t.Stat
				}
				if t.Err == "" {
					fp.activeLog = t.Stat
					m.lastPRLogFP = fp
					m.hasPRLogFP = true
				} else {
					m.hasPRLogFP = false
				}
				return
			}
		}
	}

	m.prViewLogs, m.prViewLogErr = tuiDiscoverPRLogsWithErr(dataDir, pr.Number, notes...)
	m.prViewLogErr = tuiSanitizeText(m.prViewLogErr)

	if len(m.prViewLogs) == 0 {
		m.prViewLogIdx = 0
		m.prViewLogPath = ""
		m.prViewTail = nil
		if m.prViewLogErr == "" && dataDir != "" {
			m.lastPRLogFP = tuiStatPRLog(dataDir, pr.Number, "", pr.Note, trainNote)
			m.hasPRLogFP = true
		} else {
			m.hasPRLogFP = false
		}
		return
	}
	// Preserve the selected log file path across mtime-sorted rediscovery so
	// activity in another log never silently switches the displayed file.
	resolved := -1
	if m.prViewLogPath != "" {
		for i, lf := range m.prViewLogs {
			if lf.Path == m.prViewLogPath {
				resolved = i
				break
			}
		}
	}
	if resolved >= 0 {
		m.prViewLogIdx = resolved
	} else {
		if m.prViewLogIdx < 0 || m.prViewLogIdx >= len(m.prViewLogs) {
			m.prViewLogIdx = 0
		}
		m.prViewLogPath = m.prViewLogs[m.prViewLogIdx].Path
	}
	sel := m.prViewLogs[m.prViewLogIdx]
	if m.hasPRLogFP &&
		sel.Path == m.lastPRLogFP.logPath &&
		sel.Stat == m.lastPRLogFP.activeLog &&
		m.prViewTail != nil && m.prViewTail.Err == "" {
		if m.prViewLogErr == "" && dataDir != "" {
			fp := tuiStatPRLog(dataDir, pr.Number, m.prViewLogPath, pr.Note, trainNote)
			fp.activeLog = m.prViewTail.Stat
			m.lastPRLogFP = fp
			m.hasPRLogFP = true
		} else {
			m.hasPRLogFP = false
		}
		return
	}
	t := tuiReadLogTail(sel.Path, tuiDefaultLogMaxBytes, tuiDefaultLogMaxLines)
	m.prViewTail = &t
	if m.prViewLogErr == "" && t.Err == "" && dataDir != "" {
		fp := tuiStatPRLog(dataDir, pr.Number, m.prViewLogPath, pr.Note, trainNote)
		fp.activeLog = t.Stat
		m.lastPRLogFP = fp
		m.hasPRLogFP = true
	} else {
		m.hasPRLogFP = false
	}
}

func (m *tuiModel) cyclePRLog(delta int) {
	if len(m.prViewLogs) <= 1 {
		return
	}
	m.prViewLogIdx = (m.prViewLogIdx + delta + len(m.prViewLogs)) % len(m.prViewLogs)
	m.prViewLogPath = m.prViewLogs[m.prViewLogIdx].Path
	t := tuiReadLogTail(m.prViewLogs[m.prViewLogIdx].Path, tuiDefaultLogMaxBytes, tuiDefaultLogMaxLines)
	m.prViewTail = &t
	m.prViewScroll = 0
	var prNote, trainNote string
	if pr, ok := m.findPR(m.prViewNum); ok {
		prNote = pr.Note
		if pr.Train != nil {
			trainNote = pr.Train.Note
		}
	}
	if t.Err == "" && m.snap.dataDir != "" {
		fp := tuiStatPRLog(m.snap.dataDir, m.prViewNum, m.prViewLogPath, prNote, trainNote)
		fp.activeLog = t.Stat
		m.lastPRLogFP = fp
		m.hasPRLogFP = true
	} else {
		m.hasPRLogFP = false
	}
}

// ---------------------------------------------------------------- key & mouse handling

type tuiKeyAction struct {
	reloadLocal   bool
	refreshGitHub bool
	switchProject bool
	fullRedraw    bool
	noRedraw      bool
}

func (m *tuiModel) clampCursor(tab tuiTab, n int) {
	if n <= 0 {
		m.cursor[tab] = 0
		m.scroll[tab] = 0
		return
	}
	if m.cursor[tab] < 0 {
		m.cursor[tab] = 0
	}
	if m.cursor[tab] >= n {
		m.cursor[tab] = n - 1
	}
}

func (m *tuiModel) clampScroll(tab tuiTab, n, vis int) {
	m.clampCursor(tab, n)
	if vis < 1 {
		vis = 1
	}
	if m.cursor[tab] < m.scroll[tab] {
		m.scroll[tab] = m.cursor[tab]
	}
	if m.cursor[tab] >= m.scroll[tab]+vis {
		m.scroll[tab] = m.cursor[tab] - vis + 1
	}
	maxSc := max(0, n-vis)
	if m.scroll[tab] > maxSc {
		m.scroll[tab] = maxSc
	}
	if m.scroll[tab] < 0 {
		m.scroll[tab] = 0
	}
}

func (m *tuiModel) tabItemCount(tab tuiTab) int {
	if !m.snap.loadedLocal {
		return 0
	}
	switch tab {
	case tuiTabPRs:
		return len(m.filteredPRs())
	case tuiTabIssues:
		return len(m.filteredIssues())
	case tuiTabHosts:
		return len(m.snap.hosts)
	case tuiTabEvents:
		return len(m.filteredEvents())
	case tuiTabGraph:
		return m.graphTabCount()
	default:
		return 0
	}
}

func (m *tuiModel) openDashboard() {
	if m.snap.dashURL == "" {
		m.notice = "no dashboard URL configured"
		return
	}
	var err error
	switch {
	case m.openURL != nil:
		err = m.openURL(m.snap.dashURL)
	case m.openURLDone != nil:
		err = tuiOpenURLAsyncFn(m.snap.dashURL, m.openURLDone)
	default:
		err = tuiOpenURLFn(m.snap.dashURL)
	}
	if err != nil {
		m.notice = "open failed: " + tuiSanitizeText(err.Error())
		return
	}
	m.notice = "opened " + m.snap.dashURL
}

func (m *tuiModel) applyOpenURLResult(err error) bool {
	if err == nil {
		return false
	}
	m.notice = "open failed: " + tuiSanitizeText(err.Error())
	return true
}

func (m *tuiModel) applyDashProbeResult(res tuiDashProbeResult, activeSeq int) bool {
	if res.seq != activeSeq || res.addr == "" || res.addr != m.snap.dashDialAddr {
		return false
	}
	m.dashProbedAddr = res.addr
	if res.online {
		m.dashStatus = "online"
	} else {
		m.dashStatus = "offline"
	}
	return true
}

func (m *tuiModel) handleKey(ev tuiKeyEvent) tuiKeyAction {
	var act tuiKeyAction
	if ev.kind == keyCtrlC {
		m.quit = true
		return act
	}
	if ev.kind == keyCtrlL {
		act.fullRedraw = true
		return act
	}
	if ev.kind == keyMouse {
		return m.handleMouse(ev)
	}
	if m.answer.open {
		return m.handleAnswerKey(ev)
	}
	if m.modal.open {
		return m.handleActionModalKey(ev)
	}
	m.notice = ""

	if ev.kind == keyChar && ev.ch == 'q' {
		m.quit = true
		return act
	}
	if ev.kind == keyChar && ev.ch == '?' {
		m.showHelp = !m.showHelp
		m.helpScroll = 0
		return act
	}
	if ev.kind == keyChar && ev.ch == 'p' {
		m.privacy = (m.privacy + 1) % 3
		m.notice = "privacy: " + tuiPrivacyLabel(m.privacy)
		return act
	}

	// Help overlay navigation.
	if m.showHelp {
		switch ev.kind {
		case keyEsc:
			m.showHelp = false
		case keyDown:
			m.helpScroll++
		case keyUp:
			m.helpScroll = max(0, m.helpScroll-1)
		case keyPgDn:
			m.helpScroll += 10
		case keyPgUp:
			m.helpScroll = max(0, m.helpScroll-10)
		case keyHome:
			m.helpScroll = 0
		case keyChar:
			switch ev.ch {
			case 'j':
				m.helpScroll++
			case 'k':
				m.helpScroll = max(0, m.helpScroll-1)
			case 'g':
				m.helpScroll = 0
			case 'G':
				m.helpScroll = 9999
			}
		}
		return act
	}

	// Full-screen PR detail & log tail view.
	if m.prViewOpen {
		switch ev.kind {
		case keyEsc:
			m.prViewOpen = false
		case keyTab:
			m.cyclePRLog(1)
		case keyBacktab:
			m.cyclePRLog(-1)
		case keyDown:
			m.prViewFollow = false
			m.prViewScroll++
		case keyUp:
			m.prViewFollow = false
			m.prViewScroll = max(0, m.prViewScroll-1)
		case keyPgDn:
			m.prViewFollow = false
			m.prViewScroll += 12
		case keyPgUp:
			m.prViewFollow = false
			m.prViewScroll = max(0, m.prViewScroll-12)
		case keyHome:
			m.prViewFollow = false
			m.prViewScroll = 0
		case keyEnd:
			m.prViewFollow = true
			m.prViewScroll = 999999
		case keyChar:
			switch ev.ch {
			case 'j':
				m.prViewFollow = false
				m.prViewScroll++
			case 'k':
				m.prViewFollow = false
				m.prViewScroll = max(0, m.prViewScroll-1)
			case 'g':
				m.prViewFollow = false
				m.prViewScroll = 0
			case 'G':
				m.prViewFollow = true
				m.prViewScroll = 999999
			case '[':
				m.cyclePRLog(-1)
			case ']':
				m.cyclePRLog(1)
			case 'f':
				m.prViewFollow = !m.prViewFollow
				if m.prViewFollow {
					m.notice = "log follow: on"
				} else {
					m.notice = "log follow: paused"
				}
			case 'r':
				act.reloadLocal = true
				m.hasPRLogFP = false
				m.prViewLifecycleStat = tuiFileStat{}
				if pr, ok := m.findPR(m.prViewNum); ok {
					m.loadPRViewLifecycle(m.snap.dataDir, pr.Number)
					m.reloadPRViewLogs(pr)
				}
				m.notice = "reloaded"
			}
		}
		return act
	}

	// Main tab view navigation.
	switch ev.kind {
	case keyEsc:
		if m.detailOpen[m.tab] {
			m.detailOpen[m.tab] = false
		}
	case keyTab, keyRight:
		m.tab = (m.tab + 1) % tuiTabCount
	case keyBacktab, keyLeft:
		m.tab = (m.tab + tuiTabCount - 1) % tuiTabCount
	case keyDown:
		m.moveDown(1)
	case keyUp:
		m.moveUp(1)
	case keyPgDn:
		m.moveDown(10)
	case keyPgUp:
		m.moveUp(10)
	case keyHome:
		m.cursor[m.tab] = 0
		m.scroll[m.tab] = 0
	case keyEnd:
		if m.tab == tuiTabOverview {
			m.scroll[m.tab] = 9999
		} else if n := m.tabItemCount(m.tab); n > 0 {
			m.cursor[m.tab] = n - 1
		}
	case keyEnter:
		if m.tabItemCount(m.tab) <= 0 {
			break
		}
		if m.tab == tuiTabPRs {
			prs := m.filteredPRs()
			if len(prs) > 0 {
				idx := min(m.cursor[tuiTabPRs], len(prs)-1)
				m.openPRView(prs[idx])
			}
		} else if m.tab == tuiTabEvents {
			if evRow, ok := m.selectedOpenAsk(); ok {
				m.openAskByTarget(tuiAskTarget{isAgent: evRow.Kind == "agent_ask", questionID: evRow.QuestionID})
			} else {
				m.detailOpen[tuiTabEvents] = !m.detailOpen[tuiTabEvents]
			}
		} else if m.tab != tuiTabOverview {
			m.detailOpen[m.tab] = !m.detailOpen[m.tab]
		}
	case keyChar:
		switch ev.ch {
		case 'a':
			switch m.tab {
			case tuiTabOverview, tuiTabEvents:
				m.triggerAnswerKey()
			case tuiTabGraph, tuiTabPRs:
				m.triggerTrainAddPR()
			}
		case '1':
			m.tab = tuiTabOverview
		case '2':
			m.tab = tuiTabPRs
		case '3':
			m.tab = tuiTabIssues
		case '4':
			m.tab = tuiTabHosts
		case '5':
			m.tab = tuiTabEvents
		case '6':
			m.tab = tuiTabReports
		case '7':
			m.tab = tuiTabGraph
		case 'M':
			m.openMaintenanceMenu()
		case 'v':
			switch m.tab {
			case tuiTabReports:
				m.reportsMode = (m.reportsMode + 1) % 2
				m.scroll[tuiTabReports] = 0
			case tuiTabGraph:
				m.graphFocusTrain = !m.graphFocusTrain
				m.cursor[tuiTabGraph] = 0
				m.scroll[tuiTabGraph] = 0
			}
		case '[':
			if m.tab == tuiTabReports && m.reportsMode == 0 && len(m.snap.efficiencyReports) > 0 {
				if m.reportWeekIdx+1 < len(m.snap.efficiencyReports) {
					m.reportWeekIdx++
					m.scroll[tuiTabReports] = 0
				}
			}
		case ']':
			if m.tab == tuiTabReports && m.reportsMode == 0 && len(m.snap.efficiencyReports) > 0 {
				if m.reportWeekIdx > 0 {
					m.reportWeekIdx--
					m.scroll[tuiTabReports] = 0
				}
			}
		case 'B':
			if m.tab == tuiTabReports {
				if m.offline {
					m.notice = "offline mode: Azure budget refresh requires network"
				} else {
					m.refreshBudgetReq = true
					m.refreshingBudget = true
					m.notice = "refreshing Azure budget..."
				}
			}
		case 'u':
			if m.tab == tuiTabGraph {
				m.triggerGraphRefresh()
			}
		case 'T':
			if m.tab == tuiTabGraph {
				m.triggerTrainRetryPR()
			}
		case 'x':
			switch m.tab {
			case tuiTabGraph:
				m.triggerTrainRemovePR()
			case tuiTabHosts:
				m.triggerHostStopAgent()
			}
		case 'H':
			if m.tab == tuiTabGraph || m.tab == tuiTabPRs {
				m.triggerToggleHold()
			}
		case 'e':
			if m.tab == tuiTabHosts {
				m.triggerHostProbe()
			}
		case 'h':
			m.tab = (m.tab + tuiTabCount - 1) % tuiTabCount
		case 'l':
			m.tab = (m.tab + 1) % tuiTabCount
		case 'j':
			m.moveDown(1)
		case 'k':
			m.moveUp(1)
		case 'g':
			m.cursor[m.tab] = 0
			m.scroll[m.tab] = 0
		case 'G':
			if m.tab == tuiTabOverview {
				m.scroll[m.tab] = 9999
			} else if n := m.tabItemCount(m.tab); n > 0 {
				m.cursor[m.tab] = n - 1
			}
		case ' ', 'd':
			if m.tab != tuiTabOverview && m.tabItemCount(m.tab) > 0 {
				m.detailOpen[m.tab] = !m.detailOpen[m.tab]
			}
		case 'f':
			switch m.tab {
			case tuiTabPRs:
				m.prFilterIdx = (m.prFilterIdx + 1) % len(tuiPRFilters)
				m.cursor[tuiTabPRs] = 0
				m.scroll[tuiTabPRs] = 0
				m.notice = "filter: " + m.prFilter()
			case tuiTabIssues:
				m.issueFilterIdx = (m.issueFilterIdx + 1) % len(tuiIssueFilters)
				m.cursor[tuiTabIssues] = 0
				m.scroll[tuiTabIssues] = 0
				m.notice = "filter: " + m.issueFilter()
			case tuiTabEvents:
				m.eventFilterIdx = (m.eventFilterIdx + 1) % len(tuiEventFilters)
				m.cursor[tuiTabEvents] = 0
				m.scroll[tuiTabEvents] = 0
				m.notice = "filter: " + m.eventFilter()
			}
		case 's':
			if m.tab == tuiTabPRs {
				m.prSortIdx = (m.prSortIdx + 1) % len(tuiPRSorts)
				m.cursor[tuiTabPRs] = 0
				m.scroll[tuiTabPRs] = 0
				m.notice = "sort: " + m.prSort()
			}
		case 'P':
			if len(m.projects) > 1 {
				m.projIdx = (m.projIdx + 1) % len(m.projects)
				act.switchProject = true
				m.notice = "project: " + m.projects[m.projIdx]
			} else {
				m.notice = "only 1 project configured"
			}
		case 'o':
			if m.tab == tuiTabOverview {
				m.openDashboard()
			}
		case 'r':
			act.reloadLocal = true
			m.notice = "reloaded local state"
		case 'R':
			if m.tab == tuiTabReports {
				if m.offline {
					m.notice = "offline mode: efficiency & lifecycle refresh requires network"
				} else {
					m.refreshReportReq = true
					m.refreshingReport = true
					m.notice = "refreshing efficiency & lifecycle reports..."
				}
			} else {
				act.reloadLocal = true
				act.refreshGitHub = true
				m.notice = "refreshing GitHub issues..."
			}
		}
	}
	return act
}

func (m *tuiModel) moveDown(delta int) {
	if m.tab == tuiTabOverview {
		m.scroll[tuiTabOverview] += delta
		return
	}
	n := m.tabItemCount(m.tab)
	if n <= 0 {
		return
	}
	m.cursor[m.tab] = min(n-1, m.cursor[m.tab]+delta)
}

func (m *tuiModel) moveUp(delta int) {
	if m.tab == tuiTabOverview {
		m.scroll[tuiTabOverview] = max(0, m.scroll[tuiTabOverview]-delta)
		return
	}
	m.cursor[m.tab] = max(0, m.cursor[m.tab]-delta)
}

func tuiIsNoOpMouseEvent(ev tuiKeyEvent) bool {
	if ev.kind != keyMouse {
		return false
	}
	if ev.mouseRelease {
		return true
	}
	return ev.mouseBtn&64 == 0 && ev.mouseBtn&32 != 0
}

func (m *tuiModel) isCoalescableNavEvent(ev tuiKeyEvent) bool {
	if m.answer.open || m.showHelp || m.prViewOpen || m.tab == tuiTabOverview {
		return false
	}
	switch ev.kind {
	case keyUp, keyDown, keyPgUp, keyPgDn, keyHome, keyEnd:
		return true
	case keyChar:
		return ev.ch == 'j' || ev.ch == 'k' || ev.ch == 'g' || ev.ch == 'G'
	case keyMouse:
		return !ev.mouseRelease && ev.mouseBtn&64 != 0
	default:
		return false
	}
}

// tuiCoalesceNavBurst applies first and drains any queued consecutive
// navigation events from keyCh without blocking. It stops immediately upon
// seeing any non-navigation/action/quit event and returns it in pending so
// nothing is reordered or lost.
func tuiCoalesceNavBurst(m *tuiModel, first tuiKeyEvent, keyCh <-chan tuiKeyEvent, maxBurst int) (pending *tuiKeyEvent, closed bool) {
	if maxBurst <= 0 {
		maxBurst = 64
	}
	m.handleKey(first)
	for n := 1; n < maxBurst; n++ {
		select {
		case next, ok := <-keyCh:
			if !ok {
				return nil, true
			}
			if tuiIsNoOpMouseEvent(next) {
				continue
			}
			if m.isCoalescableNavEvent(next) {
				m.handleKey(next)
				continue
			}
			evCopy := next
			return &evCopy, false
		default:
			return nil, false
		}
	}
	return nil, false
}

func (m *tuiModel) handleMouse(ev tuiKeyEvent) tuiKeyAction {
	var act tuiKeyAction
	if tuiIsNoOpMouseEvent(ev) {
		act.noRedraw = true
		return act
	}
	if m.answer.open {
		return m.handleAnswerMouse(ev)
	}
	if ev.mouseRelease {
		act.noRedraw = true
		return act
	}
	btn := ev.mouseBtn
	// Mouse wheel (64 = wheel up, 65 = wheel down).
	if btn&64 != 0 {
		up := (btn & 1) == 0
		if m.showHelp {
			if up {
				m.helpScroll = max(0, m.helpScroll-3)
			} else {
				m.helpScroll += 3
			}
			return act
		}
		if m.prViewOpen {
			m.prViewFollow = false
			if up {
				m.prViewScroll = max(0, m.prViewScroll-3)
			} else {
				m.prViewScroll += 3
			}
			return act
		}
		if up {
			m.moveUp(3)
		} else {
			m.moveDown(3)
		}
		return act
	}
	// Motion / hover events (bit 32).
	if btn&32 != 0 {
		act.noRedraw = true
		return act
	}
	baseBtn := btn & 3
	// Right-click = back / close overlay.
	if baseBtn == 2 {
		switch {
		case m.modal.open:
			m.modal = tuiActionModal{}
		case m.showHelp:
			m.showHelp = false
		case m.prViewOpen:
			m.prViewOpen = false
		case m.detailOpen[m.tab]:
			m.detailOpen[m.tab] = false
		default:
			act.noRedraw = true
		}
		return act
	}
	// Left-click.
	if baseBtn != 0 {
		act.noRedraw = true
		return act
	}
	if m.showHelp {
		m.showHelp = false
		return act
	}
	if m.prViewOpen {
		act.noRedraw = true
		return act
	}
	if tab, ok := m.layout.hitTab(ev.mouseCol, ev.mouseRow); ok {
		if m.tab == tab {
			act.noRedraw = true
		} else {
			m.tab = tab
		}
		return act
	}
	if m.tab == tuiTabOverview {
		if m.layout.hitDashLink(ev.mouseCol, ev.mouseRow) {
			m.openDashboard()
			return act
		}
		if target, ok := m.layout.hitOverviewAsk(ev.mouseCol, ev.mouseRow); ok {
			m.openAskByTarget(target)
			return act
		}
	}
	if m.tab == tuiTabEvents && m.layout.hitDetailAnswer(ev.mouseCol, ev.mouseRow) {
		if evRow, ok := m.selectedOpenAsk(); ok {
			m.openAskByTarget(tuiAskTarget{isAgent: evRow.Kind == "agent_ask", questionID: evRow.QuestionID})
			return act
		}
	}
	if idx, ok := m.layout.hitListRow(m.tab, ev.mouseRow); ok {
		n := m.tabItemCount(m.tab)
		if idx >= 0 && idx < n {
			if m.cursor[m.tab] == idx {
				// Clicking the already-selected row activates Enter behavior.
				if m.tab == tuiTabPRs {
					prs := m.filteredPRs()
					if idx < len(prs) {
						m.openPRView(prs[idx])
					}
				} else if m.tab == tuiTabEvents {
					evs := m.filteredEvents()
					if idx < len(evs) && evs[idx].isOpenAsk() {
						m.openAskByTarget(tuiAskTarget{isAgent: evs[idx].Kind == "agent_ask", questionID: evs[idx].QuestionID})
					} else {
						m.detailOpen[m.tab] = !m.detailOpen[m.tab]
					}
				} else {
					m.detailOpen[m.tab] = !m.detailOpen[m.tab]
				}
			} else {
				m.cursor[m.tab] = idx
			}
			return act
		}
	}
	act.noRedraw = true
	return act
}

// ---------------------------------------------------------------- key decoder & rendering primitives

// tuiDecodeKeys decodes a complete key/mouse stream (such as --keys),
// flushing any trailing standalone Escape byte.
func tuiDecodeKeys(s string) []tuiKeyEvent {
	evs, _ := tuiDecodeKeysStream([]byte(s), true)
	return evs
}

// tuiDecodeKeysStream decodes complete key and mouse events from buf. When
// flush is false, an incomplete trailing escape sequence (split CSI arrow,
// PgUp/PgDn, SGR/X10 mouse report, or incomplete UTF-8 rune) is returned as
// rest so the next terminal read can complete it.
func tuiDecodeKeysStream(buf []byte, flush bool) ([]tuiKeyEvent, []byte) {
	s := string(buf)
	var out []tuiKeyEvent
	i := 0
	for i < len(s) {
		switch s[i] {
		case '\r', '\n':
			out = append(out, tuiKeyEvent{kind: keyEnter})
			i++
		case '\t':
			out = append(out, tuiKeyEvent{kind: keyTab})
			i++
		case 0x7f, 0x08:
			out = append(out, tuiKeyEvent{kind: keyBackspace})
			i++
		case 0x01:
			out = append(out, tuiKeyEvent{kind: keyCtrlA})
			i++
		case 0x03:
			out = append(out, tuiKeyEvent{kind: keyCtrlC})
			i++
		case 0x05:
			out = append(out, tuiKeyEvent{kind: keyCtrlE})
			i++
		case 0x0b:
			out = append(out, tuiKeyEvent{kind: keyCtrlK})
			i++
		case 0x0c:
			out = append(out, tuiKeyEvent{kind: keyCtrlL})
			i++
		case 0x15:
			out = append(out, tuiKeyEvent{kind: keyCtrlU})
			i++
		case 0x17:
			out = append(out, tuiKeyEvent{kind: keyCtrlW})
			i++
		case 0x1b:
			if !flush && tuiIncompleteEscape(s[i:]) {
				return out, append([]byte(nil), buf[i:]...)
			}
			if ev, n, ok := parseSGRMouse(s, i); ok {
				out = append(out, ev)
				i += n
				continue
			}
			if ev, n, ok := parseX10Mouse(s, i); ok {
				out = append(out, ev)
				i += n
				continue
			}
			if i+2 < len(s) && s[i+1] == 'O' {
				switch s[i+2] {
				case 'A':
					out = append(out, tuiKeyEvent{kind: keyUp})
					i += 3
					continue
				case 'B':
					out = append(out, tuiKeyEvent{kind: keyDown})
					i += 3
					continue
				case 'C':
					out = append(out, tuiKeyEvent{kind: keyRight})
					i += 3
					continue
				case 'D':
					out = append(out, tuiKeyEvent{kind: keyLeft})
					i += 3
					continue
				case 'H':
					out = append(out, tuiKeyEvent{kind: keyHome})
					i += 3
					continue
				case 'F':
					out = append(out, tuiKeyEvent{kind: keyEnd})
					i += 3
					continue
				}
				// Consume any other complete SS3 sequence (e.g. F1-F4: ESC O P/Q/R/S)
				// so it never splits into Esc + literal text.
				if s[i+2] >= 0x20 && s[i+2] <= 0x7e {
					i += 3
					continue
				}
			}
			if i+2 < len(s) && s[i+1] == '[' {
				switch s[i+2] {
				case 'A':
					out = append(out, tuiKeyEvent{kind: keyUp})
					i += 3
					continue
				case 'B':
					out = append(out, tuiKeyEvent{kind: keyDown})
					i += 3
					continue
				case 'C':
					out = append(out, tuiKeyEvent{kind: keyRight})
					i += 3
					continue
				case 'D':
					out = append(out, tuiKeyEvent{kind: keyLeft})
					i += 3
					continue
				case 'Z':
					out = append(out, tuiKeyEvent{kind: keyBacktab})
					i += 3
					continue
				case 'H':
					out = append(out, tuiKeyEvent{kind: keyHome})
					i += 3
					continue
				case 'F':
					out = append(out, tuiKeyEvent{kind: keyEnd})
					i += 3
					continue
				case '1', '7':
					if i+3 < len(s) && s[i+3] == '~' {
						out = append(out, tuiKeyEvent{kind: keyHome})
						i += 4
						continue
					}
				case '3':
					if i+3 < len(s) && s[i+3] == '~' {
						out = append(out, tuiKeyEvent{kind: keyDelete})
						i += 4
						continue
					}
				case '4', '8':
					if i+3 < len(s) && s[i+3] == '~' {
						out = append(out, tuiKeyEvent{kind: keyEnd})
						i += 4
						continue
					}
				case '5':
					if i+3 < len(s) && s[i+3] == '~' {
						out = append(out, tuiKeyEvent{kind: keyPgUp})
						i += 4
						continue
					}
				case '6':
					if i+3 < len(s) && s[i+3] == '~' {
						out = append(out, tuiKeyEvent{kind: keyPgDn})
						i += 4
						continue
					}
				}
				// Consume any other complete CSI sequence (e.g. modified arrows
				// or function keys) so it never splits into Esc + literal text.
				j := i + 2
				for j < len(s) && ((s[j] >= '0' && s[j] <= '?') || (s[j] >= ' ' && s[j] <= '/')) {
					j++
				}
				if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
					i = j + 1
					continue
				}
			}
			out = append(out, tuiKeyEvent{kind: keyEsc})
			i++
		default:
			if !flush && !utf8.FullRuneInString(s[i:]) {
				return out, append([]byte(nil), buf[i:]...)
			}
			r, sz := utf8.DecodeRuneInString(s[i:])
			out = append(out, tuiKeyEvent{kind: keyChar, ch: r})
			i += sz
		}
	}
	return out, nil
}

// tuiIncompleteEscape reports whether tail (which starts with 0x1b) is a valid
// prefix of an incomplete CSI/SGR/X10 terminal escape sequence.
func tuiIncompleteEscape(tail string) bool {
	if len(tail) == 1 {
		return true // lone ESC; wait briefly for '[' or 'O'
	}
	if tail[1] == 'O' {
		return len(tail) < 3 // SS3 sequence (ESC O H/F/A..D)
	}
	if tail[1] != '[' {
		return false
	}
	if len(tail) == 2 {
		return true // ESC [
	}
	// X10 mouse: ESC [ M <cb> <cx> <cy> (6 bytes total)
	if tail[2] == 'M' {
		return len(tail) < 6
	}
	// SGR mouse: ESC [ < digits/semicolons M/m
	if tail[2] == '<' {
		for j := 3; j < len(tail); j++ {
			c := tail[j]
			if c == 'M' || c == 'm' {
				return false
			}
			if (c < '0' || c > '9') && c != ';' {
				return false
			}
		}
		return true
	}
	// Parameterized CSI sequence (e.g. ESC [ 5 ~, ESC [ 1 ; 5 C): wait until final byte 0x40..0x7e.
	for j := 2; j < len(tail); j++ {
		c := tail[j]
		if c >= 0x40 && c <= 0x7e {
			return false
		}
		if (c < '0' || c > '?') && (c < ' ' || c > '/') {
			return false
		}
	}
	return true
}

// stripAllEscapes removes ANSI/VT CSI, OSC, and 2-byte ESC sequences as well
// as stray ESC bytes from untrusted display strings.
func stripAllEscapes(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			break
		}
		switch s[i+1] {
		case '[': // CSI: ESC [ ... final byte 0x40..0x7e
			j := i + 2
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			if j < len(s) {
				i = j + 1
			} else {
				i = len(s)
			}
		case ']': // OSC: ESC ] ... BEL or ST (ESC \)
			j := i + 2
			for j < len(s) {
				if s[j] == 0x07 {
					j++
					break
				}
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			i = j
		case 'P', 'X', '^', '_': // DCS / SOS / PM / APC terminated by ST
			j := i + 2
			for j < len(s) {
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			i = j
		default: // 2-byte ESC sequence
			i += 2
		}
	}
	return b.String()
}

// tuiSanitizeText strips terminal escape sequences and normalizes control
// characters (turning newlines, carriage returns, and tabs into spaces and
// dropping C0/C1 controls) so untrusted text cannot disrupt frame geometry or
// emit terminal control actions.
func tuiSanitizeText(s string) string {
	if s == "" {
		return ""
	}
	asciiClean := true
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b >= 0x7f {
			asciiClean = false
			break
		}
	}
	if asciiClean {
		return s
	}
	if !strings.ContainsRune(s, 0x1b) {
		utf8Clean := true
		for i := 0; i < len(s); {
			b := s[i]
			if b < 0x80 {
				if b < 0x20 || b == 0x7f {
					utf8Clean = false
					break
				}
				i++
				continue
			}
			r, sz := utf8.DecodeRuneInString(s[i:])
			if (r == utf8.RuneError && sz == 1) || (r >= 0x80 && r <= 0x9f) {
				utf8Clean = false
				break
			}
			i += sz
		}
		if utf8Clean {
			return s
		}
	}
	s = stripAllEscapes(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			// drop C0/C1 control characters
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// isSGRSequence checks whether s[i:] starts with a valid ANSI SGR sequence
// (\x1b[0-9;]*m) and returns the index immediately after 'm'.
func tuiScanSGR(s string, i int) (int, bool) {
	if i+2 >= len(s) || s[i] != 0x1b || s[i+1] != '[' {
		return i, false
	}
	j := i + 2
	for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';') {
		j++
	}
	if j < len(s) && s[j] == 'm' {
		return j + 1, true
	}
	return i, false
}

// tuiSkipEscape skips any CSI/OSC/ESC sequence starting at s[i] == 0x1b and
// returns the next byte index.
func tuiSkipEscape(s string, i int) int {
	if i+1 >= len(s) {
		return len(s)
	}
	switch s[i+1] {
	case '[':
		j := i + 2
		for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
			j++
		}
		if j < len(s) {
			return j + 1
		}
		return len(s)
	case ']':
		j := i + 2
		for j < len(s) {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return len(s)
	default:
		return i + 2
	}
}

func tuiVisibleWidth(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			i = tuiSkipEscape(s, i)
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		n += tuiRuneWidth(r)
		i += sz
	}
	return n
}

func stripANSI(s string) string {
	return stripAllEscapes(s)
}

// tuiFit clips or pads s (which may contain renderer-generated ANSI SGR codes)
// to exact terminal cell width so lines never wrap or tear. Non-SGR escape
// sequences and raw control characters are dropped/normalized defensively.
func tuiFit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	vis := 0
	hadANSI := false
	inOSC8 := false
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			if next, ok := tuiScanSGR(s, i); ok {
				b.WriteString(s[i:next])
				hadANSI = true
				i = next
				continue
			}
			if next, isOpen, ok := tuiScanOSC8(s, i); ok {
				if isOpen {
					if vis < width {
						b.WriteString(s[i:next])
						inOSC8 = true
					}
				} else if inOSC8 {
					b.WriteString(s[i:next])
					inOSC8 = false
				}
				i = next
				continue
			}
			// Drop any non-SGR/non-OSC8 escape sequence (e.g. ESC[2J, OSC 52).
			i = tuiSkipEscape(s, i)
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if r == '\n' || r == '\r' || r == '\t' {
			r = ' '
		} else if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			i += sz
			continue
		}
		rw := tuiRuneWidth(r)
		if rw == 0 {
			// Attach zero-width combining marks to preceding base cell if we have started.
			if vis > 0 && vis <= width {
				b.WriteRune(r)
			}
			i += sz
			continue
		}
		if vis+rw > width {
			break
		}
		b.WriteRune(r)
		vis += rw
		i += sz
	}
	if inOSC8 {
		b.WriteString("\x1b]8;;\x1b\\")
	}
	if hadANSI {
		b.WriteString("\x1b[0m")
	}
	if vis < width {
		b.WriteString(strings.Repeat(" ", width-vis))
	}
	return b.String()
}

// tuiSelectRow marks a selected table row with a leading bold-accent triangle
// (▸) and highlights its leading label while preserving all inner ANSI colors.
func tuiSelectRow(line string, selected bool, pal tuiPalette) string {
	if !selected || len(line) == 0 {
		return line
	}
	rest := line
	if rest[0] == ' ' {
		rest = rest[1:]
	}
	if !pal.color {
		return "▸" + rest
	}
	cut := len(rest)
	if idx := strings.IndexByte(rest, 0x1b); idx >= 0 && idx < cut {
		cut = idx
	}
	if idx := strings.Index(rest[:cut], "  "); idx > 0 {
		cut = idx
	}
	if cut == 0 {
		return pal.accent + "▸" + pal.reset + pal.bold + rest
	}
	return pal.accent + "▸" + rest[:cut] + pal.reset + rest[cut:]
}

func tuiBox(title, rightNote string, body []string, width int, pal tuiPalette) []string {
	if width < 10 {
		width = 10
	}
	inner := width - 2
	maxTitle := max(4, inner-4)
	tStr := truncateRunes(title, maxTitle)
	bdr := pal.border
	if bdr == "" {
		bdr = pal.dim
	}
	tStyle := pal.title
	if tStyle == "" {
		tStyle = pal.bold + pal.cyan
	}
	var top strings.Builder
	top.WriteString(bdr + "╭─" + pal.reset)
	leftUsed := 2
	if tStr != "" {
		top.WriteString(" " + tStyle + tStr + pal.reset + " ")
		leftUsed += tuiVisibleWidth(tStr) + 2
	}
	rightStr := ""
	rightUsed := 0
	if rightNote != "" {
		maxRight := inner - leftUsed - 4
		if maxRight >= 4 {
			rn := truncateRunes(rightNote, maxRight)
			if rn != "" {
				rightStr = " " + pal.dim + rn + pal.reset + " "
				rightUsed = tuiStringWidth(rn) + 2
			}
		}
	}
	dashes := max(0, inner-leftUsed-rightUsed)
	top.WriteString(bdr + strings.Repeat("─", dashes) + pal.reset)
	top.WriteString(rightStr)
	top.WriteString(bdr + "─╮" + pal.reset)

	lines := make([]string, 0, len(body)+2)
	lines = append(lines, tuiFit(top.String(), width))
	for _, row := range body {
		lines = append(lines, bdr+"│"+pal.reset+tuiFit(row, inner)+bdr+"│"+pal.reset)
	}
	lines = append(lines, bdr+"╰"+strings.Repeat("─", inner)+"╯"+pal.reset)
	return lines
}

func tuiSideBySide(left, right []string, leftW, rightW int) []string {
	n := max(len(left), len(right))
	out := make([]string, n)
	for i := 0; i < n; i++ {
		l := ""
		if i < len(left) {
			l = left[i]
		}
		r := ""
		if i < len(right) {
			r = right[i]
		}
		out[i] = tuiFit(l, leftW) + " " + tuiFit(r, rightW)
	}
	return out
}

func tuiStageBadge(stage string, pal tuiPalette) string {
	s := cmp.Or(stage, "-")
	if !pal.color {
		return s
	}
	clr := pal.dim
	switch strings.ToLower(s) {
	case "merged":
		clr = pal.magenta
	case "queued":
		clr = pal.cyan
	case "ready", "passed":
		clr = pal.green
	case "certifying", "review":
		clr = pal.yellow
	case "conflict", "dropped", "fixing", "failed", "closed":
		clr = pal.red
	case "waiting-capacity", "waiting", "blocked":
		clr = pal.yellow
	}
	return clr + s + pal.reset
}

func tuiAgeFromString(ts string, now time.Time) string {
	if ts == "" {
		return "-"
	}
	t, naive, ok := ParseISO(ts)
	if !ok {
		return ts
	}
	if naive {
		t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, now.Location())
	}
	sec := int64(math.Max(0, now.Sub(t).Seconds()))
	return tuiFormatAge(sec)
}

func tuiFormatAge(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	if sec < 3600 {
		return fmt.Sprintf("%dm", sec/60)
	}
	if sec < 86400 {
		h := sec / 3600
		mins := (sec % 3600) / 60
		if mins == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, mins)
	}
	d := sec / 86400
	h := (sec % 86400) / 3600
	if h == 0 {
		return fmt.Sprintf("%dd", d)
	}
	return fmt.Sprintf("%dd%dh", d, h)
}

func tuiWrapText(s string, width int, maxLines int) []string {
	if width < 8 {
		width = 8
	}
	if s == "" {
		return []string{"-"}
	}
	var out []string
	words := strings.Fields(s)
	if len(words) == 0 {
		return []string{"-"}
	}
	cur := ""
	for _, w := range words {
		if tuiStringWidth(w) > width {
			if cur != "" {
				out = append(out, cur)
				cur = ""
			}
			for tuiStringWidth(w) > width {
				var chunk strings.Builder
				cw := 0
				consumed := 0
				for i, r := range w {
					rw := tuiRuneWidth(r)
					if cw+rw > width && cw > 0 {
						break
					}
					chunk.WriteRune(r)
					cw += rw
					consumed = i + utf8.RuneLen(r)
				}
				if consumed == 0 {
					break
				}
				out = append(out, chunk.String())
				w = w[consumed:]
			}
			cur = w
			continue
		}
		if cur == "" {
			cur = w
		} else if tuiStringWidth(cur)+1+tuiStringWidth(w) <= width {
			cur += " " + w
		} else {
			out = append(out, cur)
			cur = w
		}
		if maxLines > 0 && len(out) >= maxLines {
			out[maxLines-1] = truncateRunes(out[maxLines-1], width)
			return out[:maxLines]
		}
	}
	if cur != "" {
		out = append(out, cur)
	}
	if maxLines > 0 && len(out) > maxLines {
		out = out[:maxLines]
		out[maxLines-1] = truncateRunes(out[maxLines-1], width)
	}
	return out
}

// ---------------------------------------------------------------- frame rendering

func (m *tuiModel) frameNow() time.Time {
	if !m.snap.now.IsZero() {
		return m.snap.now
	}
	return time.Now()
}

func (m *tuiModel) renderDevBar(width int, pal tuiPalette) string {
	const badge = "DEV"
	if width <= 6 {
		text := truncateRunes(" "+badge, width)
		pad := max(0, width-tuiStringWidth(text))
		return pal.devBarBold + text + strings.Repeat(" ", pad) + pal.reset
	}
	avail := width - (1 + len(badge) + 2)
	var info string
	if m.privacy > 0 {
		info = truncateRunes("development build", avail)
	} else {
		info = formatDevBarSpec(tuiSanitizeText(m.devBar), m.frameNow(), m.devBarLoc, avail)
	}
	used := 1 + len(badge) + 2 + tuiStringWidth(info)
	pad := max(0, width-used)
	return pal.devBar + " " + pal.devBarBold + badge + pal.reset + pal.devBar + "  " + info + strings.Repeat(" ", pad) + pal.reset
}

func (m *tuiModel) renderHeader(width int, pal tuiPalette) string {
	var left strings.Builder
	col := 1 // 1-based terminal column
	writeSeg := func(vis, styled string) {
		left.WriteString(styled)
		col += tuiStringWidth(vis)
	}

	switch {
	case width < 52:
		// Mobile header: `1 2 3 4 5` with active tab expanded (`2:PR`)
		writeSeg(" ", " ")
		for i := tuiTab(0); i < tuiTabCount; i++ {
			startCol := col
			if i == m.tab {
				vis := fmt.Sprintf(" %d:%s ", i+1, tuiTabShort[i])
				writeSeg(vis, pal.sel+vis+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			} else {
				vis := fmt.Sprintf("%d", i+1)
				writeSeg(vis, pal.dim+vis+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			}
		}
	case width < 106:
		// Medium header: `pc  1:Ov 2:PR 3:Is 4:Ho 5:Ev 6:Rp 7:Gr`
		writeSeg("pc  ", pal.bold+pal.cyan+"pc"+pal.reset+"  ")
		for i := tuiTab(0); i < tuiTabCount; i++ {
			lbl := fmt.Sprintf("%d:%s", i+1, tuiTabShort[i])
			startCol := col
			if i == m.tab {
				vis := " " + lbl + " "
				writeSeg(vis, pal.sel+vis+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			} else {
				writeSeg(lbl, pal.dim+lbl+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			}
		}
	default:
		// Wide header: `pr-coord@<project>   1:Overview  2:PRs  3:Issues  4:Hosts  5:Events  6:Reports  7:Graph`
		writeSeg("pr-coord", pal.bold+pal.cyan+"pr-coord"+pal.reset)
		if m.snap.projectName != "" {
			projBudget := max(6, width-102)
			pvis := "@" + truncateRunes(m.snap.projectName, projBudget)
			writeSeg(pvis, pal.dim+pvis+pal.reset)
		}
		writeSeg("   ", "   ")
		for i := tuiTab(0); i < tuiTabCount; i++ {
			vis := fmt.Sprintf(" %d:%s ", i+1, tuiTabNames[i])
			startCol := col
			if i == m.tab {
				writeSeg(vis, pal.sel+vis+pal.reset)
			} else {
				writeSeg(vis, pal.dim+vis+pal.reset)
			}
			m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
			writeSeg(" ", " ")
		}
	}

	var rightParts []string
	rightColor := pal.dim
	if m.snap.holdActive {
		rightParts = append(rightParts, "HOLD")
		rightColor = pal.red
	}
	if m.privacy > 0 {
		rightParts = append(rightParts, "PRIV:"+tuiPrivacyLabel(m.privacy))
		if !m.snap.holdActive {
			rightColor = pal.yellow
		}
	}
	if m.offline {
		rightParts = append(rightParts, "OFFLINE")
	}
	if m.refreshingGH {
		rightParts = append(rightParts, "sync")
	} else if !m.snap.now.IsZero() && width >= 68 {
		rightParts = append(rightParts, m.snap.now.Format("15:04:05"))
	}
	if len(rightParts) == 0 {
		return tuiFit(left.String(), width)
	}
	right := rightColor + strings.Join(rightParts, "│") + pal.reset
	lStr := left.String()
	gap := width - tuiVisibleWidth(lStr) - tuiVisibleWidth(right)
	if gap < 1 {
		return tuiFit(lStr, width)
	}
	return lStr + strings.Repeat(" ", gap) + right
}

func (m *tuiModel) alertStripText() (string, string) {
	if m.snap.noConfig {
		return "No project config found — create ~/.config/pr-coordinator/<name>.toml or pass --data-dir", "warn"
	}
	if m.snap.formatBanner != "" {
		return m.snap.formatBanner, "warn"
	}
	if m.snap.loadErr != "" {
		return "Partial data error: " + m.snap.loadErr, "warn"
	}
	var parts []string
	sev := "warn"
	if m.snap.holdActive {
		parts = append(parts, "HOLD active (locks/hold)")
		sev = "crit"
	}
	if m.snap.openOwnerAsks > 0 {
		parts = append(parts, fmt.Sprintf("%d unanswered owner ask(s) (a:answer)", m.snap.openOwnerAsks))
	}
	if m.snap.supHeartbeatStale {
		parts = append(parts, fmt.Sprintf("supervisor heartbeat stale (%dm)", m.snap.supHeartbeatAgeMin))
	}
	if len(parts) == 0 {
		return "", ""
	}
	return strings.Join(parts, " · "), sev
}

func (m *tuiModel) renderFooter(width int, scrollHint string, pal tuiPalette) string {
	privHint := " p:priv"
	if m.privacy > 0 {
		privHint = " p:" + tuiPrivacyLabel(m.privacy)
	}
	projHint := ""
	if len(m.projects) > 1 {
		projHint = " P:proj"
	}

	var keys string
	switch {
	case m.answer.open:
		if width < 76 {
			if m.answer.defVal != "" {
				keys = "↵:send Tab:def ^U:clr Esc:cancel"
			} else {
				keys = "↵:send ^U:clr Esc:cancel"
			}
		} else {
			defHint := ""
			if m.answer.defVal != "" {
				defHint = "  Tab:fill default"
			}
			keys = "Enter:submit" + defHint + "  ←/→:move  Ctrl+U:clear  ↑/↓:scroll  Esc:cancel"
		}
	case m.modal.open:
		switch m.modal.kind {
		case tuiModalMaintMenu:
			keys = "j/k:select  1-4/Enter:choose  M/Esc:close"
			if width < 76 {
				keys = "j/k 1-4 ↵ Esc:close"
			}
		case tuiModalConfirm:
			keys = "y/Enter:confirm  n/Esc:cancel"
		default:
			if m.modal.pending.applyAfter != nil && m.modal.errMsg == "" {
				keys = "a:apply cleanup  j/k:scroll  Enter/Esc:close"
			} else {
				keys = "j/k:scroll  Enter/Esc:close"
			}
		}
	case m.showHelp:
		keys = "Esc/?:close  j/k:scroll  q:quit"
	case m.prViewOpen:
		if width < 72 {
			keys = "Esc [/]:log f:flw j/k r p q"
		} else {
			keys = "Esc:back  [/]/Tab:logs  f:follow  j/k/PgDn:scroll  r:reload" + privHint + "  q:quit"
		}
	case width < 76:
		pShort := " p"
		if m.privacy > 0 {
			pShort = fmt.Sprintf(" p%d", m.privacy)
		}
		switch m.tab {
		case tuiTabOverview:
			webHint := ""
			if m.snap.dashURL != "" {
				webHint = " o:web"
			}
			if m.hasOpenAsks() {
				keys = "1-7 a:ans" + webHint + " M j/k" + pShort + " ? q"
			} else {
				keys = "1-7 M j/k" + webHint + pShort + " r R ? q"
			}
		case tuiTabPRs:
			keys = "↵:log Spc a:tr f:" + m.prFilter() + pShort + " ? q"
		case tuiTabIssues:
			keys = "↵:info f:" + m.issueFilter() + " R" + pShort + " ? q"
		case tuiTabHosts:
			keys = "↵:info e:prb x:stp M j/k" + pShort + " ? q"
		case tuiTabEvents:
			if _, ok := m.selectedOpenAsk(); ok || m.hasOpenAsks() {
				keys = "a:ans ↵:info f:" + m.eventFilter() + " r" + pShort + " ? q"
			} else {
				keys = "↵:info f:" + m.eventFilter() + " r" + pShort + " ? q"
			}
		case tuiTabReports:
			keys = "v:view [/] R:rpt B:az M" + pShort + " ? q"
		case tuiTabGraph:
			keys = "v:foc a:add x:rm H:hld u:gr M" + pShort + " ? q"
		}
	default:
		switch m.tab {
		case tuiTabOverview:
			askHint := ""
			if m.hasOpenAsks() {
				askHint = "  a:answer"
			}
			webHint := ""
			if m.snap.dashURL != "" {
				webHint = "  o:web"
			}
			keys = "1-7/Tab:views" + askHint + webHint + "  M:maint  j/k:scroll" + projHint + privHint + "  r:reload  R:gh-issues  ?:help  q:quit"
		case tuiTabPRs:
			keys = "Enter:PR+log  a:train-add  H:hold  f:" + m.prFilter() + "  s:" + m.prSort() + "  M:maint" + projHint + privHint + "  r:reload  ?:help  q:quit"
		case tuiTabIssues:
			keys = "Enter:details  f:" + m.issueFilter() + "  R:fetch-gh  M:maint" + projHint + privHint + "  r:reload  ?:help  q:quit"
		case tuiTabHosts:
			keys = "Enter/Spc:details  e:probe-agents  x:stop-agent  M:maint  j/k:select" + projHint + privHint + "  r:reload  ?:help  q:quit"
		case tuiTabEvents:
			if _, ok := m.selectedOpenAsk(); ok {
				keys = "a/Enter:answer  Space:details  f:" + m.eventFilter() + "  M:maint  j/k:select" + projHint + privHint + "  r:reload  ?:help  q:quit"
			} else if m.hasOpenAsks() {
				keys = "Enter:details  a:answer  f:" + m.eventFilter() + "  M:maint  j/k:select" + projHint + privHint + "  r:reload  ?:help  q:quit"
			} else {
				keys = "Enter:details  f:" + m.eventFilter() + "  M:maint  j/k:select" + projHint + privHint + "  r:reload  ?:help  q:quit"
			}
		case tuiTabReports:
			keys = "v:eff/flow  [/]:week  R:refresh-report  B:azure-budget  M:maint  j/k:scroll" + projHint + privHint + "  ?:help  q:quit"
		case tuiTabGraph:
			keys = "v:graph/train  Enter:details  a:add  T:retry  x:rm  H:hold  u:recompute-graph  M:maint" + projHint + privHint + "  ?:help  q:quit"
		}
	}

	left := pal.dim + keys + pal.reset
	var rightPieces []string
	if scrollHint != "" {
		rightPieces = append(rightPieces, pal.cyan+scrollHint+pal.reset)
	}
	if m.notice != "" {
		rightPieces = append(rightPieces, pal.yellow+tuiSanitizeText(m.notice)+pal.reset)
	}
	if len(rightPieces) == 0 {
		return left
	}
	right := strings.Join(rightPieces, "  ")
	gap := width - tuiVisibleWidth(left) - tuiVisibleWidth(right)
	if gap >= 2 {
		return left + strings.Repeat(" ", gap) + right
	}
	if scrollHint != "" && m.notice == "" {
		return tuiFit(left, max(8, width-tuiVisibleWidth(right)-1)) + " " + right
	}
	return right
}

func (m *tuiModel) renderFrame(width, height int, useColor bool) string {
	if width < 32 {
		width = 32
	}
	if height < 10 {
		height = 10
	}
	m.layout = tuiLayout{listTab: -1}

	// Lazily ensure per-PR lifecycle segments or 6:Reports lifecycle flow are
	// loaded from unredacted dataDir before privacy redaction runs.
	var lazyPRLifecycle *lcSeries
	if m.prViewOpen && !m.showHelp && !m.answer.open && !m.modal.open {
		lazyPRLifecycle = m.loadPRViewLifecycle(m.snap.dataDir, m.prViewNum)
	}
	if m.tab == tuiTabReports && m.reportsMode == 1 && m.snap.loadedLocal && !m.showHelp && !m.answer.open && !m.modal.open {
		m.ensureReportsLifecycleFlow()
	}

	var redactor *tuiPrivacyRedactor
	if m.privacy > 0 {
		origSnap := m.snap
		origNotice := m.notice
		origRepMsg := m.reportsLastMsg
		origRepErr := m.reportsLastErr
		id := m.snapIdentity()
		if !m.hasRedacted || m.redactedPriv != m.privacy || m.redactedKey != id {
			m.redactedSnap, m.redactor = tuiRedactSnapshot(m.snap, m.privacy)
			m.redactedKey = id
			m.redactedPriv = m.privacy
			m.hasRedacted = true
		} else {
			m.syncRedactedTimeOnlyFields()
		}
		m.snap = m.redactedSnap
		if m.notice != "" {
			m.notice = m.redactor.scrubText(m.notice)
		}
		if m.reportsLastMsg != "" {
			m.reportsLastMsg = m.redactor.scrubText(m.reportsLastMsg)
		}
		if m.reportsLastErr != "" {
			m.reportsLastErr = m.redactor.scrubText(m.reportsLastErr)
		}
		redactor = m.redactor
		defer func() {
			m.snap = origSnap
			m.notice = origNotice
			m.reportsLastMsg = origRepMsg
			m.reportsLastErr = origRepErr
		}()
	}

	pal := makeTuiPalette(useColor)
	var lines []string

	// Full-screen PR & Certification Detail + Log Tail View (Help, Answer & Action modals take precedence).
	if m.prViewOpen && !m.showHelp && !m.answer.open && !m.modal.open {
		viewH := height - 1 // footer
		if m.devBar != "" && height >= 6 {
			lines = append(lines, m.renderDevBar(width, pal))
			viewH--
		}
		pr, ok := m.findPR(m.prViewNum)
		if !ok {
			pr = tuiPRRow{Number: m.prViewNum, Title: "(PR no longer in state)"}
		}
		if pr.Lifecycle == nil && lazyPRLifecycle != nil {
			pr.Lifecycle = lazyPRLifecycle
		}
		var tailCopy *tuiLogTail
		if m.prViewTail != nil {
			tc := *m.prViewTail
			if redactor != nil {
				tc = redactor.redactLogTail(tc)
			}
			tailCopy = &tc
		}
		logsView := m.prViewLogs
		if redactor != nil && len(logsView) > 0 {
			lv := make([]tuiLogFile, len(logsView))
			for i, lf := range logsView {
				if m.privacy >= 2 {
					lf.Name = redactor.alias("log", lf.Name) + ".log"
				} else {
					lf.Name = redactor.scrubText(lf.Name)
				}
				lf.Path = "~/" + redactor.alias("path", lf.Path)
				lv[i] = lf
			}
			logsView = lv
		}
		logDirErr := m.prViewLogErr
		if redactor != nil && logDirErr != "" {
			logDirErr = redactor.scrubText(logDirErr)
		}
		vLines := RenderFullScreenPRViewWithLogErr(pr, m.snap.dataDir, logsView, m.prViewLogIdx, tailCopy, logDirErr, m.prViewFollow, &m.prViewScroll, width, max(8, viewH), pal)
		lines = append(lines, vLines...)
		lines = append(lines, m.renderFooter(width, "", pal))
		return m.finalizeLines(lines, width, height)
	}

	// Sticky top chrome: optional DEV bar + header + divider + optional alert strip.
	bodyH := height - 3 // header (2) + footer (1)
	if m.devBar != "" && height >= 6 {
		lines = append(lines, m.renderDevBar(width, pal))
		bodyH--
	}

	m.layout.tabRow = len(lines) + 1
	lines = append(lines, m.renderHeader(width, pal))
	divClr := pal.border
	if divClr == "" {
		divClr = pal.dim
	}
	lines = append(lines, divClr+strings.Repeat("─", width)+pal.reset)

	if alertText, alertSev := m.alertStripText(); alertText != "" && bodyH >= 8 {
		aClr := pal.yellow
		if alertSev == "crit" {
			aClr = pal.red + pal.bold
		}
		lines = append(lines, " "+aClr+"! "+truncateRunes(alertText, max(12, width-4))+pal.reset)
		bodyH--
	}

	bodyStartRow := len(lines) + 1

	var body []string
	var scrollHint string
	if m.answer.open {
		body, scrollHint = m.renderAnswerModal(width, bodyH, redactor, pal)
	} else if m.modal.open {
		body, scrollHint = m.renderActionModal(width, bodyH, redactor, pal)
	} else if m.showHelp {
		body, scrollHint = m.renderHelp(width, bodyH, pal)
	} else {
		switch m.tab {
		case tuiTabOverview:
			body, scrollHint = m.renderOverview(width, bodyH, bodyStartRow, pal)
		case tuiTabPRs:
			body, scrollHint = m.renderPRsTab(width, bodyH, bodyStartRow, pal)
		case tuiTabIssues:
			body, scrollHint = m.renderIssuesTab(width, bodyH, bodyStartRow, pal)
		case tuiTabHosts:
			body, scrollHint = m.renderHostsTab(width, bodyH, bodyStartRow, pal)
		case tuiTabEvents:
			body, scrollHint = m.renderEventsTab(width, bodyH, bodyStartRow, pal)
		case tuiTabReports:
			body, scrollHint = m.renderReportsTab(width, bodyH, bodyStartRow, pal)
		case tuiTabGraph:
			body, scrollHint = m.renderGraphTab(width, bodyH, bodyStartRow, pal)
		}
	}

	if len(body) > bodyH {
		body = body[:bodyH]
	}
	for len(body) < bodyH {
		body = append(body, "")
	}
	lines = append(lines, body...)
	lines = append(lines, m.renderFooter(width, scrollHint, pal))

	return m.finalizeLines(lines, width, height)
}

func (m *tuiModel) finalizeLines(lines []string, width, height int) string {
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	var sb strings.Builder
	sb.Grow(width * height)
	for i, l := range lines {
		if m.privacy >= 2 {
			l = tuiMaskMoneyLine(l)
		}
		sb.WriteString(tuiFit(l, width))
		if i < len(lines)-1 {
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

func tuiSliceScrollable(all []string, scroll *int, bodyH int) ([]string, string) {
	if len(all) <= bodyH {
		*scroll = 0
		return all, ""
	}
	maxSc := max(0, len(all)-bodyH)
	if *scroll < 0 {
		*scroll = 0
	} else if *scroll > maxSc {
		*scroll = maxSc
	}
	end := min(len(all), *scroll+bodyH)
	hint := fmt.Sprintf("↕ %d-%d/%d", *scroll+1, end, len(all))
	return all[*scroll:end], hint
}

// ---------------------------------------------------------------- Tab 1: Overview

func tuiJoinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

func (m *tuiModel) renderOverview(width, bodyH, bodyStartRow int, pal tuiPalette) ([]string, string) {
	var all []string
	compact := width < 68

	if !m.snap.loadedLocal {
		projTitle := cmp.Or(m.snap.projectName, "loading...")
		all = append(all, tuiBox("Project Status", projTitle, []string{" " + pal.yellow + "Loading local coordinator state..." + pal.reset}, width, pal)...)
		buildLoadingLeft := func(colW int) []string {
			leftOut := tuiBox("PR Pipeline", "loading...", []string{" " + pal.yellow + "Loading tracked PRs..." + pal.reset}, colW, pal)
			leftOut = append(leftOut, tuiBox("Pending Asks", "loading...", []string{" " + pal.yellow + "Loading pending asks..." + pal.reset}, colW, pal)...)
			return leftOut
		}
		buildLoadingRight := func(colW int) []string {
			rightOut := tuiBox("Fleet Hosts", "loading...", []string{" " + pal.yellow + "Loading hosts..." + pal.reset}, colW, pal)
			rightOut = append(rightOut, tuiBox("Recent Activity", "loading...", []string{" " + pal.yellow + "Loading activity..." + pal.reset}, colW, pal)...)
			return rightOut
		}
		if width >= 100 {
			leftW := (width - 1) / 2
			rightW := width - 1 - leftW
			all = append(all, tuiSideBySide(buildLoadingLeft(leftW), buildLoadingRight(rightW), leftW, rightW)...)
		} else {
			all = append(all, buildLoadingLeft(width)...)
			all = append(all, buildLoadingRight(width)...)
		}
		return tuiSliceScrollable(all, &m.scroll[tuiTabOverview], bodyH)
	}

	// ---- Project Status Strip ----
	var strip []string
	modeStr := pal.green + "ACTIVE" + pal.reset
	if m.snap.holdActive {
		modeStr = pal.red + pal.bold + "HOLD" + pal.reset
	} else if m.snap.yieldActive {
		modeStr = pal.yellow + "YIELD" + pal.reset
	}
	if len(m.snap.laneHolders) > 0 {
		hs := make([]string, len(m.snap.laneHolders))
		for i, n := range m.snap.laneHolders {
			hs[i] = fmt.Sprintf("#%d", n)
		}
		modeStr += " " + pal.magenta + "lane:" + strings.Join(hs, ",") + pal.reset
	}
	repoLabel := cmp.Or(m.snap.repo, "(unconfigured)")
	if m.snap.baseBranch != "" && !compact {
		repoLabel += " [" + m.snap.baseBranch + "]"
	}
	stateUpdated := ""
	stateHeadline := ""
	if m.snap.state != nil {
		stateUpdated = m.snap.state.Updated
		stateHeadline = m.snap.state.Headline
	}
	updAge := tuiAgeFromString(stateUpdated, m.snap.now)
	hbStr := pal.dim + "hb:never" + pal.reset
	if m.snap.supHeartbeatAgeMin >= 0 {
		hbClr := pal.green
		if m.snap.supHeartbeatStale {
			hbClr = pal.red
		}
		hbStr = hbClr + fmt.Sprintf("hb:%dm", m.snap.supHeartbeatAgeMin) + pal.reset
	}

	if compact {
		strip = append(strip, fmt.Sprintf(" %s%s%s  %s  %s", pal.bold, truncateRunes(repoLabel, max(12, width-20)), pal.reset, modeStr, hbStr))
	} else {
		strip = append(strip, fmt.Sprintf(" %s%s%s  %sMode:%s %s  %sUpdated:%s %s  %s",
			pal.bold, repoLabel, pal.reset, pal.dim, pal.reset, modeStr, pal.dim, pal.reset, updAge, hbStr))
	}
	if hl := strings.TrimSpace(stateHeadline); hl != "" {
		strip = append(strip, " "+pal.dim+"Headline:"+pal.reset+" "+truncateRunes(hl, max(12, width-15)))
	}
	if m.snap.azure.Status != "" && m.snap.azure.Status != "disabled" {
		if m.snap.azure.Status == "estimated" && m.snap.azure.RemainingUSD != nil {
			rem := *m.snap.azure.RemainingUSD
			tot := max(1.0, m.snap.azureCreditUSD)
			frac := rem / tot
			barW := min(16, max(6, width-56))
			meter := tuiGradMeter(frac, barW, tuiGradQuotaRem, pal.color)
			strip = append(strip, fmt.Sprintf(" %sAzure:%s %s $%.2f left · %dd to reset (%.1f×)",
				pal.dim, pal.reset, meter, rem, m.snap.azure.DaysToReset, m.snap.azure.UseItScore))
		} else {
			strip = append(strip, fmt.Sprintf(" %sAzure:%s %s", pal.dim, pal.reset, m.snap.azure.Status))
		}
	}
	dashAllIdx := -1
	if m.snap.dashURL != "" {
		dashAllIdx = 1 + len(strip)
		emitOSC8 := pal.color && m.privacy == 0
		strip = append(strip, tuiFormatDashLine(m.snap.dashURL, m.dashStatus, width, compact, emitOSC8, pal))
	}
	all = append(all, tuiBox("Project Status", m.snap.projectName, strip, width, pal)...)

	type overviewAskLine struct {
		idx    int
		target tuiAskTarget
	}

	// ---- Left Column: PR Pipeline & Pending Asks ----
	buildLeft := func(colW int) ([]string, []overviewAskLine) {
		innerW := colW - 4
		counts := map[string]int{}
		for _, p := range m.snap.prs {
			counts[p.Bucket]++
		}
		openCount := len(m.snap.prs) - counts["done"]
		var pipeLines []string
		buckets := []struct {
			key   string
			label string
			clr   string
		}{
			{"queue", "In Queue", pal.cyan},
			{"ready", "Ready", pal.green},
			{"conflict", "Conflict", pal.red},
			{"waiting-capacity", "Waiting-Cap", pal.yellow},
			{"draft", "Draft", pal.dim},
			{"unknown", "Other", pal.dim},
			{"done", "Merged/Cls", pal.magenta},
		}
		prDataErr := tuiJoinNonEmpty("; ", m.snap.stateErr, m.snap.triageErr)
		totForBar := max(1, len(m.snap.prs))
		barW := min(18, max(6, innerW-24))
		pipeRight := fmt.Sprintf("%d open / %d total", openCount, len(m.snap.prs))
		if len(m.snap.prs) == 0 {
			if prDataErr != "" {
				pipeRight = "error"
				pipeLines = append(pipeLines, " "+pal.red+"Error: "+truncateRunes(prDataErr, max(12, innerW-9))+pal.reset)
			} else {
				pipeLines = append(pipeLines, " "+pal.dim+"No tracked PRs in state.json or triage.jsonl."+pal.reset)
			}
		} else {
			if prDataErr != "" {
				pipeLines = append(pipeLines, " "+pal.red+"Partial error: "+truncateRunes(prDataErr, max(12, innerW-17))+pal.reset)
			}
			for _, b := range buckets {
				c := counts[b.key]
				if c == 0 && (b.key == "unknown" || b.key == "waiting-capacity") {
					continue
				}
				filled := int(math.Round(float64(c) / float64(totForBar) * float64(barW)))
				if c > 0 && filled == 0 {
					filled = 1
				}
				var bar string
				if pal.color {
					bar = b.clr + strings.Repeat("█", filled) + tuiColorTrack.FG() + strings.Repeat("░", barW-filled) + pal.reset
				} else {
					bar = strings.Repeat("█", filled) + strings.Repeat("░", barW-filled)
				}
				pipeLines = append(pipeLines, fmt.Sprintf(" %-11s %s %3d", b.label, bar, c))
			}
		}

		// Urgent PR highlights (queued, failing CI, conflicted, >=4 rounds, priority).
		var urgent []string
		for _, p := range m.snap.prs {
			if p.Bucket == "done" {
				continue
			}
			var reasons []string
			if p.Priority {
				reasons = append(reasons, pal.yellow+"PRIO"+pal.reset)
			}
			if p.Bucket == "queue" {
				reasons = append(reasons, pal.cyan+"QUEUE"+pal.reset)
			}
			if len(p.Failing) > 0 {
				reasons = append(reasons, fmt.Sprintf("%sCI:%d✗%s", pal.red, len(p.Failing), pal.reset))
			}
			if p.Bucket == "conflict" || len(p.Conflicts) > 0 {
				reasons = append(reasons, pal.red+"CONFLICT"+pal.reset)
			}
			if p.ReviewRounds >= 4 {
				reasons = append(reasons, fmt.Sprintf("%s%d-RND%s", pal.yellow, p.ReviewRounds, pal.reset))
			}
			if len(reasons) == 0 {
				continue
			}
			titleW := max(10, innerW-22)
			urgent = append(urgent, fmt.Sprintf(" %s#%-4d%s %s %s",
				pal.bold, p.Number, pal.reset, strings.Join(reasons, " "), truncateRunes(p.Title, titleW)))
			if len(urgent) >= 5 {
				break
			}
		}
		if len(urgent) > 0 {
			pipeLines = append(pipeLines, " "+tuiSectionRule("Urgent PRs", fmt.Sprintf("%d flagged", len(urgent)), max(12, innerW-1), pal.color))
			pipeLines = append(pipeLines, urgent...)
		}
		leftOut := tuiBox("PR Pipeline", pipeRight, pipeLines, colW, pal)

		// Pending Owner Asks & Agent Questions.
		askBoxStart := len(leftOut)
		var askLines []string
		var askZones []overviewAskLine
		for _, q := range m.snap.questions {
			if q.Answer != "" {
				continue
			}
			target := tuiAskTarget{isAgent: false, questionID: q.ID.String()}
			age := tuiAgeFromString(q.Asked, m.snap.now)
			prRef := ""
			if q.PR != "" {
				prRef = " " + pal.cyan + q.PR + pal.reset
			}
			askZones = append(askZones, overviewAskLine{idx: askBoxStart + 1 + len(askLines), target: target})
			askLines = append(askLines, fmt.Sprintf(" %sQ%s%s %s%s%s%s %s",
				pal.yellow+pal.bold, q.ID.String(), pal.reset, pal.dim, age, pal.reset, prRef,
				truncateRunes(q.Question, max(12, innerW-18))))
			if q.Blocks != "" || q.Default != "" {
				sub := ""
				if q.Blocks != "" {
					sub += "blocks:" + q.Blocks
				}
				if q.Default != "" {
					if sub != "" {
						sub += " · "
					}
					sub += "default:" + q.Default
				}
				askZones = append(askZones, overviewAskLine{idx: askBoxStart + 1 + len(askLines), target: target})
				askLines = append(askLines, "   "+pal.dim+truncateRunes(sub, max(12, innerW-4))+pal.reset)
			}
		}
		for _, q := range m.snap.agentQuestions {
			if q.Answer != "" {
				continue
			}
			target := tuiAskTarget{isAgent: true, questionID: q.ID.String()}
			age := tuiAgeFromString(q.Asked, m.snap.now)
			askZones = append(askZones, overviewAskLine{idx: askBoxStart + 1 + len(askLines), target: target})
			askLines = append(askLines, fmt.Sprintf(" %s[%s]%s %s%s%s %s",
				pal.cyan, truncateRunes(cmp.Or(q.Agent, "agent"), 10), pal.reset,
				pal.dim, age, pal.reset, truncateRunes(q.Question, max(12, innerW-20))))
		}
		askRight := fmt.Sprintf("%d owner · %d agent", m.snap.openOwnerAsks, m.snap.openAgentAsks)
		if len(askLines) == 0 {
			if m.snap.questionsErr != "" {
				askRight = "error"
				askLines = append(askLines, " "+pal.red+"Error: "+truncateRunes(m.snap.questionsErr, max(12, innerW-9))+pal.reset)
			} else {
				askLines = append(askLines, " "+pal.green+"✓"+pal.reset+" "+pal.dim+"No unanswered owner or agent questions."+pal.reset)
			}
		} else {
			if m.snap.questionsErr != "" {
				askLines = append([]string{" " + pal.red + "Partial error: " + truncateRunes(m.snap.questionsErr, max(12, innerW-17)) + pal.reset}, askLines...)
				for i := range askZones {
					askZones[i].idx++
				}
			}
			if m.snap.openOwnerAsks > 0 || m.snap.openAgentAsks > 0 {
				if colW < 48 {
					askRight = "a:answer"
				} else {
					askRight = "a:answer · " + askRight
				}
			}
		}
		leftOut = append(leftOut, tuiBox("Pending Asks", askRight, askLines, colW, pal)...)
		return leftOut, askZones
	}

	// ---- Right Column: Fleet Hosts & Hosted Runners ----
	buildRight := func(colW int) []string {
		innerW := colW - 4
		var hostLines []string
		busyCnt, idleCnt, offCnt := 0, 0, 0
		for _, h := range m.snap.hosts {
			icon := pal.dim + "?" + pal.reset
			switch h.Status {
			case "busy":
				icon = pal.green + "●" + pal.reset
				busyCnt++
			case "idle":
				icon = pal.yellow + "○" + pal.reset
				idleCnt++
			case "offline":
				icon = pal.red + "✕" + pal.reset
				offCnt++
			}
			nameW := min(14, max(8, innerW/4))
			if h.Cores > 0 && innerW >= 40 {
				frac := h.BusyCores / float64(h.Cores)
				bar := tuiGradMeter(frac, 8, tuiGradCPU, pal.color)
				info := h.Task
				if info == "" {
					info = h.Status
				}
				infoClr := pal.dim
				if h.IdleWarn {
					infoClr = pal.yellow
				}
				hostLines = append(hostLines, fmt.Sprintf(" %s %-*s %s %s%s%s",
					icon, nameW, truncateRunes(h.Display, nameW), bar, infoClr,
					truncateRunes(info, max(8, innerW-nameW-14)), pal.reset))
			} else {
				info := cmp.Or(h.Task, h.Platform, h.Status)
				hostLines = append(hostLines, fmt.Sprintf(" %s %-*s %s%s%s",
					icon, nameW, truncateRunes(h.Display, nameW), pal.dim,
					truncateRunes(info, max(8, innerW-nameW-5)), pal.reset))
			}
		}
		hostRight := fmt.Sprintf("%d● %d○ %d✕", busyCnt, idleCnt, offCnt)
		if len(hostLines) == 0 {
			if m.snap.stateErr != "" {
				hostRight = "error"
				hostLines = append(hostLines, " "+pal.red+"Error: "+truncateRunes(m.snap.stateErr, max(12, innerW-9))+pal.reset)
			} else {
				hostLines = append(hostLines, " "+pal.dim+"No hosts configured or probed yet."+pal.reset)
			}
		} else if m.snap.stateErr != "" {
			hostLines = append([]string{" " + pal.red + "State error: " + truncateRunes(m.snap.stateErr, max(12, innerW-15)) + pal.reset}, hostLines...)
		}

		// Active workers, certs, runs.
		var actLines []string
		if m.snap.state != nil {
			for _, a := range m.snap.state.Agents {
				if agentWorking(&a) || a.Status == "lost" {
					status := a.Status
					if m.proj != nil && agentStale(&a, m.proj.Cfg) {
						status += " (stale)"
					}
					actLines = append(actLines, fmt.Sprintf(" %sagent%s %-10s %s %s",
						pal.cyan, pal.reset, truncateRunes(a.Name, 10), status,
						truncateRunes(cmp.Or(a.PR+" "+a.Task, a.Machine), max(8, innerW-26))))
				}
			}
			for _, c := range m.snap.state.Certs {
				if c.Status == "running" || c.Status == "queued" {
					actLines = append(actLines, fmt.Sprintf(" %scert%s  #%-4d %-10s %s on %s",
						pal.magenta, pal.reset, c.PR, truncateRunes(c.Target, 10), c.Status, c.Host))
				}
			}
			for _, r := range m.snap.state.Runs {
				if r.Status == "running" {
					actLines = append(actLines, fmt.Sprintf(" %srun%s   %-10s on %s",
						pal.yellow, pal.reset, truncateRunes(cmp.Or(r.Label, r.ID), 10), r.Host))
				}
			}
		}
		if len(actLines) > 0 {
			hostLines = append(hostLines, " "+tuiSectionRule("Active Work", fmt.Sprintf("%d active", len(actLines)), max(12, innerW-1), pal.color))
			hostLines = append(hostLines, actLines[:min(5, len(actLines))]...)
		}
		rightOut := tuiBox("Fleet Hosts", hostRight, hostLines, colW, pal)

		// Hosted Runners Braille area graph (or fallback to recent state.Log).
		var runLines []string
		var hist []state.RunnerSample
		var lg []state.LogEntry
		if m.snap.state != nil {
			hist = m.snap.state.RunnerHistory
			lg = m.snap.state.Log
		}
		if len(hist) > 0 {
			graphW := max(12, innerW-2)
			graphH := 4
			totalSeries := make([]float64, len(hist))
			maxVal := m.snap.runnerLimit
			for i, pt := range hist {
				totalSeries[i] = pt.Running + pt.Waiting
				if totalSeries[i] > maxVal {
					maxVal = totalSeries[i]
				}
			}
			top := tuiNiceTop(max(1.0, maxVal))
			last := hist[len(hist)-1]
			limStr := ""
			if m.snap.runnerLimit > 0 {
				limStr = fmt.Sprintf(" / lim %.0f", m.snap.runnerLimit)
			}
			runLines = append(runLines, fmt.Sprintf(" %sRun:%s %.0f  %sWait:%s %.0f%s  %s(top %.0f)%s",
				pal.green, pal.reset, last.Running, pal.yellow, pal.reset, last.Waiting, limStr, pal.dim, top, pal.reset))
			for _, gl := range RenderBrailleGraph(totalSeries, top, graphW, graphH, tuiGradCPU, pal.color) {
				runLines = append(runLines, " "+gl)
			}
			axis := fmt.Sprintf(" %s%s → %s (%d pts)%s", pal.dim, hist[0].At, last.At, len(hist), pal.reset)
			runLines = append(runLines, axis)
			rightOut = append(rightOut, tuiBox("Hosted Runners", fmt.Sprintf("%.0f run · %.0f wait", last.Running, last.Waiting), runLines, colW, pal)...)
		} else {
			// Fallback to recent coordinator log activity.
			actRight := fmt.Sprintf("%d log", len(lg))
			if len(lg) == 0 {
				if m.snap.stateErr != "" {
					actRight = "error"
					runLines = append(runLines, " "+pal.red+"Error: "+truncateRunes(m.snap.stateErr, max(12, innerW-9))+pal.reset)
				} else {
					runLines = append(runLines, " "+pal.dim+"No runner history or coordinator log yet."+pal.reset)
				}
			} else {
				start := max(0, len(lg)-5)
				for i := len(lg) - 1; i >= start; i-- {
					e := lg[i]
					runLines = append(runLines, fmt.Sprintf(" %s%s%s %s",
						pal.dim, truncateRunes(e.At, 16), pal.reset, truncateRunes(e.Text, max(8, innerW-19))))
				}
			}
			rightOut = append(rightOut, tuiBox("Recent Activity", actRight, runLines, colW, pal)...)
		}
		return rightOut
	}

	topOffset := len(all)
	var leftAsks []overviewAskLine
	var askColSpan tuiColSpan
	if width >= 100 {
		leftW := (width - 1) / 2
		rightW := width - 1 - leftW
		leftLines, asks := buildLeft(leftW)
		leftAsks = asks
		askColSpan = tuiColSpan{start: 1, end: leftW}
		all = append(all, tuiSideBySide(leftLines, buildRight(rightW), leftW, rightW)...)
	} else {
		leftLines, asks := buildLeft(width)
		leftAsks = asks
		askColSpan = tuiColSpan{start: 1, end: width}
		all = append(all, leftLines...)
		all = append(all, buildRight(width)...)
	}

	sliced, hint := tuiSliceScrollable(all, &m.scroll[tuiTabOverview], bodyH)
	sc := m.scroll[tuiTabOverview]
	if dashAllIdx >= 0 && dashAllIdx >= sc && dashAllIdx < sc+len(sliced) {
		m.layout.dashLinkRow = bodyStartRow + (dashAllIdx - sc)
		m.layout.dashLinkCols = tuiColSpan{start: 2, end: max(2, width-1)}
	}
	for _, al := range leftAsks {
		lineInAll := topOffset + al.idx
		if lineInAll >= sc && lineInAll < sc+len(sliced) {
			m.layout.overviewAsks = append(m.layout.overviewAsks, tuiAskHitZone{
				row:    bodyStartRow + (lineInAll - sc),
				col:    askColSpan,
				target: al.target,
			})
		}
	}
	return sliced, hint
}

// ---------------------------------------------------------------- Tab 2: PRs

func (m *tuiModel) renderPRsTab(width, bodyH, bodyStartRow int, pal tuiPalette) ([]string, string) {
	if !m.snap.loadedLocal {
		body := []string{" " + pal.yellow + "Loading pull requests..." + pal.reset}
		return tuiBox("Pull Requests", "loading...", body, width, pal), ""
	}
	prs := m.filteredPRs()
	innerW := width - 4

	drawerH := 0
	if m.detailOpen[tuiTabPRs] && len(prs) > 0 && bodyH >= 12 {
		drawerH = min(8, max(5, bodyH/3))
	}
	listBoxH := max(5, bodyH-drawerH)

	var body []string
	var scrollHint string
	prErr := tuiJoinNonEmpty("; ", m.snap.stateErr, m.snap.triageErr)
	partialErr := tuiJoinNonEmpty("; ", m.snap.stateErr, m.snap.triageErr, m.snap.trainErr)
	rightNote := fmt.Sprintf("%d PRs · filter:%s · sort:%s", len(prs), m.prFilter(), m.prSort())
	if len(prs) == 0 {
		if prErr != "" {
			rightNote = fmt.Sprintf("error · filter:%s · sort:%s", m.prFilter(), m.prSort())
			body = append(body, " "+pal.red+"Error loading PR data: "+truncateRunes(prErr, max(12, innerW-25))+pal.reset)
		} else {
			body = append(body, fmt.Sprintf(" %sNo PRs match filter %q (press f to cycle filters).%s", pal.dim, m.prFilter(), pal.reset))
		}
	} else {
		extraRows := 0
		if partialErr != "" {
			body = append(body, " "+pal.red+"Partial load error: "+truncateRunes(partialErr, max(12, innerW-22))+pal.reset)
			extraRows = 1
		}
		visRows := max(1, listBoxH-3-extraRows) // box top + header + box bottom + optional error banner
		m.clampScroll(tuiTabPRs, len(prs), visRows)
		start := m.scroll[tuiTabPRs]
		end := min(len(prs), start+visRows)
		m.layout.setList(tuiTabPRs, bodyStartRow+2+extraRows, start, end-start)
		if len(prs) > visRows {
			scrollHint = fmt.Sprintf("↕ %d-%d/%d", start+1, end, len(prs))
		}

		switch {
		case width >= 108:
			// Wide: PR, Title, Stage, Stack/Queue, CI/Checks, Review, Cert, Host, Note
			titleW := max(16, min(32, innerW-74))
			noteW := max(8, innerW-titleW-68)
			body = append(body, fmt.Sprintf(" %s%-6s %-*s %-10s %-11s %-8s %-10s %-8s %-9s %s%s",
				pal.bold, "PR", titleW, "TITLE", "STAGE", "STACK/Q", "CI", "REVIEW", "CERT", "HOST", "NOTE", pal.reset))
			for i := start; i < end; i++ {
				p := prs[i]
				sq := tuiPRStackQueueCell(p)
				ci := tuiPRCICell(p, pal)
				rev := tuiPRReviewCell(p, pal)
				cert := tuiPRCertCell(p, pal)
				stage := tuiStageBadge(truncateRunes(cmp.Or(p.Stage, p.Bucket), 10), pal)
				line := fmt.Sprintf(" #%-5d %-*s %s %-11s %s %s %s %-9s %s",
					p.Number,
					titleW, truncateRunes(p.Title, titleW),
					tuiFit(stage, 10),
					truncateRunes(sq, 11),
					tuiFit(ci, 8),
					tuiFit(rev, 10),
					tuiFit(cert, 8),
					truncateRunes(cmp.Or(p.Machine, "-"), 9),
					truncateRunes(p.Note, noteW))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabPRs], pal))
			}
		case width >= 68:
			// Medium: PR, Title, Stage, CI, Cert, Host
			titleW := max(14, innerW-44)
			body = append(body, fmt.Sprintf(" %s%-6s %-*s %-10s %-8s %-8s %-9s%s",
				pal.bold, "PR", titleW, "TITLE", "STAGE", "CI", "CERT", "HOST", pal.reset))
			for i := start; i < end; i++ {
				p := prs[i]
				stage := tuiStageBadge(truncateRunes(cmp.Or(p.Stage, p.Bucket), 10), pal)
				ci := tuiPRCICell(p, pal)
				cert := tuiPRCertCell(p, pal)
				line := fmt.Sprintf(" #%-5d %-*s %s %s %s %-9s",
					p.Number,
					titleW, truncateRunes(p.Title, titleW),
					tuiFit(stage, 10),
					tuiFit(ci, 8),
					tuiFit(cert, 8),
					truncateRunes(cmp.Or(p.Machine, "-"), 9))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabPRs], pal))
			}
		default:
			// Mobile: PR, Stage, CI, Title
			titleW := max(8, innerW-24)
			body = append(body, fmt.Sprintf(" %s%-5s %-8s %-6s %s%s", pal.bold, "PR", "STAGE", "CI", "TITLE", pal.reset))
			for i := start; i < end; i++ {
				p := prs[i]
				stage := tuiStageBadge(truncateRunes(cmp.Or(p.Stage, p.Bucket), 8), pal)
				ci := tuiPRCICell(p, pal)
				line := fmt.Sprintf(" #%-4d %s %s %s",
					p.Number, tuiFit(stage, 8), tuiFit(ci, 6), truncateRunes(p.Title, titleW))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabPRs], pal))
			}
		}
	}

	if scrollHint != "" {
		rightNote = scrollHint + " · " + rightNote
	}
	out := tuiBox("Pull Requests", rightNote, body, width, pal)

	if drawerH > 0 && len(prs) > 0 {
		p := prs[min(m.cursor[tuiTabPRs], len(prs)-1)]
		var dLines []string
		headShort := p.Head
		if len(headShort) > 9 {
			headShort = headShort[:9]
		}
		dLines = append(dLines, fmt.Sprintf(" %sBranch:%s %s  %sHead:%s %s  %sAuthor:%s %s",
			pal.dim, pal.reset, cmp.Or(p.Branch, "-"),
			pal.dim, pal.reset, cmp.Or(headShort, "-"),
			pal.dim, pal.reset, cmp.Or(p.Author, "-")))
		var mid []string
		if len(p.Issues) > 0 {
			iss := make([]string, len(p.Issues))
			for i, n := range p.Issues {
				iss[i] = fmt.Sprintf("#%d", n)
			}
			mid = append(mid, pal.dim+"Issues:"+pal.reset+" "+strings.Join(iss, " "))
		}
		if len(p.Failing) > 0 {
			mid = append(mid, pal.red+"Failing:"+pal.reset+" "+strings.Join(p.Failing, ", "))
		}
		if len(p.Conflicts) > 0 {
			cs := make([]string, len(p.Conflicts))
			for i, c := range p.Conflicts {
				cs[i] = fmt.Sprintf("#%d", c.Other)
			}
			mid = append(mid, pal.red+"Conflicts:"+pal.reset+" "+strings.Join(cs, ", "))
		}
		if len(mid) > 0 {
			dLines = append(dLines, " "+strings.Join(mid, "  "))
		}
		if p.Train != nil {
			dLines = append(dLines, fmt.Sprintf(" %sTrain:%s %s  wt:%s  %s",
				pal.dim, pal.reset, p.Train.Stage, p.Train.Worktree, p.Train.Note))
		}
		if len(p.Certs) > 0 {
			var cp []string
			for _, c := range p.Certs {
				cp = append(cp, fmt.Sprintf("%s:%s(%s)", c.Target, c.Status, c.Host))
			}
			dLines = append(dLines, " "+pal.dim+"Certs:"+pal.reset+" "+strings.Join(cp, ", "))
		}
		maxD := max(1, drawerH-2)
		if len(dLines) > maxD {
			dLines = dLines[:maxD]
		}
		out = append(out, tuiBox(fmt.Sprintf("PR #%d Preview", p.Number), "Enter: full log view · Esc: close", dLines, width, pal)...)
	}

	return out, scrollHint
}

func tuiPRStackQueueCell(p tuiPRRow) string {
	if p.Queue != "" {
		return "Q:" + strings.ToLower(p.Queue)
	}
	if p.Stack != nil {
		if p.Stack.Unknown {
			return "stk:?"
		}
		return fmt.Sprintf("s#%d %d/%d", p.Stack.Number, p.Stack.Position, p.Stack.Size)
	}
	if p.Auto {
		return "auto"
	}
	if p.LaneHolder {
		return "lane"
	}
	return "-"
}

func tuiPRCICell(p tuiPRRow, pal tuiPalette) string {
	if len(p.Failing) > 0 {
		return fmt.Sprintf("%s%d fail%s", pal.red, len(p.Failing), pal.reset)
	}
	switch strings.ToUpper(p.Rollup) {
	case "SUCCESS":
		return pal.green + "✓ pass" + pal.reset
	case "FAILURE", "ERROR":
		return pal.red + "✕ fail" + pal.reset
	case "PENDING", "EXPECTED":
		return pal.yellow + "… pend" + pal.reset
	default:
		return pal.dim + "-" + pal.reset
	}
}

func tuiPRReviewCell(p tuiPRRow, pal tuiPalette) string {
	if p.ReviewRounds == 0 && p.Unresolved == 0 && !p.CopilotOnHead {
		return pal.dim + "-" + pal.reset
	}
	clr := pal.dim
	if p.ReviewRounds >= 4 || p.Unresolved > 0 {
		clr = pal.yellow
	} else if p.CopilotOnHead {
		clr = pal.green
	}
	mark := "·"
	if p.CopilotOnHead {
		mark = "✓"
	}
	return fmt.Sprintf("%s%s r%d t%d%s", clr, mark, p.ReviewRounds, p.Unresolved, pal.reset)
}

func tuiPRCertCell(p tuiPRRow, pal tuiPalette) string {
	if len(p.Certs) == 0 && len(p.Local) == 0 {
		return pal.dim + "-" + pal.reset
	}
	passed, failed, running := 0, 0, 0
	for _, st := range p.Local {
		switch strings.ToUpper(st) {
		case "SUCCESS":
			passed++
		case "FAILURE", "ERROR":
			failed++
		case "PENDING":
			running++
		}
	}
	for _, c := range p.Certs {
		switch c.Status {
		case "running", "queued":
			running++
		case "failed", "error", "fail":
			failed++
		case "passed", "ok", "success", "pass":
			if len(p.Local) == 0 {
				passed++
			}
		}
	}
	switch {
	case failed > 0:
		return fmt.Sprintf("%s%d✗%s", pal.red, failed, pal.reset)
	case running > 0:
		return fmt.Sprintf("%s%d…%s", pal.cyan, running, pal.reset)
	case passed > 0:
		return fmt.Sprintf("%s%d✓%s", pal.green, passed, pal.reset)
	default:
		return pal.dim + "-" + pal.reset
	}
}

// ---------------------------------------------------------------- Tab 3: Issues

func (m *tuiModel) renderIssuesTab(width, bodyH, bodyStartRow int, pal tuiPalette) ([]string, string) {
	if !m.snap.loadedLocal {
		body := []string{" " + pal.yellow + "Loading issue queue..." + pal.reset}
		return tuiBox("Issue Queue", "loading...", body, width, pal), ""
	}
	issues := m.filteredIssues()
	innerW := width - 4

	drawerH := 0
	if m.detailOpen[tuiTabIssues] && len(issues) > 0 && bodyH >= 12 {
		drawerH = min(8, max(5, bodyH/3))
	}
	listBoxH := max(5, bodyH-drawerH)

	var body []string
	var scrollHint string
	extraHeaderRows := 0

	// Honest loading / refreshing / source / error notice row.
	issuesLoading := m.snap.issuesSource == "loading" || (m.refreshingGH && !m.snap.issuesLoaded)
	issuesErrored := m.snap.issuesSource == "error" || (m.snap.issuesErr != "" && !m.refreshingGH)
	switch {
	case issuesLoading:
		if len(issues) > 0 {
			body = append(body, " "+pal.yellow+"Loading issue queue from GitHub..."+pal.reset+pal.dim+" (showing local/triage)"+pal.reset)
		} else {
			body = append(body, " "+pal.yellow+"Loading issue queue from GitHub..."+pal.reset)
		}
		extraHeaderRows = 1
	case issuesErrored:
		msg := cmp.Or(m.snap.issuesErr, "GitHub fetch failed")
		suffix := ""
		if m.snap.issuesLoaded && len(m.snap.issues) > 0 {
			suffix = pal.dim + " (showing cached github)" + pal.reset
		} else if len(issues) > 0 {
			suffix = pal.dim + " (showing local/triage)" + pal.reset
		}
		body = append(body, " "+pal.red+"gh error: "+truncateRunes(msg, max(12, innerW-12))+pal.reset+suffix)
		extraHeaderRows = 1
	case m.snap.issuesSource == "local/triage":
		body = append(body, " "+pal.dim+"source: local/triage — press R to fetch GitHub issues"+pal.reset)
		extraHeaderRows = 1
	case m.snap.issuesSource == "github" && m.refreshingGH:
		body = append(body, " "+pal.yellow+"Refreshing GitHub issues..."+pal.reset+pal.dim+" (showing cached)"+pal.reset)
		extraHeaderRows = 1
	}

	if issuesLoading && len(issues) == 0 {
		// Keep honest loading message without fake empty state.
	} else if issuesErrored && len(issues) == 0 && !(m.snap.issuesLoaded && len(m.snap.issues) > 0) {
		// Keep honest error message without fake "No issues match filter" empty state.
	} else if len(issues) == 0 {
		if m.snap.triageErr != "" && m.snap.issuesSource == "local/triage" {
			body = append(body, " "+pal.red+"Error reading local triage: "+truncateRunes(m.snap.triageErr, max(12, innerW-30))+pal.reset)
		} else {
			body = append(body, fmt.Sprintf(" %sNo issues match filter %q (press f to cycle filters).%s", pal.dim, m.issueFilter(), pal.reset))
		}
	} else {
		visRows := max(1, listBoxH-3-extraHeaderRows)
		m.clampScroll(tuiTabIssues, len(issues), visRows)
		start := m.scroll[tuiTabIssues]
		end := min(len(issues), start+visRows)
		m.layout.setList(tuiTabIssues, bodyStartRow+2+extraHeaderRows, start, end-start)
		if len(issues) > visRows {
			scrollHint = fmt.Sprintf("↕ %d-%d/%d", start+1, end, len(issues))
		}

		switch {
		case width >= 96:
			titleW := max(20, innerW-52)
			body = append(body, fmt.Sprintf(" %s%-6s %-16s %-12s %-14s %s%s",
				pal.bold, "ISSUE", "ELIGIBILITY", "AUTHOR", "LABELS", "TITLE", pal.reset))
			for i := start; i < end; i++ {
				is := issues[i]
				badge := tuiIssueEligBadge(is, pal)
				labs := strings.Join(is.Labels, ",")
				line := fmt.Sprintf(" #%-5d %s %-12s %-14s %s",
					is.Number,
					tuiFit(badge, 16),
					truncateRunes(cmp.Or(is.Author, "-"), 12),
					truncateRunes(cmp.Or(labs, "-"), 14),
					truncateRunes(is.Title, titleW))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabIssues], pal))
			}
		case width >= 60:
			titleW := max(14, innerW-25)
			body = append(body, fmt.Sprintf(" %s%-6s %-16s %s%s", pal.bold, "ISSUE", "ELIGIBILITY", "TITLE", pal.reset))
			for i := start; i < end; i++ {
				is := issues[i]
				badge := tuiIssueEligBadge(is, pal)
				line := fmt.Sprintf(" #%-5d %s %s",
					is.Number, tuiFit(badge, 16), truncateRunes(is.Title, titleW))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabIssues], pal))
			}
		default:
			titleW := max(8, innerW-18)
			body = append(body, fmt.Sprintf(" %s%-5s %-10s %s%s", pal.bold, "NUM", "STATUS", "TITLE", pal.reset))
			for i := start; i < end; i++ {
				is := issues[i]
				badge := tuiIssueEligBadge(is, pal)
				line := fmt.Sprintf(" #%-4d %s %s",
					is.Number, tuiFit(badge, 10), truncateRunes(is.Title, titleW))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabIssues], pal))
			}
		}
	}

	var rightNote string
	switch {
	case issuesLoading && len(issues) == 0:
		rightNote = fmt.Sprintf("loading · filter:%s", m.issueFilter())
	case issuesLoading:
		rightNote = fmt.Sprintf("%d local · filter:%s · loading", len(issues), m.issueFilter())
	case issuesErrored && len(issues) == 0 && !(m.snap.issuesLoaded && len(m.snap.issues) > 0):
		rightNote = fmt.Sprintf("error · filter:%s", m.issueFilter())
	case issuesErrored:
		rightNote = fmt.Sprintf("%d cached · filter:%s · error", len(issues), m.issueFilter())
	case m.refreshingGH && m.snap.issuesSource == "github":
		rightNote = fmt.Sprintf("%d issues · filter:%s · refreshing", len(issues), m.issueFilter())
	default:
		rightNote = fmt.Sprintf("%d issues · filter:%s · %s", len(issues), m.issueFilter(), m.snap.issuesSource)
	}
	if scrollHint != "" {
		rightNote = scrollHint + " · " + rightNote
	}
	out := tuiBox("Issue Queue", rightNote, body, width, pal)

	if drawerH > 0 && len(issues) > 0 {
		is := issues[min(m.cursor[tuiTabIssues], len(issues)-1)]
		var dLines []string
		dLines = append(dLines, fmt.Sprintf(" %s#%d%s %s", pal.bold, is.Number, pal.reset, truncateRunes(is.Title, max(12, innerW-10))))
		reason := is.Eligibility
		if is.EligDetail != "" {
			reason += " (" + is.EligDetail + ")"
		}
		dLines = append(dLines, fmt.Sprintf(" %sEligibility:%s %s  %sAuthor:%s %s  %sHost/Agent:%s %s",
			pal.dim, pal.reset, reason,
			pal.dim, pal.reset, cmp.Or(is.Author, "-"),
			pal.dim, pal.reset, cmp.Or(is.AssignedHost, is.ActiveAgent, "-")))
		if len(is.Labels) > 0 {
			dLines = append(dLines, " "+pal.dim+"Labels:"+pal.reset+" "+strings.Join(is.Labels, ", "))
		}
		if len(is.LinkedPRs) > 0 {
			var prParts []string
			for _, n := range is.LinkedPRs {
				if pr, ok := m.findPR(n); ok {
					prParts = append(prParts, fmt.Sprintf("#%d(%s)", n, cmp.Or(pr.Stage, pr.Bucket)))
				} else {
					prParts = append(prParts, fmt.Sprintf("#%d", n))
				}
			}
			dLines = append(dLines, " "+pal.dim+"Linked PRs:"+pal.reset+" "+strings.Join(prParts, ", "))
		}
		if is.URL != "" {
			dLines = append(dLines, " "+pal.dim+"URL:"+pal.reset+" "+is.URL)
		}
		maxD := max(1, drawerH-2)
		if len(dLines) > maxD {
			dLines = dLines[:maxD]
		}
		out = append(out, tuiBox(fmt.Sprintf("Issue #%d Details", is.Number), "Esc: close", dLines, width, pal)...)
	}

	return out, scrollHint
}

func tuiIssueEligBadge(is tuiIssueRow, pal tuiPalette) string {
	lbl := is.Eligibility
	switch is.Eligibility {
	case "ASSIGNED":
		if is.AssignedHost != "" {
			lbl = "ASSIGNED:" + is.AssignedHost
		}
	case "IN-PR":
		if len(is.LinkedPRs) > 0 {
			lbl = fmt.Sprintf("IN-PR #%d", is.LinkedPRs[0])
		}
	case "ACTIVE":
		if is.ActiveAgent != "" {
			lbl = "ACTIVE:" + is.ActiveAgent
		}
	}
	if !pal.color {
		return lbl
	}
	clr := pal.dim
	switch is.Eligibility {
	case "ELIGIBLE":
		clr = pal.green
	case "PRIORITY":
		clr = pal.yellow + pal.bold
	case "IN-PR", "ACTIVE":
		clr = pal.cyan
	case "ASSIGNED":
		clr = pal.magenta
	case "CREATOR-ONLY":
		clr = pal.yellow
	case "PARKED":
		clr = pal.dim
	}
	return clr + lbl + pal.reset
}

// ---------------------------------------------------------------- Tab 4: Hosts

func (m *tuiModel) renderHostsTab(width, bodyH, bodyStartRow int, pal tuiPalette) ([]string, string) {
	if !m.snap.loadedLocal {
		topBox := tuiBox("Fleet Summary", "loading...", []string{" " + pal.yellow + "Loading local coordinator state..." + pal.reset}, width, pal)
		hostBox := tuiBox("Managed Hosts", "loading...", []string{" " + pal.yellow + "Loading managed hosts..." + pal.reset}, width, pal)
		return append(topBox, hostBox...), ""
	}
	hosts := m.snap.hosts
	innerW := width - 4

	// Top fleet strip.
	busyCnt, idleCnt, offCnt, unkCnt := 0, 0, 0, 0
	totalBusyCores, totalCfgCores := 0.0, 0
	for _, h := range hosts {
		switch h.Status {
		case "busy":
			busyCnt++
		case "idle":
			idleCnt++
		case "offline":
			offCnt++
		default:
			unkCnt++
		}
		totalBusyCores += h.BusyCores
		totalCfgCores += h.Cores
	}
	var topLines []string
	coreBar := ""
	if totalCfgCores > 0 {
		barW := min(16, max(6, innerW-50))
		frac := totalBusyCores / float64(totalCfgCores)
		coreBar = fmt.Sprintf("  %s %4.1f/%dc", tuiGradMeter(frac, barW, tuiGradCPU, pal.color), totalBusyCores, totalCfgCores)
	}
	hostsAt := ""
	if m.snap.state != nil {
		hostsAt = m.snap.state.HostsAt
	}
	probeAge := tuiAgeFromString(hostsAt, m.snap.now)
	hbStr := "hb:never"
	if m.snap.supHeartbeatAgeMin >= 0 {
		hbStr = fmt.Sprintf("hb:%dm", m.snap.supHeartbeatAgeMin)
	}
	topLines = append(topLines, fmt.Sprintf(" %s%d●%s %s%d○%s %s%d✕%s %s%d?%s%s  %sprobe:%s %s%s",
		pal.green, busyCnt, pal.reset,
		pal.yellow, idleCnt, pal.reset,
		pal.red, offCnt, pal.reset,
		pal.dim, unkCnt, pal.reset,
		coreBar, pal.dim, probeAge, hbStr, pal.reset))
	if m.snap.stateErr != "" {
		topLines = append(topLines, " "+pal.red+"Error loading state: "+truncateRunes(m.snap.stateErr, max(12, innerW-22))+pal.reset)
	}
	if m.snap.state != nil && len(m.snap.state.ControllerLocks) > 0 {
		topLines = append(topLines, " "+pal.yellow+"Controller locks:"+pal.reset+" "+strings.Join(m.snap.state.ControllerLocks, ", "))
	}
	if m.snap.state != nil && len(m.snap.state.RunnerHistory) > 0 && innerW >= 30 {
		hist := m.snap.state.RunnerHistory
		vals := make([]float64, len(hist))
		mx := m.snap.runnerLimit
		for i, pt := range hist {
			vals[i] = pt.Running + pt.Waiting
			if vals[i] > mx {
				mx = vals[i]
			}
		}
		sparkW := min(32, max(10, innerW-24))
		spark := RenderBrailleGraph(vals, tuiNiceTop(max(1.0, mx)), sparkW, 1, tuiGradCPU, pal.color)
		if len(spark) > 0 {
			last := hist[len(hist)-1]
			topLines = append(topLines, fmt.Sprintf(" %sRunners:%s %s %.0fr/%.0fw",
				pal.dim, pal.reset, spark[0], last.Running, last.Waiting))
		}
	}
	topRight := fmt.Sprintf("%d hosts", len(hosts))
	if m.snap.stateErr != "" {
		topRight = "state error"
	}
	topBox := tuiBox("Fleet Summary", topRight, topLines, width, pal)

	remH := max(4, bodyH-len(topBox))
	showDetail := len(hosts) > 0 && ((m.detailOpen[tuiTabHosts] && remH >= 9) || remH >= 14)
	envLines := m.renderHostsRemoteEnvLines(hosts, innerW, pal)
	showWorkers := ((m.snap.state != nil && (len(m.snap.state.Agents) > 0 || len(m.snap.state.Runs) > 0)) || len(envLines) > 0) && remH >= 20

	detailH := 0
	if showDetail {
		detailH = min(9, max(5, remH/3))
	}
	workersH := 0
	if showWorkers {
		workersH = min(6, max(4, remH/4))
	}
	listBoxH := max(4, remH-detailH-workersH)

	var hostBody []string
	var scrollHint string
	listRight := fmt.Sprintf("%d hosts", len(hosts))
	if len(hosts) == 0 {
		if m.snap.stateErr != "" {
			listRight = "error"
			hostBody = append(hostBody, " "+pal.red+"Error loading host state: "+truncateRunes(m.snap.stateErr, max(12, innerW-28))+pal.reset)
		} else {
			hostBody = append(hostBody, " "+pal.dim+"No hosts configured or probed."+pal.reset)
		}
	} else {
		visRows := max(1, listBoxH-3)
		m.clampScroll(tuiTabHosts, len(hosts), visRows)
		start := m.scroll[tuiTabHosts]
		end := min(len(hosts), start+visRows)
		m.layout.setList(tuiTabHosts, bodyStartRow+len(topBox)+2, start, end-start)
		if len(hosts) > visRows {
			scrollHint = fmt.Sprintf("↕ %d-%d/%d", start+1, end, len(hosts))
		}

		if width >= 88 {
			taskW := max(16, innerW-62)
			hostBody = append(hostBody, fmt.Sprintf(" %s%-2s %-14s %-12s %-12s %-16s %s%s",
				pal.bold, "ST", "HOST", "PLATFORM", "ROLES", "CORES/LEASES", "TASK / IDLE", pal.reset))
			for i := start; i < end; i++ {
				h := hosts[i]
				icon := tuiHostIcon(h.Status, pal)
				roles := strings.Join(h.Roles, ",")
				meter := tuiHostCoresCell(h, 8, pal)
				task := cmp.Or(h.Task, h.Status)
				taskClr := ""
				if h.IdleWarn {
					taskClr = pal.yellow
				}
				line := fmt.Sprintf(" %s %-14s %-12s %-12s %s %s%s%s",
					icon,
					truncateRunes(h.Display, 14),
					truncateRunes(cmp.Or(h.Platform, "-"), 12),
					truncateRunes(cmp.Or(roles, "-"), 12),
					tuiFit(meter, 16),
					taskClr, truncateRunes(task, taskW), pal.reset)
				hostBody = append(hostBody, tuiSelectRow(line, i == m.cursor[tuiTabHosts], pal))
			}
		} else {
			taskW := max(10, innerW-24)
			hostBody = append(hostBody, fmt.Sprintf(" %s%-2s %-12s %-6s %s%s", pal.bold, "ST", "HOST", "CORES", "TASK", pal.reset))
			for i := start; i < end; i++ {
				h := hosts[i]
				icon := tuiHostIcon(h.Status, pal)
				cStr := "-"
				if h.Cores > 0 {
					cStr = fmt.Sprintf("%.0f/%d", h.BusyCores, h.Cores)
				}
				line := fmt.Sprintf(" %s %-12s %-6s %s",
					icon, truncateRunes(h.Display, 12), cStr, truncateRunes(cmp.Or(h.Task, h.Status), taskW))
				hostBody = append(hostBody, tuiSelectRow(line, i == m.cursor[tuiTabHosts], pal))
			}
		}
	}

	out := append([]string{}, topBox...)
	if scrollHint != "" {
		listRight = scrollHint + " · " + listRight
	}
	out = append(out, tuiBox("Managed Hosts", listRight, hostBody, width, pal)...)

	if detailH > 0 && len(hosts) > 0 {
		h := hosts[min(m.cursor[tuiTabHosts], len(hosts)-1)]
		var dLines []string
		sshDisp := cmp.Or(h.SSH, "local")
		dLines = append(dLines, fmt.Sprintf(" %sSSH:%s %s  %sCores:%s %d  %sSlots:%s %d  %sCertPrio:%s %s  %sRemoteAgents:%s %v  %sIdleAlert:%s %v",
			pal.dim, pal.reset, sshDisp,
			pal.dim, pal.reset, h.Cores,
			pal.dim, pal.reset, h.Slots,
			pal.dim, pal.reset, cmp.Or(h.CertPriority, "-"),
			pal.dim, pal.reset, h.RemoteAgents,
			pal.dim, pal.reset, h.IdleAlert))
		if h.Probe != nil {
			if len(h.Probe.Locks) > 0 {
				dLines = append(dLines, " "+pal.yellow+"Locks:"+pal.reset+" "+strings.Join(h.Probe.Locks, ", "))
			}
			for _, l := range h.Probe.Leases {
				flags := ""
				if l.Detached {
					flags += " [detached]"
				}
				if l.Restarting {
					flags += " [restarting]"
				}
				if len(l.Warnings) > 0 {
					flags += " !" + strings.Join(l.Warnings, ";")
				}
				dLines = append(dLines, fmt.Sprintf(" %s%-7s%s %.1fc %-5s %sm  %s%s%s",
					pal.cyan, l.State, pal.reset, l.Cores, cmp.Or(l.Mem, "-"), l.Minutes.String(),
					l.Label, pal.dim, flags+pal.reset))
			}
			if len(h.Probe.Leases) == 0 && h.Probe.Summary != "" {
				dLines = append(dLines, " "+pal.dim+"Summary:"+pal.reset+" "+h.Probe.Summary)
			}
		}
		if len(h.Certs) > 0 || len(h.Runs) > 0 || len(h.Agents) > 0 {
			var parts []string
			for _, c := range h.Certs {
				parts = append(parts, fmt.Sprintf("cert #%d %s:%s", c.PR, c.Target, c.Status))
			}
			for _, r := range h.Runs {
				parts = append(parts, fmt.Sprintf("run %s:%s", cmp.Or(r.Label, r.ID), r.Status))
			}
			for _, a := range h.Agents {
				parts = append(parts, fmt.Sprintf("agent %s:%s", a.Name, a.Status))
			}
			dLines = append(dLines, " "+pal.dim+"Assigned:"+pal.reset+" "+strings.Join(parts, " · "))
		}
		maxD := max(1, detailH-2)
		if len(dLines) > maxD {
			dLines = dLines[:maxD]
		}
		out = append(out, tuiBox("Host Details: "+h.Display, h.Status, dLines, width, pal)...)
	}

	if workersH > 0 {
		var wLines []string
		if m.snap.state != nil {
			for _, a := range m.snap.state.Agents {
				wLines = append(wLines, fmt.Sprintf(" %sagent%s %-12s %-8s %-10s %s",
					pal.cyan, pal.reset, truncateRunes(a.Name, 12), a.Status, truncateRunes(a.Machine, 10),
					truncateRunes(cmp.Or(a.PR+" "+a.Task, a.At), max(10, innerW-42))))
			}
			for _, r := range m.snap.state.Runs {
				wLines = append(wLines, fmt.Sprintf(" %srun%s   %-12s %-8s %-10s %s",
					pal.yellow, pal.reset, truncateRunes(cmp.Or(r.Label, r.ID), 12), r.Status, truncateRunes(r.Host, 10),
					truncateRunes(cmp.Or(r.Cmd, r.At), max(10, innerW-42))))
			}
		}
		wLines = append(wLines, envLines...)
		maxW := max(1, workersH-2)
		if len(wLines) > maxW {
			wLines = wLines[:maxW]
		}
		agCnt, runCnt := 0, 0
		if m.snap.state != nil {
			agCnt = len(m.snap.state.Agents)
			runCnt = len(m.snap.state.Runs)
		}
		out = append(out, tuiBox("Workers, Remote Envs & Runs", fmt.Sprintf("%d agents · %d runs · %d envs", agCnt, runCnt, len(envLines)), wLines, width, pal)...)
	}

	return out, scrollHint
}

func tuiHostIcon(status string, pal tuiPalette) string {
	switch status {
	case "busy":
		return pal.green + "●" + pal.reset
	case "idle":
		return pal.yellow + "○" + pal.reset
	case "offline":
		return pal.red + "✕" + pal.reset
	default:
		return pal.dim + "?" + pal.reset
	}
}

func tuiHostCoresCell(h tuiHostRow, barW int, pal tuiPalette) string {
	if h.Cores <= 0 {
		if h.Probe != nil && len(h.Probe.Leases) > 0 {
			return fmt.Sprintf("%d leases", len(h.Probe.Leases))
		}
		return pal.dim + "-" + pal.reset
	}
	frac := h.BusyCores / float64(h.Cores)
	return tuiGradMeter(frac, barW, tuiGradCPU, pal.color) + fmt.Sprintf(" %.0f/%d", h.BusyCores, h.Cores)
}

// ---------------------------------------------------------------- Tab 5: Events

func (m *tuiModel) renderEventsTab(width, bodyH, bodyStartRow int, pal tuiPalette) ([]string, string) {
	if !m.snap.loadedLocal {
		hdrBox := tuiBox("Events & Asks Status", "loading...", []string{" " + pal.yellow + "Loading local coordinator state..." + pal.reset}, width, pal)
		bodyBox := tuiBox("Stream & Queue", "loading...", []string{" " + pal.yellow + "Loading events & asks..." + pal.reset}, width, pal)
		return append(hdrBox, bodyBox...), ""
	}
	evs := m.filteredEvents()
	innerW := width - 4

	// Consumer cursor header strip.
	supLast := "never"
	if m.snap.journal != nil {
		if c, ok := m.snap.journal.Consumers[eventsDefaultConsumer]; ok && c.LastConsumed != "" {
			supLast = c.LastConsumed
		}
	}
	hbDisp := cmp.Or(m.snap.supHeartbeat, "never")
	var hdrLines []string
	if width < 76 {
		hdrLines = append(hdrLines, fmt.Sprintf(" %ssup:%s %d unseen · %d asks · %d resume",
			pal.bold, pal.reset, m.snap.unseenEvents, m.snap.openOwnerAsks+m.snap.openAgentAsks, m.snap.ownerResumeCount))
	} else {
		hdrLines = append(hdrLines, fmt.Sprintf(" %ssupervisor:%s consumed:%s · %sunseen:%d%s · hb:%s · owner-resumes:%d",
			pal.bold, pal.reset, supLast,
			pal.yellow, m.snap.unseenEvents, pal.reset,
			hbDisp, m.snap.ownerResumeCount))
	}
	if m.snap.openOwnerAsks > 0 || m.snap.openAgentAsks > 0 {
		if width < 76 {
			hdrLines = append(hdrLines, " "+pal.yellow+"Press a on an open ask to answer"+pal.reset)
		} else {
			hdrLines = append(hdrLines, " "+pal.yellow+"Press a or Enter on an open ask to answer interactively"+pal.reset+pal.dim+" (Space: details)"+pal.reset)
		}
	}
	hdrBox := tuiBox("Events & Asks Status", fmt.Sprintf("filter:%s", m.eventFilter()), hdrLines, width, pal)

	remH := max(4, bodyH-len(hdrBox))
	drawerH := 0
	if m.detailOpen[tuiTabEvents] && len(evs) > 0 && remH >= 10 {
		drawerH = min(8, max(5, remH/3))
	}
	listBoxH := max(3, remH-drawerH)

	var body []string
	var scrollHint string
	evErr := tuiJoinNonEmpty("; ", m.snap.journalErr, m.snap.questionsErr, m.snap.stateErr)
	listRight := fmt.Sprintf("%d items", len(evs))
	if len(evs) == 0 {
		if evErr != "" {
			listRight = "error"
			body = append(body, " "+pal.red+"Error loading events: "+truncateRunes(evErr, max(12, innerW-24))+pal.reset)
		} else {
			body = append(body, fmt.Sprintf(" %sNo items match filter %q.%s", pal.dim, m.eventFilter(), pal.reset))
		}
	} else {
		extraRows := 0
		if evErr != "" {
			body = append(body, " "+pal.red+"Partial load error: "+truncateRunes(evErr, max(12, innerW-22))+pal.reset)
			extraRows = 1
		}
		visRows := max(1, listBoxH-2-extraRows)
		m.clampScroll(tuiTabEvents, len(evs), visRows)
		start := m.scroll[tuiTabEvents]
		end := min(len(evs), start+visRows)
		m.layout.setList(tuiTabEvents, bodyStartRow+len(hdrBox)+1+extraRows, start, end-start)
		if len(evs) > visRows {
			scrollHint = fmt.Sprintf("↕ %d-%d/%d", start+1, end, len(evs))
		}

		for i := start; i < end; i++ {
			ev := evs[i]
			badge := tuiEventBadge(ev, pal)
			unseenTag := ""
			if ev.Unseen && ev.Kind == "event" {
				unseenTag = pal.yellow + "UNSEEN " + pal.reset
			}
			atShort := truncateRunes(ev.At, 16)
			if width < 64 {
				msgW := max(10, innerW-15)
				line := fmt.Sprintf(" %s %s%s", tuiFit(badge, 10), unseenTag, truncateRunes(ev.Title, msgW))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabEvents], pal))
			} else {
				prefix := ""
				if ev.Kind == "owner_ask" {
					prefix = ev.ID + " "
				} else if ev.Kind == "agent_ask" && ev.Agent != "" {
					prefix = "[" + ev.Agent + "] "
				}
				msgW := max(12, innerW-34)
				line := fmt.Sprintf(" %s %-16s %s%s%s",
					tuiFit(badge, 12), atShort, unseenTag, prefix, truncateRunes(ev.Title, msgW))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabEvents], pal))
			}
		}
	}

	out := append([]string{}, hdrBox...)
	if scrollHint != "" {
		listRight = scrollHint + " · " + listRight
	}
	out = append(out, tuiBox("Stream & Queue", listRight, body, width, pal)...)

	if drawerH > 0 && len(evs) > 0 {
		ev := evs[min(m.cursor[tuiTabEvents], len(evs)-1)]
		var dLines []string
		meta := fmt.Sprintf(" %sID:%s %s  %sAt:%s %s", pal.dim, pal.reset, cmp.Or(ev.ID, "-"), pal.dim, pal.reset, cmp.Or(ev.At, "-"))
		if ev.Unseen {
			meta += "  " + pal.yellow + "UNSEEN" + pal.reset
		}
		if ev.PR != "" {
			meta += "  " + pal.cyan + ev.PR + pal.reset
		}
		dLines = append(dLines, meta)
		for _, wl := range tuiWrapText(ev.Title, max(12, innerW-2), 2) {
			dLines = append(dLines, " "+wl)
		}
		if ev.Blocks != "" || ev.Default != "" {
			dLines = append(dLines, fmt.Sprintf(" %sBlocks:%s %s  %sDefault:%s %s",
				pal.dim, pal.reset, cmp.Or(ev.Blocks, "-"), pal.dim, pal.reset, cmp.Or(ev.Default, "-")))
		}
		if ev.Answer != "" {
			dLines = append(dLines, fmt.Sprintf(" %sAnswer (%s):%s %s", pal.green, cmp.Or(ev.AnsweredAt, "done"), pal.reset, ev.Answer))
		}
		if ev.URL != "" {
			dLines = append(dLines, " "+pal.dim+"URL:"+pal.reset+" "+ev.URL)
		}
		maxD := max(1, drawerH-2)
		drawerRight := "Esc: close"
		if ev.isOpenAsk() {
			drawerRight = "a/Enter: answer · Esc: close"
			maxContent := max(0, maxD-1)
			if len(dLines) > maxContent {
				dLines = dLines[:maxContent]
			}
			var actionLine string
			if innerW < 38 {
				actionLine = " " + pal.accent + "[a: answer]" + pal.reset
			} else {
				actionLine = " " + pal.accent + "[a: answer]" + pal.reset + " " + pal.dim + "Press a or Enter to reply" + pal.reset
			}
			dLines = append(dLines, actionLine)
			m.layout.detailAnswerRow = bodyStartRow + len(out) + 1 + len(dLines) - 1
			m.layout.detailAnswerSpan = tuiColSpan{start: 2, end: max(2, width-1)}
		} else if len(dLines) > maxD {
			dLines = dLines[:maxD]
		}
		out = append(out, tuiBox("Entry Details", drawerRight, dLines, width, pal)...)
	}

	return out, scrollHint
}

func tuiEventBadge(ev tuiEventRow, pal tuiPalette) string {
	if !pal.color {
		return ev.Badge
	}
	clr := pal.dim
	switch ev.Severity {
	case "critical":
		clr = pal.red + pal.bold
	case "warn":
		clr = pal.yellow
	case "info":
		clr = pal.cyan
	case "ok":
		clr = pal.green
	}
	return clr + ev.Badge + pal.reset
}

// ---------------------------------------------------------------- Help Overlay

func (m *tuiModel) renderHelp(width, bodyH int, pal tuiPalette) ([]string, string) {
	innerW := max(20, width-4)
	rows := []string{
		" " + pal.bold + "Navigation" + pal.reset,
		"   1-7, Tab/Shift+Tab, h/l, ←/→   Switch tabs (Overview, PRs, Issues, Hosts, Events, Reports, Graph)",
		"   j/k, ↑/↓, PgUp/PgDn, g/G       Move selection or scroll vertically",
		"   Enter                          Open full-screen PR/Cert Log View (2:PRs), Answer open ask (5:Events), or Details",
		"   a                              Answer open owner/agent question (1:Overview & 5:Events)",
		"   Space / d                      Toggle stacked inline detail drawer",
		"   Esc / Right-click              Close help, answer modal, PR log view, or detail drawer",
		"",
		" " + pal.bold + "Filters, Refresh & Views" + pal.reset,
		"   f                              Cycle tab filter (or toggle log follow in PR view)",
		"   s                              Cycle sort order on 2:PRs (bucket/number/ci/rounds)",
		"   [ / ] / Tab                    Cycle log files inside full-screen PR Log View",
		"   r                              Reload local state files (and current PR log)",
		"   R                              Refresh live GitHub issues (or weekly report + lifecycle on 6:Reports)",
		"   v / [/] / B                    Reports: toggle eff/flow · cycle week · refresh Azure budget",
		"   a / T / x / H / u              Graph/Train: add · retry · remove · hold · recompute graph (v focus)",
		"   e / x                          Hosts: probe remote agent env · stop remote agent/env",
		"   M                              Open Maintenance & Operator Actions modal (worktree-clean/cancel-stale/yield-runners/triage)",
		"   P                              Switch configured project (~/.config/pr-coordinator)",
		"   o                              Open Web Dashboard in browser (1:Overview)",
		"   p                              Cycle privacy redaction: off → names → all",
		"   ?                              Toggle this help overlay",
		"   q / Ctrl+C                     Quit",
		"",
		" " + pal.bold + "Mouse" + pal.reset,
		"   Left-click                     Select header tab; open Web Dash (1:Overview); select row",
		"   Wheel                          Scroll active list, overview, or log tail",
		"   Right-click                    Back / close overlay",
		"",
		" " + pal.bold + "State Safety" + pal.reset,
		"   Read-only for state.json, locks, format.json, and event cursors; answering a question",
		"   atomically updates questions.json or agent_questions.json under its per-file lock.",
	}
	wrapped := make([]string, 0, len(rows))
	for _, r := range rows {
		if r == "" {
			wrapped = append(wrapped, "")
			continue
		}
		wrapped = append(wrapped, tuiFit(r, innerW))
	}
	boxLines := tuiBox("pr-coord TUI Help", "Esc or ? to close", wrapped, width, pal)
	return tuiSliceScrollable(boxLines, &m.helpScroll, bodyH)
}

// ---------------------------------------------------------------- CLI & interactive event loop

func parseTuiDumpSize(spec string) (int, int, error) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(spec)), "x")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("expected WxH (e.g. 120x36 or 36x20), got %q", spec)
	}
	w, err1 := strconv.Atoi(parts[0])
	h, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || w < 32 || h < 10 || w > 500 || h > 200 {
		return 0, 0, fmt.Errorf("invalid dump size %q (min 32x10, max 500x200)", spec)
	}
	return w, h, nil
}

func parseTuiFlags(cmd string, args []string) (*CommandLine, tuiFlags, error) {
	cl := newCommandLine(cmd, "", "Interactive bedside-styled terminal dashboard for pr-coord.")
	var fl tuiFlags
	cl.StringVar(&fl.tab, "tab", "overview", "initial tab: overview|prs|issues|hosts|events|reports|graph")
	cl.DurationVar(&fl.interval, "interval", 2*time.Second, "local state poll interval (min 250ms)")
	cl.BoolVar(&fl.offline, "offline", false, "skip background gh issue list fetch; render local state only")
	cl.BoolVar(&fl.liveGH, "live-gh", false, "allow live gh issue list in --dump / --dump-ansi mode")
	cl.StringVar(&fl.dump, "dump", "", "render one plain-text frame at `WxH` and exit")
	cl.StringVar(&fl.dumpANSI, "dump-ansi", "", "render one truecolor ANSI frame at `WxH` and exit")
	cl.StringVar(&fl.keys, "keys", "", "replay key/mouse events before headless --dump render")
	cl.BoolVar(&fl.noColor, "no-color", false, "disable ANSI colors (also honors NO_COLOR)")
	cl.BoolVar(&fl.noMouse, "no-mouse", false, "disable SGR mouse tracking")
	cl.IntVar(&fl.privacy, "privacy", 0, "screenshot redaction level: 0 (off), 1 (names), 2 (all)")
	rest, err := cl.Parse(args)
	if err != nil {
		return cl, fl, err
	}
	if len(rest) > 0 {
		return cl, fl, usagef("unexpected arguments: %s", strings.Join(rest, " "))
	}
	if fl.interval < 250*time.Millisecond {
		fl.interval = 250 * time.Millisecond
	}
	if fl.privacy < 0 || fl.privacy > 2 {
		return cl, fl, usagef("--privacy must be 0, 1, or 2")
	}
	if app.Getenv("NO_COLOR") != "" {
		fl.noColor = true
	}
	return cl, fl, nil
}

func tuiMain(args []string) int {
	return tuiLaunch(context.Background(), "tui", tuiLaunchOpts{
		Project:         P.Name,
		ProjectExplicit: true,
		ConfigFile:      P.ConfigFile,
		DataDir:         P.Data,
	}, args)
}

func tuiLaunch(ctx context.Context, cmd string, opts tuiLaunchOpts, args []string) int {
	cl, fl, err := parseTuiFlags(cmd, args)
	if err != nil {
		return cl.Fail(err)
	}

	proj, noConfig, projects, err := tuiResolveProject(opts)
	if err != nil {
		return fail(err)
	}

	m := newTuiModel(proj, noConfig, projects, fl)
	now := app.Clock.Now()
	m.loadLocalInitial(now)

	// Headless snapshot mode (--dump or --dump-ansi): strictly synchronous,
	// zero lingering goroutines.
	dumpSpec := fl.dump
	dumpANSI := false
	if fl.dumpANSI != "" {
		dumpSpec = fl.dumpANSI
		dumpANSI = true
	}
	if dumpSpec != "" {
		w, h, err := parseTuiDumpSize(dumpSpec)
		if err != nil {
			return fail(fmt.Errorf("pr-coord %s: %v", cmd, err))
		}
		if m.snap.dashURL != "" {
			m.dashStatus = "configured"
		}
		refreshDumpIssues := func(p *Project, noCfg, offline bool) {
			if !fl.liveGH || offline || noCfg || p.Repo == "" {
				return
			}
			issues, viewer, err := tuiFetchGitHubIssues(ctx, app.Runner, app.Environ, p, m.snap.triage, m.snap.state.Agents, m.viewerCache)
			m.viewerCache = viewer
			if err != nil {
				m.snap.issuesSource = "error"
				m.snap.issuesErr = err.Error()
			} else {
				m.snap.issues = issues
				m.snap.issuesSource = "github"
				m.snap.issuesViewer = viewer
				m.snap.issuesLoaded = true
			}
			m.snapSeq++
		}
		refreshDumpIssues(proj, noConfig, fl.offline)

		// Render once before replaying keys so m.layout has hit zones for any mouse events in --keys.
		useColor := dumpANSI && !fl.noColor
		if fl.keys != "" {
			_ = m.renderFrame(w, h, useColor)
			for _, ev := range tuiDecodeKeys(fl.keys) {
				act := m.handleKey(ev)
				if act.switchProject && len(m.projects) > 0 {
					nextName := m.projects[m.projIdx]
					if np, err := NewProject(nextName, ProjectOpts{ReadConfig: true}); err == nil {
						m.proj = np
						m.noConfig = !Exists(np.ConfigFile)
						m.hasDataFP = false
						m.fileCache = &tuiLocalFileCache{}
						m.loadLocalInitial(app.Clock.Now())
						if m.snap.dashURL != "" {
							m.dashStatus = "configured"
						} else {
							m.dashStatus = ""
						}
					}
				} else if act.reloadLocal {
					m.forceReloadLocal(app.Clock.Now(), false)
				}
				if act.refreshGitHub {
					refreshDumpIssues(m.proj, m.noConfig, m.offline)
				}
				if m.pendingOpExec != nil {
					res := m.executePendingOp(ctx)
					m.applyOpResult(res)
					if res.reload {
						m.forceReloadLocal(app.Clock.Now(), true)
					}
				}
				if m.probingHostKey != "" {
					hk := m.probingHostKey
					m.probingHostKey = ""
					for _, h := range m.snap.hosts {
						if h.Key == hk {
							probe := tuiProbeRemoteEnvFn(ctx, m.proj, h)
							if m.remoteProbes == nil {
								m.remoteProbes = map[string]tuiRemoteAgentProbe{}
							}
							m.remoteProbes[hk] = probe
							m.snap.remoteProbes = maps.Clone(m.remoteProbes)
							m.snapSeq++
							break
						}
					}
				}
				if m.refreshReportReq {
					m.refreshReportReq = false
					m.refreshingReport = false
					if !m.offline && m.proj != nil {
						if err := tuiRefreshEfficiencyFn(ctx, m.proj, m.currentReportWeek(), app.Clock.Now()); err != nil {
							m.reportsLastErr = err.Error()
						} else {
							m.reportsLastMsg = "refreshed report + lifecycle"
							m.forceReloadLocal(app.Clock.Now(), true)
						}
					}
				}
				if m.refreshBudgetReq {
					m.refreshBudgetReq = false
					m.refreshingBudget = false
					if !m.offline && m.proj != nil {
						if err := tuiRefreshAzureBudgetFn(ctx, m.proj, app.Clock.Now()); err != nil {
							m.reportsLastErr = err.Error()
						} else {
							m.reportsLastMsg = "refreshed Azure budget"
							m.forceReloadLocal(app.Clock.Now(), true)
						}
					}
				}
				_ = m.renderFrame(w, h, useColor)
			}
		}
		fmt.Fprintln(app.Stdout, m.renderFrame(w, h, useColor))
		return 0
	}

	// Interactive TTY mode.
	inFile, inOK := app.Stdin.(*os.File)
	outFile, outOK := app.Stdout.(*os.File)
	if !inOK || !outOK || !tuiIsTTY(inFile) || !tuiIsTTY(outFile) {
		return fail(fmt.Errorf("pr-coord %s: requires an interactive terminal (use --dump WxH for non-interactive snapshots)", cmd))
	}

	restore, err := tuiEnterRaw(inFile)
	if err != nil {
		return fail(fmt.Errorf("pr-coord %s: raw terminal mode: %w", cmd, err))
	}
	defer restore()

	// Alt screen, hide cursor, optional SGR mouse tracking.
	var initSeq strings.Builder
	initSeq.WriteString("\x1b[?1049h\x1b[?25l\x1b[H")
	if m.mouseEnabled {
		initSeq.WriteString("\x1b[?1000h\x1b[?1006h")
	}
	_, _ = io.WriteString(outFile, initSeq.String())
	defer func() {
		var endSeq strings.Builder
		if m.mouseEnabled {
			endSeq.WriteString("\x1b[?1006l\x1b[?1000l")
		}
		endSeq.WriteString("\x1b[?25h\x1b[?1049l")
		_, _ = io.WriteString(outFile, endSeq.String())
	}()

	runner := app.Runner
	environ := slices.Clone(app.Environ)

	// Input reader + buffered escape-sequence assembler so split CSI/mouse
	// reports across reads are reassembled while lone Escape flushes promptly.
	rawCh := make(chan []byte, 32)
	go func() {
		buf := make([]byte, 256)
		for {
			n, err := inFile.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				rawCh <- chunk
			}
			if err != nil {
				close(rawCh)
				return
			}
		}
	}()

	keyCh := make(chan tuiKeyEvent, 64)
	go func() {
		defer close(keyCh)
		const escFlushDelay = 35 * time.Millisecond
		var pending []byte
		var flushTimer *time.Timer
		var flushC <-chan time.Time
		stopTimer := func() {
			if flushTimer != nil {
				if !flushTimer.Stop() {
					select {
					case <-flushTimer.C:
					default:
					}
				}
				flushTimer = nil
				flushC = nil
			}
		}
		armTimer := func() {
			stopTimer()
			flushTimer = time.NewTimer(escFlushDelay)
			flushC = flushTimer.C
		}
		for {
			select {
			case chunk, ok := <-rawCh:
				if !ok {
					stopTimer()
					if len(pending) > 0 {
						evs, _ := tuiDecodeKeysStream(pending, true)
						for _, ev := range evs {
							keyCh <- ev
						}
					}
					return
				}
				pending = append(pending, chunk...)
				evs, rest := tuiDecodeKeysStream(pending, false)
				pending = rest
				for _, ev := range evs {
					keyCh <- ev
				}
				if len(pending) > 0 {
					armTimer()
				} else {
					stopTimer()
				}
			case <-flushC:
				flushTimer = nil
				flushC = nil
				if len(pending) > 0 {
					evs, _ := tuiDecodeKeysStream(pending, true)
					pending = nil
					for _, ev := range evs {
						keyCh <- ev
					}
				}
			}
		}
	}()

	resizeCh, stopResize := tuiWatchResize()
	defer stopResize()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()

	// Async GitHub issue fetcher with reqSeq + context.CancelFunc.
	issueCh := make(chan tuiIssueFetchResult, 4)
	var issueWG sync.WaitGroup
	var issueCancel context.CancelFunc
	reqSeq := 0
	startIssueFetch := func(p *Project, triage map[int]*TriageRow, agents []state.Agent, viewer string) {
		if m.offline || m.noConfig || p == nil || p.Repo == "" {
			return
		}
		if issueCancel != nil {
			issueCancel()
		}
		reqSeq++
		mySeq := reqSeq
		var fctx context.Context
		fctx, issueCancel = context.WithCancel(ctx)
		m.refreshingGH = true
		if !m.snap.issuesLoaded {
			m.snap.issuesSource = "loading"
			m.snap.issuesErr = ""
		} else {
			m.snap.issuesSource = "github"
			m.snap.issuesErr = ""
		}
		// Copy triage/agents references safely (immutable after load).
		tCopy := triage
		aCopy := agents
		pCopy := p
		issueWG.Add(1)
		go func() {
			defer issueWG.Done()
			issues, v, err := tuiFetchGitHubIssues(fctx, runner, environ, pCopy, tCopy, aCopy, viewer)
			res := tuiIssueFetchResult{seq: mySeq, proj: pCopy.Name, issues: issues, viewer: v}
			if err != nil {
				res.err = err.Error()
			}
			select {
			case issueCh <- res:
			case <-fctx.Done():
			}
		}()
	}
	defer func() {
		if issueCancel != nil {
			issueCancel()
		}
		issueWG.Wait()
	}()

	// Async browser opener exit error channel so post-Start failures (e.g.
	// xdg-open exiting non-zero without a graphical session) update the footer.
	openErrCh := make(chan error, 4)
	m.openURLDone = func(err error) {
		if err == nil {
			return
		}
		select {
		case openErrCh <- err:
		default:
		}
	}

	// Async non-blocking Web Dashboard TCP reachability probe.
	dashCh := make(chan tuiDashProbeResult, 4)
	var dashWG sync.WaitGroup
	var dashCancel context.CancelFunc
	dashSeq := 0
	startDashProbe := func(addr string) {
		if dashCancel != nil {
			dashCancel()
			dashCancel = nil
		}
		if addr == "" {
			m.dashStatus = ""
			m.dashProbedAddr = ""
			return
		}
		if m.offline {
			m.dashStatus = "configured"
			return
		}
		if m.dashProbedAddr != addr || m.dashStatus == "" || m.dashStatus == "configured" {
			m.dashStatus = "checking"
		}
		dashSeq++
		mySeq := dashSeq
		var pctx context.Context
		pctx, dashCancel = context.WithCancel(ctx)
		probeFn := m.dashProbe
		if probeFn == nil {
			probeFn = tuiDashProbeFn
		}
		dashWG.Add(1)
		go func() {
			defer dashWG.Done()
			online := probeFn(pctx, addr)
			select {
			case dashCh <- tuiDashProbeResult{seq: mySeq, addr: addr, online: online}:
			case <-pctx.Done():
			}
		}()
	}
	defer func() {
		if dashCancel != nil {
			dashCancel()
		}
		dashWG.Wait()
	}()

	// Async operator action, report/budget refresh, and remote agent probe workers.
	opCh := make(chan tuiOpDoneMsg, 4)
	reportsOpCh := make(chan tuiReportsOpMsg, 4)
	remoteProbeCh := make(chan tuiRemoteProbeDoneMsg, 4)
	var opsWG sync.WaitGroup
	var opsSeq uint64
	defer opsWG.Wait()

	// Trigger initial background GitHub issue fetch so frame 0 shows honest "Loading...".
	if !m.offline && !m.noConfig && m.proj != nil && m.proj.Repo != "" {
		startIssueFetch(m.proj, m.snap.triage, m.snap.state.Agents, m.viewerCache)
	}
	startDashProbe(m.snap.dashDialAddr)

	termW, termH := tuiTermSize(outFile)
	var screen tuiScreenBuffer
	draw := func(forceFull bool) {
		if forceFull {
			screen.Reset()
		}
		frame := m.renderFrame(termW, termH, !m.noColor)
		if diff := screen.Diff(frame, termW, termH); diff != "" {
			_, _ = io.WriteString(outFile, diff)
		}
	}

	processKeyEvent := func(ev tuiKeyEvent) (pending *tuiKeyEvent) {
		if tuiIsNoOpMouseEvent(ev) {
			return nil
		}
		if m.isCoalescableNavEvent(ev) {
			var closed bool
			pending, closed = tuiCoalesceNavBurst(m, ev, keyCh, 64)
			if closed {
				m.quit = true
				return nil
			}
			if !m.quit {
				draw(false)
			}
			return pending
		}
		prevHelp, prevAnswer, prevPRView, prevModal := m.showHelp, m.answer.open, m.prViewOpen, m.modal.open
		act := m.handleKey(ev)
		forceFull := act.fullRedraw ||
			m.showHelp != prevHelp ||
			m.answer.open != prevAnswer ||
			m.prViewOpen != prevPRView ||
			m.modal.open != prevModal
		if act.fullRedraw {
			screen.ForceClear()
		}
		if act.switchProject && len(m.projects) > 0 {
			nextName := m.projects[m.projIdx]
			if np, err := NewProject(nextName, ProjectOpts{ReadConfig: true}); err == nil {
				if issueCancel != nil {
					issueCancel()
				}
				m.proj = np
				m.noConfig = !Exists(np.ConfigFile)
				m.refreshingGH = false
				m.cursor = [tuiTabCount]int{}
				m.scroll = [tuiTabCount]int{}
				m.prViewOpen = false
				m.hasDataFP = false
				m.hasPRLogFP = false
				m.fileCache = &tuiLocalFileCache{}
				m.loadLocalInitial(time.Now())
				if !m.offline && !m.noConfig && np.Repo != "" {
					startIssueFetch(np, m.snap.triage, m.snap.state.Agents, m.viewerCache)
				}
				startDashProbe(m.snap.dashDialAddr)
				forceFull = true
			} else {
				m.notice = "switch failed: " + err.Error()
			}
		} else if act.reloadLocal {
			m.forceReloadLocal(time.Now(), !act.refreshGitHub)
			startDashProbe(m.snap.dashDialAddr)
			forceFull = true
		}
		if act.refreshGitHub {
			m.offline = false
			startIssueFetch(m.proj, m.snap.triage, m.snap.state.Agents, m.viewerCache)
		}
		if m.pendingOpExec != nil {
			opsSeq++
			seq := opsSeq
			op := *m.pendingOpExec
			m.pendingOpExec = nil
			pCopy := m.proj
			offlineCopy := m.offline
			opsWG.Add(1)
			go func() {
				defer opsWG.Done()
				opCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
				defer cancel()
				tmp := &tuiModel{proj: pCopy, snap: m.snap, offline: offlineCopy, pendingOpExec: &op}
				res := tmp.executePendingOp(opCtx)
				res.seq = seq
				select {
				case opCh <- res:
				case <-ctx.Done():
				}
			}()
		}
		if m.probingHostKey != "" {
			hk := m.probingHostKey
			m.probingHostKey = ""
			pCopy := m.proj
			var targetHost tuiHostRow
			found := false
			for _, h := range m.snap.hosts {
				if h.Key == hk {
					targetHost = h
					found = true
					break
				}
			}
			if found && !m.offline {
				opsWG.Add(1)
				go func() {
					defer opsWG.Done()
					pCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
					defer cancel()
					probe := tuiProbeRemoteEnvFn(pCtx, pCopy, targetHost)
					select {
					case remoteProbeCh <- tuiRemoteProbeDoneMsg{
						hostKey: hk,
						output:  probe.Output,
						err:     probe.Err,
						agents:  probe.Agents,
						at:      probe.At,
					}:
					case <-ctx.Done():
					}
				}()
			}
		}
		if m.refreshReportReq {
			m.refreshReportReq = false
			if !m.offline && m.proj != nil {
				opsSeq++
				seq := opsSeq
				pCopy := m.proj
				wk := m.currentReportWeek()
				opsWG.Add(1)
				go func() {
					defer opsWG.Done()
					rCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
					defer cancel()
					msg := tuiReportsOpMsg{seq: seq, projName: pCopy.Name, kind: "report", notice: "refreshed report + lifecycle"}
					if err := tuiRefreshEfficiencyFn(rCtx, pCopy, wk, time.Now()); err != nil {
						msg.err = err.Error()
					}
					select {
					case reportsOpCh <- msg:
					case <-ctx.Done():
					}
				}()
			}
		}
		if m.refreshBudgetReq {
			m.refreshBudgetReq = false
			if !m.offline && m.proj != nil {
				opsSeq++
				seq := opsSeq
				pCopy := m.proj
				opsWG.Add(1)
				go func() {
					defer opsWG.Done()
					bCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
					defer cancel()
					msg := tuiReportsOpMsg{seq: seq, projName: pCopy.Name, kind: "azure", notice: "refreshed Azure budget"}
					if err := tuiRefreshAzureBudgetFn(bCtx, pCopy, time.Now()); err != nil {
						msg.err = err.Error()
					}
					select {
					case reportsOpCh <- msg:
					case <-ctx.Done():
					}
				}()
			}
		}
		if !m.quit && (!act.noRedraw || forceFull) {
			draw(forceFull)
		}
		return nil
	}

	draw(true)

	var pendingEv *tuiKeyEvent
	for !m.quit {
		if pendingEv != nil {
			ev := *pendingEv
			pendingEv = nil
			pendingEv = processKeyEvent(ev)
			continue
		}
		select {
		case <-ctx.Done():
			m.quit = true
		case <-sigCh:
			m.quit = true
		case <-resizeCh:
			termW, termH = tuiTermSize(outFile)
			draw(true)
		case <-ticker.C:
			if nw, nh := tuiTermSize(outFile); nw != termW || nh != termH {
				termW, termH = nw, nh
				screen.Reset()
			}
			m.reloadOnTick(time.Now())
			startDashProbe(m.snap.dashDialAddr)
			draw(false)
		case dres := <-dashCh:
			if m.applyDashProbeResult(dres, dashSeq) {
				draw(false)
			}
		case openErr := <-openErrCh:
			if m.applyOpenURLResult(openErr) {
				draw(false)
			}
		case res := <-issueCh:
			if res.seq != reqSeq || m.proj == nil || res.proj != m.proj.Name {
				continue // discard stale response
			}
			m.refreshingGH = false
			if res.viewer != "" {
				m.viewerCache = res.viewer
			}
			if res.err != "" {
				m.snap.issuesSource = "error"
				m.snap.issuesErr = tuiSanitizeText(res.err)
				if !m.snap.issuesLoaded {
					m.snap.issues = tuiBuildTriageFallbackIssues(&m.snap)
				}
			} else {
				m.snap.issues = res.issues
				m.snap.issuesSource = "github"
				m.snap.issuesErr = ""
				m.snap.issuesViewer = res.viewer
				m.snap.issuesLoaded = true
			}
			m.snapSeq++
			draw(false)
		case res := <-opCh:
			if m.proj != nil && res.projName == m.proj.Name {
				m.applyOpResult(res)
				if res.reload {
					m.forceReloadLocal(time.Now(), true)
				}
				draw(true)
			}
		case rmsg := <-reportsOpCh:
			if m.proj != nil && rmsg.projName == m.proj.Name {
				if rmsg.kind == "report" {
					m.refreshingReport = false
				} else {
					m.refreshingBudget = false
				}
				if rmsg.err != "" {
					m.reportsLastErr = tuiSanitizeText(rmsg.err)
					m.notice = rmsg.kind + " refresh failed"
				} else {
					m.reportsLastErr = ""
					m.reportsLastMsg = rmsg.notice
					m.notice = rmsg.notice
					m.forceReloadLocal(time.Now(), true)
				}
				draw(false)
			}
		case prb := <-remoteProbeCh:
			if m.remoteProbes == nil {
				m.remoteProbes = map[string]tuiRemoteAgentProbe{}
			}
			m.remoteProbes[prb.hostKey] = tuiRemoteAgentProbe{
				Output: prb.output,
				Err:    prb.err,
				Agents: prb.agents,
				At:     prb.at,
			}
			m.snap.remoteProbes = maps.Clone(m.remoteProbes)
			m.snapSeq++
			m.notice = "probed " + prb.hostKey
			draw(false)
		case ev, ok := <-keyCh:
			if !ok {
				m.quit = true
				break
			}
			pendingEv = processKeyEvent(ev)
		}
	}
	return 0
}

// tuiScreenBuffer tracks previously rendered terminal rows so interactive
// draws emit only ANSI cursor moves + changed lines rather than repainting the
// whole screen on every tick or scroll step.
type tuiScreenBuffer struct {
	width       int
	lines       []string
	buf         strings.Builder
	clearScreen bool
}

// Reset forces the next Diff call to perform a full screen repaint (used on
// alt-screen entry, SIGWINCH resize, overlay transitions, and project switch).
func (sb *tuiScreenBuffer) Reset() {
	sb.width = 0
	sb.lines = nil
}

// ForceClear forces the next Diff call to clear the terminal (\x1b[2J\x1b[H)
// and repaint every line (used on explicit Ctrl+L redraw).
func (sb *tuiScreenBuffer) ForceClear() {
	sb.clearScreen = true
	sb.Reset()
}

// Diff returns the minimal ANSI output to transition the terminal to frame.
// Returns "" when no lines changed.
func (sb *tuiScreenBuffer) Diff(frame string, width, height int) string {
	if height <= 0 {
		return ""
	}
	full := sb.lines == nil || sb.width != width || len(sb.lines) != height
	sb.buf.Reset()

	if full {
		sb.buf.Grow(len(frame) + height*2 + 12)
		if sb.clearScreen {
			sb.buf.WriteString("\x1b[2J\x1b[H")
			sb.clearScreen = false
		} else {
			sb.buf.WriteString("\x1b[H")
		}
		if cap(sb.lines) < height {
			sb.lines = make([]string, height)
		} else {
			sb.lines = sb.lines[:height]
		}
		sb.width = width
		rem := frame
		for i := 0; i < height; i++ {
			var line string
			if nl := strings.IndexByte(rem, '\n'); nl >= 0 {
				line = rem[:nl]
				rem = rem[nl+1:]
			} else {
				line = rem
				rem = ""
			}
			sb.lines[i] = line
			sb.buf.WriteString(line)
			if i < height-1 {
				sb.buf.WriteString("\r\n")
			}
		}
		return sb.buf.String()
	}

	var posBuf [24]byte
	changed := false
	rem := frame
	for i := 0; i < height; i++ {
		var line string
		if nl := strings.IndexByte(rem, '\n'); nl >= 0 {
			line = rem[:nl]
			rem = rem[nl+1:]
		} else {
			line = rem
			rem = ""
		}
		if line != sb.lines[i] {
			sb.lines[i] = line
			b := posBuf[:0]
			b = append(b, '\x1b', '[')
			b = strconv.AppendInt(b, int64(i+1), 10)
			b = append(b, ';', '1', 'H')
			sb.buf.Write(b)
			sb.buf.WriteString(line)
			changed = true
		}
	}
	if !changed {
		return ""
	}
	return sb.buf.String()
}

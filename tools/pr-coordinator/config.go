package main

// Project configuration (runtime.Project in the Python implementation).

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

var (
	slugRe        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	repoSlugRe    = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	botLoginRe    = regexp.MustCompile(`^app/[A-Za-z0-9-]+$`)
	sshAliasRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@:-]*$`)
	placeholderRe = regexp.MustCompile(`\{([a-z_]+)\}`)
)

// Project is one configured coordination project.
type Project struct {
	Name        string
	ConfigFile  string
	Settings    *Map
	Repo        string
	RepoOwner   string
	RepoName    string
	Owner       string
	Authors     map[string]bool
	Base        string
	BotBranches *Map
	Remote      string
	Web         string
	Checkout    string
	Worktrees   string
	Data        string
	Hosts       *Map // host key -> *Map, in config order
	// GeneratedPatterns are lane.generated regexes; GeneratedFull reports a
	// full match of any of them (Python: P.generated.fullmatch).
	GeneratedPatterns []string
	generatedFull     *regexp.Regexp
	Priority          string
	HandsOff          string
	LandAsap          string
	CreatorOnly       string
	CertPrefix        string
}

// P is the selected project (runtime.P).
var P = mustProject(NewProject("default", ProjectOpts{ReadConfig: false}))

func mustProject(p *Project, err *PyErr) *Project {
	if err != nil {
		panic(err)
	}
	return p
}

// ProjectOpts are Project's keyword arguments.
type ProjectOpts struct {
	ConfigFile string
	DataDir    string
	Required   bool
	ReadConfig bool
}

// homePath is runtime.home_path: $VARIABLE or ~/fallback.
func homePath(variable, fallback string) string {
	if v := os.Getenv(variable); v != "" {
		return expandUser(v)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, fallback)
}

// expandUser is Path.expanduser for a leading ~ or ~/.
func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return home + p[1:]
	}
	return p
}

// resolvePath is Path(value).expanduser().resolve() (non-strict).
func resolvePath(p string) string { return Resolve(expandUser(p)) }

// Resolve is Path.resolve(strict=False): absolute, symlinks of the existing
// prefix resolved, "." and ".." collapsed.
func Resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	// Resolve the longest existing prefix, then append the rest.
	dir, rest := abs, ""
	for {
		parent := filepath.Dir(dir)
		rest = filepath.Join(filepath.Base(dir), rest)
		if parent == dir {
			return abs
		}
		dir = parent
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
	}
}

// NewProject loads a project like runtime.Project(...).
func NewProject(name string, o ProjectOpts) (p *Project, perr *PyErr) {
	perr = Try(func() { p = newProject(name, o) })
	return p, perr
}

func newProject(name string, o ProjectOpts) *Project {
	if !slugRe.MatchString(name) {
		panic(ValueError("invalid project name: " + pyStrRepr(name)))
	}
	p := &Project{Name: name, Settings: NewMap()}
	cfg := o.ConfigFile
	if cfg == "" {
		cfg = filepath.Join(homePath("XDG_CONFIG_HOME", ".config"), "pr-coordinator", name+".toml")
	}
	p.ConfigFile = resolvePath(cfg)
	if o.ReadConfig {
		data, err := os.ReadFile(p.ConfigFile)
		if err != nil {
			if !os.IsNotExist(err) || o.Required || o.ConfigFile != "" {
				panic(FromOSError(err, p.ConfigFile))
			}
		} else {
			p.Settings = parseTOML(string(data))
		}
	}
	repo := p.Get("github", "repo", "example/project")
	rs, ok := repo.(string)
	if !ok || !repoSlugRe.MatchString(rs) {
		panic(ValueError("github.repo must be owner/name"))
	}
	p.Repo = rs
	p.RepoOwner, p.RepoName, _ = strings.Cut(rs, "/")
	owner, ownerOK := p.Get("github", "owner", "").(string)
	if o.Required && (!ownerOK || owner == "" || !p.Settings.Map("github").Has("repo")) {
		panic(ValueError("github.repo and github.owner are required"))
	}
	p.Owner = owner
	p.Authors = map[string]bool{p.Owner: true}
	for _, a := range asList(p.Get("github", "tracked_authors", []any{})) {
		p.Authors[PyStr(a)] = true
	}
	p.Base = PyStr(p.Get("github", "base_branch", "main"))
	bb, isMap := p.Get("landing", "bot_branches", NewMap()).(*Map)
	validBots := isMap
	for _, login := range bb.Keys() {
		branches, isList := bb.Get(login).([]any)
		if !botLoginRe.MatchString(login) || !isList {
			validBots = false
			break
		}
		for _, b := range branches {
			s, isStr := b.(string)
			if !isStr || len(strings.Fields(s)) != 1 || strings.Fields(s)[0] != s {
				validBots = false
			}
		}
	}
	if !validBots {
		panic(ValueError("landing.bot_branches must map app/<login> keys to arrays of branch names"))
	}
	p.BotBranches = bb
	p.Remote = PyStr(p.Get("github", "remote", "origin"))
	p.Web = "https://github.com/" + p.Repo
	cwd, _ := os.Getwd()
	p.Checkout = resolvePath(PyStr(p.Get("paths", "checkout", cwd)))
	p.Worktrees = resolvePath(PyStr(p.Get("paths", "worktree_root", filepath.Dir(p.Checkout))))
	data := o.DataDir
	if data == "" {
		data = PyStr(p.Get("paths", "data_dir",
			filepath.Join(homePath("XDG_STATE_HOME", ".local/state"), "pr-coordinator", name)))
	}
	p.Data = resolvePath(data)
	hosts, _ := p.Settings.Get("hosts").(*Map)
	if hosts == nil {
		hosts = NewMap()
	}
	p.Hosts = hosts
	for _, kd := range [][2]any{{"idle_minutes", 45}, {"supervisor_idle_minutes", 30}, {"interval", 90}} {
		key := kd[0].(string)
		v := p.Get("events", key, kd[1])
		n, isInt := v.(int)
		if !isInt || n < 1 {
			panic(ValueError("events." + key + " must be a positive integer"))
		}
	}
	if search := p.Get("events", "queue_search", ""); !isStr(search) {
		panic(ValueError("invalid events.queue_search: expected a string, got " + pyTypeName(search)))
	}
	for _, key := range hosts.Keys() {
		host, isMap := hosts.Get(key).(*Map)
		if !slugRe.MatchString(key) || !isMap {
			panic(ValueError("invalid host entry: " + pyStrRepr(key)))
		}
		aliases, isList := host.GetOr("aliases", []any{}).([]any)
		valid := isList
		for _, a := range aliases {
			s, ok := a.(string)
			if !ok || strings.TrimSpace(s) == "" {
				valid = false
			}
		}
		if !valid {
			panic(ValueError("invalid aliases for " + key + ": expected an array of names"))
		}
		for _, field := range []string{"ssh", "process_probe_ssh"} {
			if v, ok := host.Lookup(field); ok {
				s, isStr := v.(string)
				if !isStr || !sshAliasRe.MatchString(s) {
					panic(ValueError("invalid " + field + " alias for " + key))
				}
			}
		}
	}
	if o.Required && (p.Base == "" || strings.HasPrefix(p.Base, "-") || strings.HasPrefix(p.Remote, "-")) {
		panic(ValueError("invalid github.base_branch or github.remote"))
	}
	for _, r := range asList(p.Get("lane", "generated", []any{})) {
		p.GeneratedPatterns = append(p.GeneratedPatterns, PyStr(r))
	}
	if len(p.GeneratedPatterns) > 0 {
		parts := make([]string, len(p.GeneratedPatterns))
		for i, r := range p.GeneratedPatterns {
			parts[i] = "(?:" + r + ")"
		}
		re, err := regexp.Compile(`\A(?:` + strings.Join(parts, "|") + `)\z`)
		if err != nil {
			panic(ValueError("invalid lane.generated pattern: " + err.Error()))
		}
		p.generatedFull = re
	}
	p.Priority = PyStr(p.Get("labels", "priority", "priority"))
	p.HandsOff = PyStr(p.Get("labels", "hands_off", "hands-off"))
	p.LandAsap = PyStr(p.Get("labels", "land_asap", "land-asap"))
	co := p.Get("labels", "creator_only", "creator-only")
	if !isStr(co) {
		panic(ValueError("invalid labels.creator_only: expected a string, got " + pyTypeName(co)))
	}
	p.CreatorOnly = co.(string)
	p.CertPrefix = PyStr(p.Get("certification", "status_prefix", "local-ci/"))
	return p
}

func isStr(v any) bool { _, ok := v.(string); return ok }

// pyTypeName is type(v).__name__.
func pyTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case int, int64:
		return "int"
	case float64:
		return "float"
	case string:
		return "str"
	case []any:
		return "list"
	case *Map:
		return "dict"
	case time.Time:
		return "datetime"
	}
	return "object"
}

// asList returns v as a list ([]any), converting []string; nil otherwise.
func asList(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	}
	return nil
}

// GeneratedFull is P.generated.fullmatch(path) is not None.
func (p *Project) GeneratedFull(path string) bool {
	return p.generatedFull != nil && p.generatedFull.MatchString(path)
}

// Get is settings.get(section, {}).get(key, default).
func (p *Project) Get(section, key string, def any) any {
	return p.Settings.Map(section).GetOr(key, def)
}

// Host returns the host entry (empty Map if unknown).
func (p *Project) Host(key string) *Map { return p.Hosts.Map(key) }

// BaseRef is REMOTE/BASE.
func (p *Project) BaseRef() string { return p.Remote + "/" + p.Base }

// Command is P.command(section, key, default=..., **values).
func (p *Project) Command(section, key string, def any, values map[string]any) []string {
	if def == nil {
		def = []any{}
	}
	return p.Expand(p.Get(section, key, def), section+"."+key, values)
}

// Expand substitutes {name} placeholders with project attributes and values.
func (p *Project) Expand(argv any, label string, values map[string]any) []string {
	if label == "" {
		label = "command"
	}
	list, ok := argv.([]any)
	if sl, isSL := argv.([]string); isSL {
		list, ok = asList(sl), true
	}
	if argv == nil {
		// Python iterates None and raises TypeError; callers pass defaults.
		panic(TypeError("'NoneType' object is not iterable"))
	}
	if !ok {
		panic(ValueError(label + " must be an array of strings"))
	}
	for _, a := range list {
		if !isStr(a) {
			panic(ValueError(label + " must be an array of strings"))
		}
	}
	vars := p.vars()
	for k, v := range values {
		vars[k] = v
	}
	out := make([]string, len(list))
	for i, a := range list {
		out[i] = placeholderRe.ReplaceAllStringFunc(a.(string), func(m string) string {
			if v, ok := vars[m[1:len(m)-1]]; ok {
				return PyStr(v)
			}
			return m
		})
	}
	return out
}

// vars is vars(Project) for placeholder expansion.
func (p *Project) vars() map[string]any {
	authors := make([]string, 0, len(p.Authors))
	for a := range p.Authors {
		authors = append(authors, a)
	}
	sort.Strings(authors)
	return map[string]any{
		"name": p.Name, "config_file": p.ConfigFile, "settings": p.Settings,
		"repo": p.Repo, "repo_owner": p.RepoOwner, "repo_name": p.RepoName,
		"owner": p.Owner, "base": p.Base, "bot_branches": p.BotBranches,
		"remote": p.Remote, "web": p.Web, "checkout": p.Checkout,
		"worktrees": p.Worktrees, "data": p.Data, "hosts": p.Hosts,
		"priority": p.Priority, "hands_off": p.HandsOff, "land_asap": p.LandAsap,
		"creator_only": p.CreatorOnly, "cert_prefix": p.CertPrefix,
	}
}

// Worktree is P.worktree(pr, kind): the train ("train") or cert worktree path.
func (p *Project) Worktree(pr int, kind string) string {
	key, fallback := "worktree_pattern", "wt-pr{pr}"
	if kind == "cert" {
		key, fallback = "cert_pattern", "wt-cert{pr}"
	}
	pattern := PyStr(p.Get("paths", key, fallback))
	return filepath.Join(p.Worktrees, strings.ReplaceAll(pattern, "{pr}", strconv.Itoa(pr)))
}

// SSH returns the ssh argv prefix for a host, or nil for a local host.
func (p *Project) SSH(key string) []string {
	host, ok := p.Hosts.Get(key).(*Map)
	if !ok {
		panic(KeyError(key))
	}
	alias := host.Str("ssh")
	if alias == "" {
		return nil
	}
	return []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", alias}
}

// Reachable is true for local hosts and SSH hosts that answer in time.
func (p *Project) Reachable(key string) bool {
	argv := p.SSH(key)
	if argv == nil {
		return true
	}
	var code int
	err := Try(func() {
		code = Run(append(argv, "exit 0"), RunOpts{DevNull: true, Discard: true, Timeout: 30}).Code
	}, "OSError", "TimeoutExpired")
	return err == nil && code == 0
}

// Prepare creates the data and locks directories.
func (p *Project) Prepare() {
	Check(os.MkdirAll(p.Data, 0o700))
	if err := os.Mkdir(filepath.Join(p.Data, "locks"), 0o700); err != nil && !os.IsExist(err) {
		Check(err)
	}
}

// GraphQL wraps a selection in the repository query.
func (p *Project) GraphQL(selection string) string {
	return "{repository(owner:" + JSONCompact(p.RepoOwner) + ",name:" + JSONCompact(p.RepoName) + "){" + selection + "}}"
}

// ---- TOML ----

// parseTOML decodes TOML into ordered Maps (tables keep file order).
func parseTOML(text string) *Map {
	raw := map[string]any{}
	md, err := toml.Decode(text, &raw)
	if err != nil {
		panic(&PyErr{Type: "TOMLDecodeError", Msg: err.Error()})
	}
	order := map[string]int{}
	for i, k := range md.Keys() {
		// Implicit parent tables ([a.b.c] without [a.b]) take the position
		// of their first descendant, as tomllib orders them.
		for j := 1; j <= len(k); j++ {
			if p := strings.Join(k[:j], "\x00"); !hasKey(order, p) {
				order[p] = i
			}
		}
	}
	return tomlValue(raw, nil, order).(*Map)
}

func hasKey(m map[string]int, k string) bool { _, ok := m[k]; return ok }

func tomlValue(v any, path []string, order map[string]int) any {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		prefix := strings.Join(path, "\x00")
		pos := func(k string) int {
			full := k
			if prefix != "" {
				full = prefix + "\x00" + k
			}
			if n, ok := order[full]; ok {
				return n
			}
			return len(order)
		}
		sort.SliceStable(keys, func(i, j int) bool {
			pi, pj := pos(keys[i]), pos(keys[j])
			if pi != pj {
				return pi < pj
			}
			return keys[i] < keys[j]
		})
		m := NewMap()
		for _, k := range keys {
			m.Set(k, tomlValue(x[k], append(append([]string(nil), path...), k), order))
		}
		return m
	case []map[string]any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = tomlValue(item, path, order)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = tomlValue(item, path, order)
		}
		return out
	case int64:
		return int(x)
	}
	return v
}

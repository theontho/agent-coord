package main

// The selected project: its typed configuration (internal/config) and the
// values derived from it at startup.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
)

var slugRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// Project is one configured coordination project.
type Project struct {
	Name       string
	ConfigFile string
	Cfg        *config.Config
	Repo       string
	RepoOwner  string
	RepoName   string
	Owner      string
	Authors    map[string]bool
	Base       string
	Remote     string
	Web        string
	Checkout   string
	Worktrees  string
	Data       string
	// generatedFull fully matches any lane.generated pattern.
	generatedFull *regexp.Regexp
}

// P is the selected project.
var P = mustProject(NewProject("default", ProjectOpts{}))

func mustProject(p *Project, err error) *Project {
	if err != nil {
		panic(err)
	}
	return p
}

// ProjectOpts select the configuration and data directory.
type ProjectOpts struct {
	ConfigFile string
	DataDir    string
	Required   bool
	ReadConfig bool
}

// homePath is $VARIABLE or ~/fallback.
func homePath(variable, fallback string) string {
	if v := app.Getenv(variable); v != "" {
		return expandUser(v)
	}
	home := app.HomeDir()
	return filepath.Join(home, fallback)
}

// expandUser expands a leading ~ or ~/.
func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home := app.HomeDir()
		return home + p[1:]
	}
	return p
}

// resolvePath expands ~ and resolves the path.
func resolvePath(p string) string { return Resolve(expandUser(p)) }

// Resolve makes p absolute, resolving symlinks of its existing prefix and
// collapsing "." and "..".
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

// NewProject loads the named project's configuration. Without ReadConfig,
// or when the default configuration file is absent and not Required, the
// defaults apply.
func NewProject(name string, o ProjectOpts) (*Project, error) {
	if !slugRe.MatchString(name) {
		return nil, fmt.Errorf("invalid project name: %q", name)
	}
	p := &Project{Name: name, Cfg: config.Default()}
	file := o.ConfigFile
	if file == "" {
		file = filepath.Join(homePath("XDG_CONFIG_HOME", ".config"), "pr-coordinator", name+".toml")
	}
	p.ConfigFile = resolvePath(file)
	if o.ReadConfig {
		cfg, err := config.Load(p.ConfigFile)
		switch {
		case err == nil:
			p.Cfg = cfg
		case !errors.Is(err, os.ErrNotExist) || o.Required || o.ConfigFile != "":
			return nil, err
		}
	}
	if err := p.derive(o); err != nil {
		return nil, err
	}
	return p, nil
}

// derive sets the runtime fields from the configuration.
func (p *Project) derive(o ProjectOpts) error {
	c := p.Cfg
	gh := c.GitHub
	if o.Required && (gh.Owner == "" || !c.Defined("github", "repo")) {
		return errors.New("github.repo and github.owner are required")
	}
	if o.Required && (gh.BaseBranch == "" || strings.HasPrefix(gh.BaseBranch, "-") || strings.HasPrefix(gh.Remote, "-")) {
		return errors.New("invalid github.base_branch or github.remote")
	}
	p.Repo = gh.Repo
	p.RepoOwner, p.RepoName, _ = strings.Cut(gh.Repo, "/")
	p.Owner = gh.Owner
	p.Authors = map[string]bool{p.Owner: true}
	for _, a := range gh.TrackedAuthors {
		p.Authors[a] = true
	}
	p.Base, p.Remote = gh.BaseBranch, gh.Remote
	p.Web = "https://github.com/" + p.Repo
	checkout := c.Paths.Checkout
	if checkout == "" {
		checkout, _ = os.Getwd()
	}
	p.Checkout = resolvePath(checkout)
	worktrees := c.Paths.WorktreeRoot
	if worktrees == "" {
		worktrees = filepath.Dir(p.Checkout)
	}
	p.Worktrees = resolvePath(worktrees)
	data := o.DataDir
	if data == "" {
		data = c.Paths.DataDir
	}
	if data == "" {
		data = filepath.Join(homePath("XDG_STATE_HOME", ".local/state"), "pr-coordinator", p.Name)
	}
	p.Data = resolvePath(data)
	re, err := c.GeneratedPattern()
	p.generatedFull = re
	return err
}

// GeneratedFull reports whether path fully matches a lane.generated pattern.
func (p *Project) GeneratedFull(path string) bool {
	return p.generatedFull != nil && p.generatedFull.MatchString(path)
}

// Host returns the configured host.
func (p *Project) Host(key string) (*config.Host, bool) { return p.Cfg.Host(key) }

// HostSpec returns the configured host, or an empty host table when key is
// not configured.
func (p *Project) HostSpec(key string) *config.Host {
	if h, ok := p.Cfg.Host(key); ok {
		return h
	}
	return config.DefaultHost(key)
}

// mustHost returns the configured host and panics with a KeyError for an
// unknown one (for callers that still report failures by panicking).
func (p *Project) mustHost(key string) *config.Host {
	h, ok := p.Cfg.Host(key)
	if !ok {
		panic(KeyError(key))
	}
	return h
}

// HostKeys lists the configured hosts in file order.
func (p *Project) HostKeys() []string { return p.Cfg.HostKeys() }

// BaseRef is REMOTE/BASE.
func (p *Project) BaseRef() string { return p.Remote + "/" + p.Base }

// Expand substitutes {name} placeholders in a configured command with
// project values and values.
func (p *Project) Expand(cmd config.Command, values map[string]any) []string {
	vars := p.vars()
	for k, v := range values {
		vars[k] = Str(v)
	}
	return cmd.Expand(vars)
}

// vars are the project values available to command placeholders.
func (p *Project) vars() map[string]string {
	authors := make([]string, 0, len(p.Authors))
	for a := range p.Authors {
		authors = append(authors, a)
	}
	sort.Strings(authors)
	l := p.Cfg.Labels
	return map[string]string{
		"name": p.Name, "config_file": p.ConfigFile,
		"repo": p.Repo, "repo_owner": p.RepoOwner, "repo_name": p.RepoName,
		"owner": p.Owner, "base": p.Base, "remote": p.Remote, "web": p.Web,
		"checkout": p.Checkout, "worktrees": p.Worktrees, "data": p.Data,
		"priority": l.Priority, "hands_off": l.HandsOff, "land_asap": l.LandAsap,
		"creator_only": l.CreatorOnly, "cert_prefix": p.Cfg.Certification.StatusPrefix,
	}
}

// Worktree is the train ("train") or certification ("cert") worktree path.
func (p *Project) Worktree(pr int, kind string) string {
	pattern := p.Cfg.Paths.WorktreePattern
	if kind == "cert" {
		pattern = p.Cfg.Paths.CertPattern
	}
	return filepath.Join(p.Worktrees, strings.ReplaceAll(pattern, "{pr}", strconv.Itoa(pr)))
}

// SSH returns the ssh argv prefix for a host, or nil for a local host.
func (p *Project) SSH(key string) []string {
	host := p.mustHost(key)
	if host.SSH == "" {
		return nil
	}
	return []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", host.SSH}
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

// ---- adapters for code that still uses *Map ----

// tableMap is a configured table as a *Map, keys in the given order.
func tableMap[V any](m map[string]V, keys []string) *Map {
	out := NewMap()
	for _, k := range keys {
		out.Set(k, m[k])
	}
	return out
}

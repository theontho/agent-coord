package prcoord

// The selected project: its typed configuration (internal/config) and the
// values derived from it at startup.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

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
	// signedInLogin caches the GitHub viewer login for this project.
	signedInLoginMu sync.Mutex
	signedInLogin   string
}

// P is the selected project: runMain replaces the default project's
// built-in configuration with the selected one.
var P = &Project{Name: "default", Cfg: config.Default()}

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
		p.Worktrees = filepath.Dir(p.Checkout)
	} else {
		p.Worktrees = resolvePath(worktrees)
	}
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

// HostKeys lists the configured hosts in file order.
func (p *Project) HostKeys() []string { return p.Cfg.HostKeys() }

// BaseRef is REMOTE/BASE.
func (p *Project) BaseRef() string { return p.Remote + "/" + p.Base }

// Expand substitutes {name} placeholders in a configured command with
// project values and values.
func (p *Project) Expand(cmd config.Command, values map[string]string) []string {
	vars := p.vars()
	maps.Copy(vars, values)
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
	host := p.HostSpec(key)
	if host.SSH == "" {
		return nil
	}
	return sshArgv(host.SSH)
}

// maxSSHControlPathLen bounds the unexpanded ControlPath so OpenSSH's
// temporary ".XXXXXXXXXXXXXXXX" suffix stays under macOS's 104-byte sun_path.
const maxSSHControlPathLen = 84

// sshArgv is the ssh argv prefix for an alias. The keepalives end a
// connection whose host went away (a sleeping laptop) after about a minute.
// On POSIX, ControlMaster multiplexing reuses persistent connections across
// sequential remote commands.
func sshArgv(alias string) []string {
	var environ []string
	if app != nil {
		environ = app.Environ
	}
	controlPath := sshControlPath(runtime.GOOS, alias, sshRuntimeDir(runtime.GOOS, environ), os.Getuid(), ensurePrivateControlDir)
	return sshArgvWithOptions(runtime.GOOS, alias, controlPath)
}

func isSafeSSHRuntimeDir(dir string) bool {
	return strings.HasPrefix(dir, "/") && !strings.ContainsAny(dir, " \t\r\n")
}

func sshRuntimeDir(goos string, environ []string) string {
	if goos == "windows" {
		return os.TempDir()
	}
	if dir, ok := lookupEnv(environ, "XDG_RUNTIME_DIR"); ok && isSafeSSHRuntimeDir(dir) {
		return dir
	}
	if dir, ok := lookupEnv(environ, "TMPDIR"); ok {
		if isSafeSSHRuntimeDir(dir) {
			return dir
		}
		return "/tmp"
	}
	if dir := os.TempDir(); !strings.ContainsAny(dir, " \t\r\n") && (runtime.GOOS == "windows" || strings.HasPrefix(dir, "/")) {
		return dir
	}
	return "/tmp"
}

func sshControlPath(goos, alias, baseDir string, uid int, ensureDir func(string) bool) string {
	if goos == "windows" || alias == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(alias))
	name := "s-" + hex.EncodeToString(sum[:6])
	subName := fmt.Sprintf("pcs-%d", uid)
	candidates := make([]string, 0, 2)
	if baseDir != "" && !strings.ContainsAny(baseDir, " \t\r\n") {
		candidates = append(candidates, filepath.Join(baseDir, subName))
	}
	if baseDir != "/tmp" {
		candidates = append(candidates, filepath.Join("/tmp", subName))
	}
	for _, subDir := range candidates {
		sock := filepath.Join(subDir, name)
		if len(sock) > maxSSHControlPathLen {
			continue
		}
		if ensureDir == nil || ensureDir(subDir) {
			return sock
		}
	}
	return ""
}

func ensurePrivateControlDir(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return false
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return false
		}
		info, err = os.Lstat(dir)
		if err != nil {
			return false
		}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !dirOwnedByCurrentUser(info) {
		return false
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return false
		}
	}
	return true
}

func sshArgvWithOptions(goos, alias, controlPath string, extraArgs ...string) []string {
	argv := []string{
		"ssh",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=8",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=4",
	}
	if goos != "windows" && controlPath != "" && !sshHasCustomMultiplexing(extraArgs) {
		argv = append(argv,
			"-o", "ControlMaster=auto",
			"-o", "ControlPersist=60",
			"-o", "ControlPath="+controlPath,
		)
	}
	argv = append(argv, extraArgs...)
	if alias != "" {
		argv = append(argv, alias)
	}
	return argv
}

func sshHasCustomMultiplexing(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-M", arg == "-S", arg == "-O":
			return true
		case strings.HasPrefix(arg, "-S") && len(arg) > 2:
			return true
		case strings.HasPrefix(arg, "-O") && len(arg) > 2:
			return true
		case arg == "-o" && i+1 < len(args):
			if sshOptionSetsMultiplexing(args[i+1]) {
				return true
			}
			i++
		case strings.HasPrefix(arg, "-o") && len(arg) > 2:
			if sshOptionSetsMultiplexing(arg[2:]) {
				return true
			}
		}
	}
	return false
}

func sshOptionSetsMultiplexing(opt string) bool {
	opt = strings.TrimSpace(opt)
	if i := strings.IndexAny(opt, "= \t"); i >= 0 {
		opt = opt[:i]
	}
	switch strings.ToLower(opt) {
	case "controlmaster", "controlpath", "controlpersist":
		return true
	}
	return false
}

// Reachable is true for local hosts and SSH hosts that answer in time.
func (p *Project) Reachable(key string) bool {
	argv := p.SSH(key)
	if argv == nil {
		return true
	}
	r, err := runCapture(context.Background(), append(argv, "exit 0"), 30*time.Second)
	return err == nil && r.Code == 0
}

// Prepare creates the data and locks directories.
func (p *Project) Prepare() error {
	return os.MkdirAll(filepath.Join(p.Data, "locks"), 0o700)
}

// GraphQL wraps a selection in the repository query.
func (p *Project) GraphQL(selection string) string {
	return "{repository(owner:" + strconv.Quote(p.RepoOwner) + ",name:" + strconv.Quote(p.RepoName) + "){" + selection + "}}"
}

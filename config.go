// Package deploy puts one pushed commit of a Go project on a server over SSH:
// the binaries, built and tested on this machine, and the files the server
// reads from the repository. The services run under systemd. The server needs
// no git access and no Go toolchain. See README.md.
package deploy

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
)

// These are the same for every project.
const (
	binDir       = "bin"                      // where the binaries go
	deployedList = binDir + "/deployed-files" // see type deployed
	stageDir     = binDir + "/deploy-new"     // holds a full upload, before any file is replaced
	prevDir      = binDir + "/deploy-prev"    // the last version that passed the checks, see type previous
	migrateDir   = binDir + "/migrate-tmp"
	installUnits = "systemd/install.sh" // installs the systemd units; run as root, must not start a service

	// marker and the commit are the value of stampVar in every binary.
	marker   = "DEPLOY_COMMIT:"
	stampVar = buildinfoPkg + ".stamp"

	buildinfoPkg = "github.com/Genesic/deploy-tool/buildinfo"
)

// Config describes one project and its server. Paths are relative to the
// repository, and to Base on the server, unless said otherwise.
type Config struct {
	Name   string // the project, like "app-a"; the defaults of Base and Service.Unit use it
	SSH    string // where ssh connects to: user@host or a Host of ~/.ssh/config
	Base   string // absolute path on the server that holds the files; default /srv/<Name>
	Branch string // the branch to deploy; HEAD must be origin/<Branch>; default main
	Doc    string // the project's own deploy document, named in error messages; default docs/deploy.md

	Test     []string // the command that must pass first; runs in an export of the commit; default go test ./...
	Binaries []string // main packages, like "cmd/web"; each is named after its directory
	// BinaryNames gives binaries another name than their directory, by directory:
	// {"auth/cmd": "auth"}. It also counts for Source.Build.
	BinaryNames map[string]string
	Services    []Service
	// Timers are systemd timers, without .timer. They must be installed, enabled
	// and active; a deploy never enables or restarts one.
	Timers []string

	ConfigFiles []string // files of the repository the server reads
	ConfigDirs  []string // directories of such files, each with a final slash; default nginx/ and systemd/
	// Retired were deployed once and may still be in the server's deployedList:
	// a deploy must be allowed to delete them. Files under ConfigDirs need no entry.
	Retired []string
	// Keep reports files that belong to the server, whatever else names them: never
	// written or deleted. .env* (except .env.example) and logs always are.
	Keep func(path string) bool

	EnvFiles  []EnvFile // must exist on the server; never uploaded
	NginxDir  string    // test nginx before and after; default nginx/
	NginxTest string    // shell command that tests the nginx files; default sudo -n nginx -t
	// NginxReload is the shell command that makes nginx read its files again; empty: a person does it.
	NginxReload string
	NoNginx     bool // leave nginx alone
	Reminders   []Reminder

	// Check is the project's own look at the server before anything changes. It
	// must only read: it also runs in a dry run.
	Check func(Server) error
	// BeforeSwap runs on this machine after all checks, before anything on the
	// server changes. An error stops the deploy. It runs again in every deploy.
	BeforeSwap func(src Source, s Server) error
	// AfterRestart runs on this machine when the services run commit sha and
	// passed their checks. An error brings the previous version back.
	AfterRestart func(sha string, s Server) error
	// Migration is what the migrate command does; nil for none.
	Migration *Migration
}

// Service is a long-running systemd service.
type Service struct {
	Bin  string // name of the binary it runs
	Unit string // without .service; default <Name>-<Bin>
	Port int
	Path string // answers 200 when healthy; default /ping
}

// EnvFile is a settings file that only the server has.
type EnvFile struct {
	Path string
	Keys []string // must have a value; only their names are ever printed
}

// Reminder is printed when a file whose path starts with one of Prefixes changes.
type Reminder struct {
	Prefixes []string
	Text     string
}

// Server lets a project's own steps read from the server.
type Server interface {
	// Read runs script in Base and returns its output. An error names only
	// step and the exit code.
	Read(step, script string) (string, error)
}

// Migration changes the database, apart from any deploy.
type Migration struct {
	Env EnvFile // optional
	// Args are the names of the arguments the command takes, for the usage text.
	Args []string
	// Files returns what Script needs. It runs before the server is contacted.
	Files func(src Source, args []string) ([]File, error)
	// Script runs in Base with set -eu. $dir is a temporary directory with
	// Files, deleted afterwards. Its output is printed.
	Script string
}

// Source is the commit that is deployed, or that a migration comes from.
type Source struct {
	SHA   string
	Files []File
	// Build compiles main packages for the server, without running the tests.
	// Each File's Path is the name of the binary.
	Build func(dirs ...string) ([]File, error)
}

// File is one file of a commit, or a binary built from it.
type File struct {
	Path string
	Exec bool
	Data []byte
}

var (
	plainPath = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	envPath   = regexp.MustCompile(`^[A-Za-z0-9.][A-Za-z0-9._/-]*$`)
	envKey    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	unitName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]*$`)
	urlPath   = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)
	fileName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	appName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	sshTarget = regexp.MustCompile(`^[^-\s]\S*$`)
)

func cleanPath(p string) bool { return plainPath.MatchString(p) && path.Clean(p) == p }

// complete fills in the defaults and refuses values that would break a shell
// script or let a deploy touch files that are not its own.
func (c Config) complete() (*Config, error) {
	c.Base = cmp.Or(c.Base, "/srv/"+c.Name)
	c.Branch = cmp.Or(c.Branch, "main")
	c.Doc = cmp.Or(c.Doc, "docs/deploy.md")
	if len(c.Test) == 0 {
		c.Test = []string{"go", "test", "./..."}
	}
	if c.ConfigDirs == nil {
		c.ConfigDirs = []string{"nginx/", "systemd/"}
	}
	if !c.NoNginx {
		c.NginxDir = cmp.Or(c.NginxDir, "nginx/")
		c.NginxTest = cmp.Or(c.NginxTest, "sudo -n nginx -t")
	}
	c.Services = slices.Clone(c.Services)
	for i := range c.Services {
		s := &c.Services[i]
		s.Unit = cmp.Or(s.Unit, c.Name+"-"+s.Bin)
		s.Path = cmp.Or(s.Path, "/ping")
	}

	var errs []error
	check := func(ok bool, format string, a ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf("設定："+format, a...))
		}
	}
	check(appName.MatchString(c.Name), "Name %q 要像 app-a", c.Name)
	check(sshTarget.MatchString(c.SSH), "SSH %q", c.SSH)
	check(path.IsAbs(c.Base) && !strings.ContainsAny(c.Base, "\n\x00"), "Base %q 要是絕對路徑", c.Base)
	check(plainPath.MatchString(c.Branch), "Branch %q", c.Branch)
	if c.NoNginx {
		check(c.NginxDir == "", "NoNginx 和 NginxDir %q 只能設一個", c.NginxDir)
		check(c.NginxTest == "", "NoNginx 和 NginxTest %q 只能設一個", c.NginxTest)
		check(c.NginxReload == "", "NoNginx 和 NginxReload %q 只能設一個", c.NginxReload)
	} else {
		check(strings.HasSuffix(c.NginxDir, "/"), "NginxDir %q 最後要有 /", c.NginxDir)
		check(c.deploysUnder(c.NginxDir), "NginxDir %q 不在 ConfigFiles 或 ConfigDirs 裡（沒有用 nginx 就設 NoNginx）", c.NginxDir)
	}
	for _, d := range c.ConfigDirs {
		dir, ok := strings.CutSuffix(d, "/")
		check(ok && cleanPath(dir), "ConfigDirs %q 要像 nginx/", d)
		check(!strings.HasPrefix(binDir+"/", d) && !strings.HasPrefix(d, binDir+"/"), "ConfigDirs %q 和 %s/ 重疊", d, binDir)
	}
	for _, p := range slices.Concat(c.ConfigFiles, c.Retired) {
		check(c.managed(p), "%q 不是工具可以管理的路徑", p)
	}

	var names []string
	check(len(c.Binaries) > 0, "沒有 Binaries")
	for _, dir := range slices.Sorted(maps.Keys(c.BinaryNames)) {
		check(fileName.MatchString(c.BinaryNames[dir]), "BinaryNames 給 %q 的名稱 %q 要是單純的檔名", dir, c.BinaryNames[dir])
		// Only Source.Build can build something that is not in Binaries.
		check(slices.Contains(c.Binaries, dir) || cleanPath(dir) && (c.Migration != nil || c.BeforeSwap != nil), "BinaryNames 的 %q 不在 Binaries", dir)
	}
	for _, dir := range c.Binaries {
		name := c.binName(dir)
		check(cleanPath(dir), "Binaries %q", dir)
		check(!slices.Contains(names, name), "Binaries 有兩個 %s", name)
		check(c.managed(bin(name)), "執行檔 %q 不是工具可以管理的路徑", bin(name))
		names = append(names, name)
	}
	check(len(c.Services) > 0, "沒有 Services")
	var bins, units []string
	for _, s := range c.Services {
		check(slices.Contains(names, s.Bin), "%s 的執行檔 %q 不在 Binaries", s.Unit, s.Bin)
		check(unitName.MatchString(s.Unit) && !strings.HasSuffix(s.Unit, ".service"), "Unit %q（不含 .service）", s.Unit)
		check(!slices.Contains(bins, s.Bin) && !slices.Contains(units, s.Unit), "%s（%s）重複", s.Unit, s.Bin)
		check(s.Port > 0 && s.Port < 65536, "%s 的 Port %d", s.Unit, s.Port)
		check(urlPath.MatchString(s.Path), "%s 的 Path %q", s.Unit, s.Path)
		bins, units = append(bins, s.Bin), append(units, s.Unit)
	}
	for i, name := range c.Timers {
		check(unitName.MatchString(name) && !strings.HasSuffix(name, ".timer"), "Timers %q（不含 .timer）", name)
		check(!slices.Contains(c.Timers[:i], name), "Timers 有兩個 %s", name)
	}

	envFiles := c.EnvFiles
	if m := c.Migration; m != nil {
		check(m.Files != nil && m.Script != "", "Migration 要有 Files 和 Script")
		envFiles = slices.Concat(envFiles, m.envFiles())
	}
	for _, e := range envFiles {
		check(envPath.MatchString(e.Path) && path.Clean(e.Path) == e.Path && !strings.HasPrefix(e.Path, "../"), "env 檔 %q", e.Path)
		check(!c.managed(e.Path), "env 檔 %s 會被部署蓋掉", e.Path)
		for _, k := range e.Keys {
			check(envKey.MatchString(k), "%s 的 key %q", e.Path, k)
		}
	}
	for _, p := range []string{deployedList, stageDir, prevDir, migrateDir} {
		check(!c.protected(p), "工具要寫 %s，但它是伺服器自己的檔案", p)
	}
	check(c.isConfig(installUnits) && c.managed(installUnits), "%s 要在 ConfigFiles 或 ConfigDirs 裡", installUnits)
	return &c, errors.Join(errs...)
}

// envFiles is Env, or nothing when it is not set. Keys without a Path are a mistake.
func (m *Migration) envFiles() []EnvFile {
	if m.Env.Path == "" && len(m.Env.Keys) == 0 {
		return nil
	}
	return []EnvFile{m.Env}
}

func bin(name string) string { return binDir + "/" + name }

func (c *Config) binName(dir string) string {
	return cmp.Or(c.BinaryNames[dir], path.Base(dir))
}

// isBin: p is a binary of this version. One in Retired is not: it may as well
// be a config file of an older layout.
func (c *Config) isBin(p string) bool {
	return slices.ContainsFunc(c.Binaries, func(dir string) bool { return bin(c.binName(dir)) == p })
}

func (c *Config) originRef() string {
	return "refs/remotes/origin/" + c.Branch // a local branch or tag named origin/<Branch> must not win
}

func (c *Config) units() []string {
	names := make([]string, len(c.Services))
	for i, svc := range c.Services {
		names[i] = svc.Unit
	}
	return names
}

// isConfig: the server reads p from the repository, so a deploy carries it.
func (c *Config) isConfig(p string) bool {
	return slices.Contains(c.ConfigFiles, p) || hasPrefix(p, c.ConfigDirs)
}

// deploysUnder: some file in dir, which ends with a slash, can be deployed.
func (c *Config) deploysUnder(dir string) bool {
	return hasPrefix(dir, c.ConfigDirs) ||
		slices.ContainsFunc(slices.Concat(c.ConfigFiles, c.ConfigDirs), func(p string) bool { return strings.HasPrefix(p, dir) })
}

func (c *Config) touchesNginx(paths []string) bool {
	return slices.ContainsFunc(paths, func(p string) bool { return strings.HasPrefix(p, c.NginxDir) })
}

func hasPrefix(p string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(pre string) bool { return strings.HasPrefix(p, pre) })
}

// managed is the only gate for writing or deleting a file on the server. Base
// also holds files that are not in git (settings, passwords, logs): those must
// never pass.
func (c *Config) managed(p string) bool {
	if !cleanPath(p) || c.protected(p) || toolOwned(p) {
		return false
	}
	return c.isBin(p) || slices.Contains(c.Retired, p) || !strings.HasPrefix(p, binDir+"/") && c.isConfig(p)
}

// toolOwned: the tool keeps p for itself, so it is never a file of a deploy.
func toolOwned(p string) bool {
	return p == deployedList || hasPrefix(p+"/", []string{stageDir + "/", prevDir + "/", migrateDir + "/"})
}

// protected: p belongs to the server, whatever the other settings say.
func (c *Config) protected(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if part == "logs" || strings.HasPrefix(part, ".env") && part != ".env.example" {
			return true
		}
	}
	return c.Keep != nil && c.Keep(p)
}

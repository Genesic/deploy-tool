// Package deploy puts one pushed commit of a Go project on a server over SSH:
// the binaries, built and tested on this machine, and the files the server
// reads from the repository. The services run under systemd. The server needs
// no git access and no Go toolchain. See README.md.
package deploy

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Config describes one project and its server. Paths are relative to the
// repository, and to Base on the server, unless said otherwise.
type Config struct {
	SSH    string // where ssh connects to: user@host or a Host of ~/.ssh/config
	Base   string // absolute path on the server that holds the files
	Branch string // the branch to deploy; HEAD must be origin/<Branch>
	Doc    string // the project's own deploy document, named in error messages

	Test     []string // the command that must pass first; runs in an export of the commit
	StampVar string   // package path and name of the string variable that gets Marker + commit
	Marker   string   // like "APP_COMMIT:"; must appear in a binary only as part of StampVar

	BinDir   string   // where the binaries go, like "bin"
	Binaries []string // main packages, like "cmd/web"; go build names each after its directory
	Services []Service

	ConfigFiles []string // files of the repository the server reads
	ConfigDirs  []string // directories of such files, each with a final slash
	// Retired were deployed once and may still be in the server's DeployedList:
	// a deploy must be allowed to delete them. Files under ConfigDirs need no entry.
	Retired []string
	// Keep reports files that belong to the server, whatever else names them: never
	// written or deleted. .env* (except .env.example) and logs always are.
	Keep func(path string) bool

	EnvFiles     []EnvFile // must exist on the server; never uploaded
	DeployedList string    // default BinDir + "/deployed-files"
	InstallUnits string    // script that installs the systemd units; run as root, must not start a service
	NginxDir     string    // like "nginx/": test nginx before and after; empty leaves nginx alone
	Reminders    []Reminder

	// Check is the project's own look at the server before anything changes. It
	// must only read: it also runs in a dry run.
	Check func(Server) error
	// Migration is what the migrate command does; nil for none.
	Migration *Migration
}

// Service is a long-running systemd service.
type Service struct {
	Bin  string // name of the binary it runs
	Unit string // without .service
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

// Server lets a project's Check read from the server.
type Server interface {
	// Read runs script in Base and returns its output. An error names only
	// step and the exit code.
	Read(step, script string) (string, error)
}

// Migration changes the database, apart from any deploy.
type Migration struct {
	Env EnvFile
	// Args are the names of the arguments the command takes, for the usage text.
	Args []string
	// Files returns what Script needs. It runs before the server is contacted.
	Files func(src Source, args []string) ([]File, error)
	// Script runs in Base with set -eu. $dir is a temporary directory with
	// Files, deleted afterwards. Its output is printed.
	Script string
}

// Source is the commit a migration comes from.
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
	plainPath  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	envPath    = regexp.MustCompile(`^[A-Za-z0-9.][A-Za-z0-9._/-]*$`)
	envKey     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	unitName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]*$`)
	urlPath    = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)
	markerText = regexp.MustCompile(`^[A-Za-z0-9_]+:$`)
	stampName  = regexp.MustCompile(`^[A-Za-z0-9_.~/-]+\.[A-Za-z0-9_]+$`)
	sshTarget  = regexp.MustCompile(`^[^-\s]\S*$`)
)

func cleanPath(p string) bool { return plainPath.MatchString(p) && path.Clean(p) == p }

// complete fills in the defaults and refuses values that would break a shell
// script or let a deploy touch files that are not its own.
func (c Config) complete() (*Config, error) {
	c.Services = slices.Clone(c.Services)
	for i := range c.Services {
		if c.Services[i].Path == "" {
			c.Services[i].Path = "/ping"
		}
	}
	if c.DeployedList == "" {
		c.DeployedList = c.BinDir + "/deployed-files"
	}

	var errs []error
	check := func(ok bool, format string, a ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf("設定："+format, a...))
		}
	}
	check(sshTarget.MatchString(c.SSH), "SSH %q", c.SSH)
	check(path.IsAbs(c.Base) && !strings.ContainsAny(c.Base, "\n\x00"), "Base %q 要是絕對路徑", c.Base)
	check(plainPath.MatchString(c.Branch), "Branch %q", c.Branch)
	check(c.Doc != "", "沒有 Doc")
	check(len(c.Test) > 0, "沒有 Test")
	check(markerText.MatchString(c.Marker), "Marker %q 要像 APP_COMMIT:", c.Marker)
	check(stampName.MatchString(c.StampVar), "StampVar %q 要像 example.com/app/buildinfo.stamp", c.StampVar)
	check(cleanPath(c.BinDir), "BinDir %q", c.BinDir)
	check(c.NginxDir == "" || strings.HasSuffix(c.NginxDir, "/"), "NginxDir %q 最後要有 /", c.NginxDir)
	for _, d := range c.ConfigDirs {
		dir, ok := strings.CutSuffix(d, "/")
		check(ok && cleanPath(dir), "ConfigDirs %q 要像 nginx/", d)
		check(!strings.HasPrefix(c.BinDir+"/", d) && !strings.HasPrefix(d, c.BinDir+"/"), "ConfigDirs %q 和 BinDir 重疊", d)
	}
	for _, p := range slices.Concat(c.ConfigFiles, c.Retired) {
		check(c.managed(p), "%q 不是工具可以管理的路徑", p)
	}

	var names []string
	check(len(c.Binaries) > 0, "沒有 Binaries")
	for _, dir := range c.Binaries {
		name := path.Base(dir)
		check(cleanPath(dir), "Binaries %q", dir)
		check(!slices.Contains(names, name), "Binaries 有兩個 %s", name)
		check(c.managed(c.bin(name)), "執行檔 %q 不是工具可以管理的路徑", c.bin(name))
		check(!slices.Contains([]string{c.stageDir(), c.migrateDir(), c.DeployedList}, c.bin(name)), "%s 是工具自己用的名稱", c.bin(name))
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

	envFiles := c.EnvFiles
	if m := c.Migration; m != nil {
		check(m.Files != nil && m.Script != "", "Migration 要有 Files 和 Script")
		envFiles = append(slices.Clone(envFiles), m.Env)
	}
	for _, e := range envFiles {
		check(envPath.MatchString(e.Path) && path.Clean(e.Path) == e.Path && !strings.HasPrefix(e.Path, "../"), "env 檔 %q", e.Path)
		check(!c.managed(e.Path), "env 檔 %s 會被部署蓋掉", e.Path)
		for _, k := range e.Keys {
			check(envKey.MatchString(k), "%s 的 key %q", e.Path, k)
		}
	}
	check(cleanPath(c.DeployedList) && !c.managed(c.DeployedList), "DeployedList %q", c.DeployedList)
	for _, p := range []string{c.DeployedList, c.stageDir(), c.migrateDir()} {
		check(!c.protected(p), "工具要寫 %s，但它是伺服器自己的檔案", p)
	}
	check(c.isConfig(c.InstallUnits) && c.managed(c.InstallUnits), "InstallUnits %q 要在 ConfigFiles 或 ConfigDirs 裡", c.InstallUnits)
	return &c, errors.Join(errs...)
}

func (c *Config) bin(name string) string { return c.BinDir + "/" + name }

// isBin: p is a binary of this version. One in Retired is not: it may as well
// be a config file of an older layout.
func (c *Config) isBin(p string) bool {
	return slices.ContainsFunc(c.Binaries, func(dir string) bool { return c.bin(path.Base(dir)) == p })
}

// stageDir holds a full upload, before any file is replaced.
func (c *Config) stageDir() string   { return c.bin("deploy-new") }
func (c *Config) migrateDir() string { return c.bin("migrate-tmp") }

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

func hasPrefix(p string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(pre string) bool { return strings.HasPrefix(p, pre) })
}

// managed is the only gate for writing or deleting a file on the server. Base
// also holds files that are not in git (settings, passwords, logs): those must
// never pass.
func (c *Config) managed(p string) bool {
	if !cleanPath(p) || c.protected(p) {
		return false
	}
	return c.isBin(p) || slices.Contains(c.Retired, p) || !strings.HasPrefix(p, c.BinDir+"/") && c.isConfig(p)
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

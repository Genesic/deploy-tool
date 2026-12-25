package deploy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	shaA = strings.Repeat("a", 40) // on the server before the deploy
	shaB = strings.Repeat("b", 40) // the pushed branch
	shaC = strings.Repeat("c", 40)
)

// shape is a made-up project. Both have nginx/example.com, nginx/gone.conf
// (deleted by configB) and nginx/geo/new.conf (new in configB).
type shape struct {
	cfg              Config
	configA, configB map[string]string
	own              map[string]string // on the server, not in git: no deploy may touch them
	script           string            // an executable config file
	retired          string
}

// perService: units named by default, one env file for each service.
func perService() shape {
	return shape{
		cfg: Config{
			Name: "app-a", SSH: "deploy@app-a.example.com", Branch: "master",
			Binaries: []string{"cmd/api", "cmd/backend", "cmd/web", "cmd/report", "tools/lists"},
			Services: []Service{
				{Bin: "api", Port: 8101}, {Bin: "backend", Port: 8102}, {Bin: "web", Port: 8103},
			},
			ConfigFiles: []string{"scripts/run-lists.sh"},
			ConfigDirs:  []string{"infra/", "nginx/", "public/", "systemd/"},
			Retired:     []string{"old_release.json", "scripts/run-report.sh", "bin/old-job"},
			Keep: func(p string) bool {
				return strings.HasPrefix(p, "public/reports") || strings.HasPrefix(p, "infra/data/")
			},
			EnvFiles: []EnvFile{{Path: ".env.api", Keys: []string{"db_dsn"}}, {Path: ".env.backend"}, {Path: ".env.web"}},
			Reminders: []Reminder{
				{[]string{"nginx/example.com"}, "reload nginx"},
				{[]string{"infra/"}, "see infra/README.md"},
			},
			Migration: &Migration{
				Env:  EnvFile{Path: ".env.migrate", Keys: []string{"db_dsn"}},
				Args: []string{"tool"},
				Files: func(src Source, args []string) ([]File, error) {
					tool, err := os.ReadFile(args[0])
					if err != nil {
						return nil, err
					}
					files := slices.DeleteFunc(slices.Clone(src.Files), func(f File) bool { return !strings.HasPrefix(f.Path, "migrations/") })
					return append(files, File{Path: "tool", Exec: true, Data: tool}), nil
				},
				Script: `db_dsn=$(sed -n 's/^db_dsn=//p' .env.migrate); export db_dsn; cd $dir && ./tool apply`,
			},
		},
		configA: map[string]string{
			"systemd/app-a-api.service": "unit A", "systemd/install.sh": "install", "scripts/run-lists.sh": "lists",
			"nginx/example.com": "site A", "nginx/gone.conf": "gone", "public/robots.txt": "robots",
			"infra/backup.sh": "backup A", "infra/old/deep.sql": "gone",
			"old_release.json": "old", "scripts/run-report.sh": "report",
		},
		configB: map[string]string{
			"systemd/app-a-api.service": "unit B", "systemd/install.sh": "install", "scripts/run-lists.sh": "lists",
			"nginx/example.com": "site B", "nginx/geo/new.conf": "new", "public/robots.txt": "robots",
			"infra/backup.sh": "backup B", "infra/.env.example": "example",
		},
		own: map[string]string{
			".env.api": "db_dsn=secret\n", ".env.backend": "secret", ".env.web": "secret",
			".env.migrate":           "log_level=info\ndb_dsn=postgres://m:p@h/db?a=b\n",
			"infra/.env":             "secret",
			"bin/tool":               "old tool",
			"bin/web.prev":           "old web",
			"bin/deployed-files.tmp": "saved by hand",
			"logs/api-out.log":       "log",
			"public/reports/1.xml":   "report",
			"public/reports.lock":    "",
			"nginx/hand-made.conf":   "not in git, not deployed by us",
			"../shared/geo/list.txt": "geo",
			"app/old-source.go":      "left from a git checkout",
		},
		script:  "scripts/run-lists.sh",
		retired: "old_release.json",
	}
}

// sharedEnv: units with their own names, one .env for all services, config files in the root.
func sharedEnv() shape {
	return shape{
		cfg: Config{
			Name: "app-b", SSH: "app-b", Test: []string{"make", "test"},
			Binaries: []string{"cmd/auth-server", "cmd/web-server"},
			Services: []Service{
				{Bin: "web-server", Unit: "app-b-web", Port: 8201}, {Bin: "auth-server", Unit: "app-b-auth", Port: 8202, Path: "/health"},
			},
			ConfigFiles: []string{"app.json", "signing_key"},
			ConfigDirs:  []string{"nginx/", "systemd/", "scripts/host/"},
			Retired:     []string{"old.json"},
			EnvFiles:    []EnvFile{{Path: ".env", Keys: []string{"db_dsn", "jwt_secret"}}},
			Reminders:   []Reminder{{[]string{"nginx/"}, "reload nginx"}},
			Check: func(s Server) error {
				out, err := s.Read("look for .env_local", "if test -e .env_local; then echo yes; fi")
				if err == nil && out != "" {
					err = errors.New(".env_local must not be on the server")
				}
				return err
			},
			Migration: &Migration{
				Env:    EnvFile{Path: ".env", Keys: []string{"db_dsn"}},
				Files:  func(src Source, _ []string) ([]File, error) { return src.Build("cmd/db-migrate") },
				Script: `./$dir/db-migrate -env release`,
			},
		},
		configA: map[string]string{
			"systemd/app-b-web.service": "unit A", "systemd/install.sh": "install", "scripts/host/provision.sh": "provision",
			"nginx/example.com": "site A", "nginx/gone.conf": "gone", "app.json": "{}", "signing_key": "key A", "old.json": "old",
		},
		configB: map[string]string{
			"systemd/app-b-web.service": "unit B", "systemd/install.sh": "install", "scripts/host/provision.sh": "provision",
			"nginx/example.com": "site B", "nginx/geo/new.conf": "new", "app.json": "{}", "signing_key": "key B",
		},
		own: map[string]string{
			".env":                   "db_dsn=secret\nexport jwt_secret='secret'\n",
			"logs/web.log":           "log",
			"bin/web.before":         "old web",
			"bin/deployed-files.tmp": "saved by hand",
			"nginx/hand-made.conf":   "not in git, not deployed by us",
			"cmd/old-source.go":      "left from a git checkout",
		},
		script:  "scripts/host/provision.sh",
		retired: "old.json",
	}
}

var shapes = map[string]func() shape{"per service": perService, "shared env": sharedEnv}

func forShapes(t *testing.T, test func(t *testing.T, s shape)) {
	for name, s := range shapes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := s()
			cfg, err := s.cfg.complete()
			if err != nil {
				t.Fatal(err)
			}
			s.cfg = *cfg
			test(t, s)
		})
	}
}

type fakeLocal struct {
	head, origin, status string
	files                []File
	builds               int
	building             func() // called by Build
	testErr              error
}

func (l *fakeLocal) Fetch() error { return nil }

func (l *fakeLocal) Rev(ref string) (string, error) {
	if ref == "HEAD" {
		return l.head, nil
	}
	return l.origin, nil
}

func (l *fakeLocal) Status() (string, error) { return l.status, nil }

func (l *fakeLocal) Source(sha string) (Source, error) {
	return Source{
		SHA:   sha,
		Files: []File{{Path: "migrations/1.sql", Data: []byte("sql")}, {Path: "main.go"}},
		Build: func(dirs ...string) ([]File, error) {
			var files []File
			for _, d := range dirs {
				files = append(files, File{Path: path.Base(d), Exec: true, Data: []byte("#!/bin/sh\ntest \"$*\" = '-env release' && test -f .env && echo applied\n")})
			}
			return files, nil
		},
	}, nil
}

func (l *fakeLocal) Build(string) ([]File, error) {
	l.builds++
	if l.building != nil {
		l.building()
	}
	return l.files, l.testErr
}

// fakeRemote is a server in a temporary directory: the file operations are the
// real host's, run by a local shell. systemd, nginx, curl and flock are faked.
type fakeRemote struct {
	host
	calls      int // any contact at all
	steps      []string
	procs      map[string]*proc
	running    map[int]string // pid → commit
	bad        string         // unit whose health path answers 502
	crash      string         // unit that keeps restarting
	stuck      string         // unit that a restart leaves on the old binary
	locked     bool
	nginx      []error // results of the next NginxTest calls; after those, "broken" in a file of nginx/ fails
	gone       string  // unit whose process exits between Procs and Exe
	down       string  // unit that a restart leaves waiting for its next try
	missing    string  // unit systemd does not know after the restart
	uploaded   func()  // called at the end of Upload
	restoring  func()  // called at the start of Restore
	sticky     bool    // the previous version has the same faults
	procsErr   error
	commitsErr error
	uploadErr  error
	restartErr error
	reloadErr  error
	timers     []timer
	timersErr  error
	loaded     map[string]string // the files of nginx/ that nginx runs with
	dieAt      int               // the call that changes or tests something, counted from 1, before which the deploy dies; 0 is never
}

type died struct{}

// tick is called at the start of every step that a deploy can be cut off before.
func (r *fakeRemote) tick() {
	if r.dieAt--; r.dieAt == 0 {
		panic(died{})
	}
}

func (r *fakeRemote) nginxFiles() map[string]string {
	files := map[string]string{}
	err := filepath.WalkDir(filepath.Join(r.cfg.Base, "nginx"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		files[p] = string(b)
		return err
	})
	if err != nil {
		panic(err)
	}
	return files
}

func (r *fakeRemote) NginxReload() error {
	r.tick()
	r.steps = append(r.steps, "reload")
	if r.reloadErr != nil {
		return r.reloadErr
	}
	r.loaded = r.nginxFiles()
	return nil
}

func (r *fakeRemote) Accept() error {
	r.tick()
	return r.host.Accept()
}

func (r *fakeRemote) Timers() ([]timer, error) { return r.timers, r.timersErr }

func (r *fakeRemote) Lock() (func(), error) {
	r.calls++
	if r.locked {
		return nil, errLocked
	}
	r.locked = true
	r.holder = os.Getpid()
	return func() { r.locked, r.holder = false, 0 }, nil
}

func (r *fakeRemote) Commits(paths []string) (map[string]string, error) {
	if r.commitsErr != nil {
		return nil, r.commitsErr
	}
	return r.host.Commits(paths)
}

func (r *fakeRemote) Procs() ([]proc, error) {
	if r.procsErr != nil {
		return nil, r.procsErr
	}
	var out []proc
	for name, p := range r.procs {
		if name == r.crash {
			p.Restarts++
		}
		out = append(out, *p)
	}
	return out, nil
}

func (r *fakeRemote) Exe(pid int) (string, string, error) {
	for _, svc := range r.cfg.Services {
		if p := r.procs[svc.Unit]; p != nil && p.PID == pid && svc.Unit != r.gone {
			return "/srv/" + bin(svc.Bin), r.running[pid], nil
		}
	}
	return "", "", errors.New("no such pid")
}

func (r *fakeRemote) Ping(port int, path string) (int, error) {
	for _, svc := range r.cfg.Services {
		if svc.Port == port && svc.Path == path && svc.Unit != r.bad {
			return 200, nil
		}
	}
	return 502, nil
}

func (r *fakeRemote) NginxTest() error {
	r.tick()
	r.steps = append(r.steps, "nginx")
	if len(r.nginx) == 0 {
		if exec.Command("grep", "-rq", "broken", filepath.Join(r.cfg.Base, "nginx")).Run() == nil {
			return errors.New("broken file in nginx/")
		}
		return nil
	}
	err := r.nginx[0]
	r.nginx = r.nginx[1:]
	return err
}

func (r *fakeRemote) Upload(files []File) error {
	r.tick()
	r.steps = append(r.steps, "upload")
	if r.uploadErr != nil {
		return r.uploadErr
	}
	err := r.host.Upload(files)
	if r.uploaded != nil {
		r.uploaded()
	}
	return err
}

func (r *fakeRemote) Swap(s swap) error {
	r.tick()
	r.steps = append(r.steps, "swap")
	return r.host.Swap(s)
}

func (r *fakeRemote) Restore(prev previous, s swap) error {
	r.tick()
	r.steps = append(r.steps, "restore")
	if r.restoring != nil {
		r.restoring()
	}
	if !r.sticky {
		r.bad, r.crash, r.stuck, r.down, r.missing, r.restartErr, r.reloadErr = "", "", "", "", "", nil, nil
	}
	return r.host.Restore(prev, s)
}

func (r *fakeRemote) Restart() error {
	r.tick()
	r.steps = append(r.steps, "restart "+strings.Join(r.cfg.units(), ","))
	if r.restartErr != nil || r.dryRun {
		return r.restartErr
	}
	var bins []string
	for _, svc := range r.cfg.Services {
		bins = append(bins, bin(svc.Bin))
	}
	commits, err := r.Commits(bins)
	if err != nil {
		return err
	}
	for i, svc := range r.cfg.Services {
		if svc.Unit == r.stuck {
			continue
		}
		pid := 200 + i
		switch svc.Unit {
		case r.down:
			r.procs[svc.Unit] = &proc{Name: svc.Unit, Status: "auto-restart", Enabled: "enabled", Restarts: 4}
		case r.missing:
			r.procs[svc.Unit] = &proc{Name: svc.Unit, Status: "not-found"}
		default:
			r.procs[svc.Unit] = &proc{Name: svc.Unit, PID: pid, Status: "running", Enabled: "enabled"}
			r.running[pid] = commits[bin(svc.Bin)]
		}
	}
	return nil
}

type world struct {
	*deployer
	shape
	cfg *Config // completed; hides the two embedded ones
	l   *fakeLocal
	r   *fakeRemote
	out *bytes.Buffer
}

// release is a commit: every binary of sha plus config files.
func (s shape) release(sha string, config map[string]string) []File {
	var files []File
	for _, dir := range s.cfg.Binaries {
		files = append(files, File{Path: bin(s.cfg.binName(dir)), Exec: true, Data: []byte("\x7fELF" + marker + sha + "\x00")})
	}
	for p, data := range config {
		files = append(files, File{Path: p, Exec: strings.HasSuffix(p, ".sh"), Data: []byte(data)})
	}
	return files
}

func sum(data string) string {
	s := sha256.Sum256([]byte(data))
	return hex.EncodeToString(s[:])
}

// listOf is the deployedList after a complete deploy of files.
func listOf(files []File) string {
	var lines []string
	for _, f := range files {
		lines = append(lines, f.Path+" "+sum(string(f.Data)))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n") + "\n"
}

// oldList is the same without sums, as an older tool wrote it.
func oldList(files []File) string {
	var b strings.Builder
	for line := range strings.Lines(listOf(files)) {
		p, _, _ := strings.Cut(line, " ")
		b.WriteString(p + "\n")
	}
	return b.String()
}

func put(t *testing.T, base, p, data string, mode os.FileMode) {
	t.Helper()
	p = filepath.Join(base, p)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // whatever the umask
		t.Fatal(err)
	}
}

func (w *world) put(t *testing.T, p, data string) {
	t.Helper()
	put(t, w.cfg.Base, p, data, 0o644)
}

func (w *world) remove(t *testing.T, p string) {
	t.Helper()
	if err := os.Remove(filepath.Join(w.cfg.Base, p)); err != nil {
		t.Fatal(err)
	}
}

// checkOut makes sha the pushed and checked out commit.
func (w *world) checkOut(sha string, config map[string]string) {
	w.l.head, w.l.origin, w.l.files = sha, sha, w.release(sha, config)
}

// newWorld: shaA is on the server and runs, shaB is pushed and checked out.
func newWorld(t *testing.T, s shape) *world {
	t.Helper()
	s.cfg.Base = filepath.Join(t.TempDir(), "a b'c\"$1`\\\\d") // any path must do
	cfg, err := s.cfg.complete()
	if err != nil {
		t.Fatal(err)
	}
	s.cfg = *cfg
	filesA := s.release(shaA, s.configA)
	for _, f := range filesA {
		mode := os.FileMode(0o644)
		if f.Exec {
			mode = 0o755
		}
		put(t, cfg.Base, f.Path, string(f.Data), mode)
	}
	for p, data := range s.own {
		put(t, cfg.Base, p, data, 0o600)
	}
	put(t, cfg.Base, deployedList, listOf(filesA), 0o644)

	out := &bytes.Buffer{}
	l := &fakeLocal{}
	r := &fakeRemote{procs: map[string]*proc{}, running: map[int]string{}}
	r.host = host{cfg: cfg, out: out, command: func(script string, stdin io.Reader) *exec.Cmd {
		r.calls++
		return shellCommand("bash", "-c")(script, stdin)
	}}
	for i, svc := range cfg.Services {
		r.procs[svc.Unit] = &proc{Name: svc.Unit, PID: 100 + i, Status: "running", Enabled: "enabled", Restarts: 3}
		r.running[100+i] = shaA
	}
	r.loaded = r.nginxFiles()
	for _, name := range cfg.Timers {
		r.timers = append(r.timers, goodTimer(name))
	}
	w := &world{&deployer{cfg: cfg, local: l, remote: r, out: out, sleep: func(time.Duration) {}}, s, cfg, l, r, out}
	w.checkOut(shaB, s.configB)
	return w
}

func goodTimer(name string) timer {
	t := timer{Name: name, Load: "loaded", Enabled: "enabled", Active: "active", Last: "Fri 2026-12-25 07:00:00 UTC", Triggers: name + ".service"}
	t.Triggered.Load, t.Triggered.Active, t.Triggered.Result, t.Triggered.Status = "loaded", "inactive", "success", "0"
	t.Triggered.Started = t.Last
	return t
}

// with returns config plus or minus some files; "" removes one.
func with(config, change map[string]string) map[string]string {
	config = maps.Clone(config)
	maps.Copy(config, change)
	maps.DeleteFunc(config, func(_, data string) bool { return data == "" })
	return config
}

// tree reads every file around base, what is beside it included.
func tree(t *testing.T, base string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(filepath.Dir(base), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(base, p)
		if err != nil {
			return err
		}
		if d.Type() == fs.ModeSymlink {
			files[rel], err = os.Readlink(p)
			return err
		}
		b, err := os.ReadFile(p)
		files[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func (w *world) tree(t *testing.T) map[string]string {
	t.Helper()
	return tree(t, w.cfg.Base)
}

// snapshot copies the server's files; the result puts them back.
func (w *world) snapshot(t *testing.T) (restore func()) {
	t.Helper()
	saved := filepath.Join(t.TempDir(), "saved")
	cp := func(from, to string) {
		if out, err := exec.Command("cp", "-Rp", from, to).CombinedOutput(); err != nil {
			t.Fatalf("cp: %v\n%s", err, out)
		}
	}
	cp(w.cfg.Base, saved)
	return func() {
		if err := os.RemoveAll(w.cfg.Base); err != nil {
			t.Fatal(err)
		}
		cp(saved, w.cfg.Base)
	}
}

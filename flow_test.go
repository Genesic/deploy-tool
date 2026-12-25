package deploy

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// flow is a real git repository with a real Go project, and a server that is
// reached through a fake ssh: a local shell. systemctl, sudo, nginx, curl and
// /proc are scripts; flock too where the machine has none.
type flow struct {
	cfg       Config
	repo, dir string
	out       bytes.Buffer
}

func git1(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newFlow(t *testing.T, s shape) *flow {
	t.Helper()
	dir := t.TempDir()
	f := &flow{cfg: s.cfg, repo: filepath.Join(dir, "repo"), dir: dir}
	f.cfg.Base = filepath.Join(dir, "server", "app")
	f.cfg.Test = nil
	cfg, err := f.cfg.complete()
	if err != nil {
		t.Fatal(err)
	}
	f.cfg = *cfg
	tool, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	git1(t, dir, "init", "-q", "--bare", "origin.git")
	git1(t, dir, "init", "-q", "-b", f.cfg.Branch, "repo")
	git1(t, f.repo, "remote", "add", "origin", filepath.Join(dir, "origin.git"))
	put(t, f.repo, "go.mod", "module example.com/app\n\ngo 1.24.2\n\nrequire github.com/Genesic/deploy-tool v0.0.0\n\nreplace github.com/Genesic/deploy-tool => "+strconv.Quote(tool)+"\n", 0o644)
	put(t, f.repo, "app/app_test.go", "package app\n\nimport \"testing\"\n\nfunc Test(t *testing.T) {}\n", 0o644)
	for _, d := range append([]string{"cmd/db-migrate"}, f.cfg.Binaries...) {
		put(t, f.repo, d+"/main.go", "package main\n\nimport \"github.com/Genesic/deploy-tool/buildinfo\"\n\nfunc main() { println(buildinfo.Commit()) }\n", 0o644)
	}
	for p, data := range s.configB {
		mode := os.FileMode(0o644)
		if strings.HasSuffix(p, ".sh") {
			mode = 0o755
		}
		put(t, f.repo, p, data, mode)
	}
	put(t, f.repo, "systemd/install.sh", "echo units installed\n", 0o755)
	put(t, f.repo, "migrations/1.sql", "sql", 0o644)
	f.push(t)

	for p, data := range s.own {
		put(t, f.cfg.Base, p, data, 0o600)
	}
	put(t, f.cfg.Base, deployedList, "", 0o644)

	// pid 100+i runs what the last restart found: a copy in dir/running.
	var show, exes string
	for i, svc := range f.cfg.Services {
		pid := strconv.Itoa(100 + i)
		show += "echo MainPID=" + pid + "; echo NRestarts=0; echo Id=" + svc.Unit + ".service; echo LoadState=loaded; echo SubState=running; echo UnitFileState=$(cat " + dir + "/state/" + svc.Unit + "); echo\n"
		exes += pid + ") p=" + bin(svc.Bin) + ";;\n"
		put(t, dir, "state/"+svc.Unit, "enabled", 0o644)
	}
	stub := func(name, script string) { put(t, dir, "stubs/"+name, "#!/bin/bash\n"+script, 0o755) }
	stub("ssh", "echo ssh >>"+dir+"/contacts\nfor script; do :; done\nexec bash -c \"$script\"\n")
	stub("sudo", "shift\nexec \"$@\"\n")
	stub("nginx", "exit 0\n")
	stub("curl", "if grep -q unhealthy nginx/example.com; then printf 502; else printf 200; fi\n")
	stub("systemctl", "case $1 in\nshow) "+show+";;\nrestart) mkdir -p "+dir+"/running; cp "+binDir+"/* "+dir+"/running/ 2>/dev/null; true;;\n*) echo \"unexpected systemctl $*\"; exit 1;;\nesac\n")
	stub("readlink", "pid=${1#/proc/}; case ${pid%/exe} in\n"+exes+"esac\ncd -P "+f.cfg.Base+"/${p%/*} && echo \"$(pwd -P)/${p##*/}\"\n") // the real path, as Linux gives it
	real, err := exec.LookPath("grep")
	if err != nil {
		t.Fatal(err)
	}
	stub("grep", "f=${@: -1}\ncase $f in /proc/*) pid=${f#/proc/}; case ${pid%/exe} in\n"+exes+"esac\nexec "+real+" \"${@:1:$#-1}\" "+dir+"/running/${p##*/};; esac\nexec "+real+" \"$@\"\n")
	if _, err := exec.LookPath("flock"); err != nil {
		stub("flock", `exec perl -MFcntl=:flock -e 'open(my $d, "<", $ARGV[4]) or die; flock($d, LOCK_EX|LOCK_NB) or exit 75; if (!fork) { close $d; exec @ARGV[5..$#ARGV] } wait; exit($? >> 8)' -- "$@"`+"\n")
	}
	t.Setenv("PATH", filepath.Join(dir, "stubs")+":"+os.Getenv("PATH"))
	t.Setenv("GOFLAGS", "-mod=invalid") // settings of the shell must not reach the build
	return f
}

func (f *flow) push(t *testing.T) string {
	t.Helper()
	git1(t, f.repo, "add", "-A")
	git1(t, f.repo, "commit", "-q", "-m", "x")
	git1(t, f.repo, "push", "-q", "origin", f.cfg.Branch)
	return git1(t, f.repo, "rev-parse", "HEAD")
}

// deployer is what run makes, without the wait.
func (f *flow) deployer(t *testing.T) *deployer {
	t.Helper()
	c, err := f.cfg.complete()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(f.repo)
	f.out.Reset()
	d := newDeployer(c, false, &f.out)
	d.sleep = func(time.Duration) {}
	return d
}

func (f *flow) contacted() bool {
	_, err := os.Stat(filepath.Join(f.dir, "contacts"))
	return err == nil
}

func TestFlow(t *testing.T) {
	for name, s := range shapes {
		t.Run(name, func(t *testing.T) {
			f := newFlow(t, s())
			d := f.deployer(t)
			sha := git1(t, f.repo, "rev-parse", "HEAD")
			if err := d.Deploy(); err != nil {
				t.Fatalf("%v\n%s", err, &f.out)
			}
			got := tree(t, f.cfg.Base)
			for _, dir := range f.cfg.Binaries {
				p := bin(path.Base(dir))
				if !strings.Contains(got[p], marker+sha) {
					t.Errorf("%s does not carry the commit", p)
				}
				if !strings.Contains(got[deployedList], p+" "+sum(got[p])+"\n") {
					t.Errorf("%s is not in the list", p)
				}
			}
			if got["nginx/example.com"] != "site B" || got["cmd/web/main.go"] != "" {
				t.Error("wrong files on the server")
			}
			for p, data := range s().own {
				if got[p] != data {
					t.Errorf("%s changed", p)
				}
			}
			for _, want := range []string{"units installed", "✅ 正在跑 " + sha[:12]} {
				if !strings.Contains(f.out.String(), want) {
					t.Errorf("output misses %q:\n%s", want, &f.out)
				}
			}
			if err := d.Status(); err != nil || strings.Contains(f.out.String(), "!") {
				t.Errorf("status: %v\n%s", err, &f.out)
			}

			// Another deploy holds the lock.
			before := tree(t, f.cfg.Base)
			release, err := d.remote.Lock()
			if err != nil {
				t.Fatal(err)
			}
			_, err = d.remote.Lock()
			wantErr(t, err, "另一次部署")
			release()

			put(t, f.dir, "state/"+f.cfg.Services[0].Unit, "disabled", 0o644)
			wantErr(t, d.checkEnabled(), f.cfg.Services[0].Unit+"：disabled")
			put(t, f.dir, "state/"+f.cfg.Services[0].Unit, "enabled", 0o644)

			// Tests that fail: the server is not even contacted.
			if err := os.Remove(filepath.Join(f.dir, "contacts")); err != nil {
				t.Fatal(err)
			}
			put(t, f.repo, "app/app_test.go", "package app\n\nimport \"testing\"\n\nfunc Test(t *testing.T) { t.Fatal() }\n", 0o644)
			wantErr(t, d.Deploy(), "工作樹不乾淨")
			f.push(t)
			wantErr(t, d.Deploy(), "測試沒過")
			if f.contacted() {
				t.Error("contacted the server")
			}
			if !maps.Equal(before, tree(t, f.cfg.Base)) {
				t.Error("files changed")
			}
		})
	}
}

// Base is a link to the real directory: only what is in it must not be one.
func TestFlowWithLinkedBase(t *testing.T) {
	f := newFlow(t, sharedEnv())
	real := filepath.Join(filepath.Dir(f.cfg.Base), "source")
	if err := errors.Join(os.Rename(f.cfg.Base, real), os.Symlink("source", f.cfg.Base)); err != nil {
		t.Fatal(err)
	}
	d := f.deployer(t)
	for range 2 {
		if err := d.Deploy(); err != nil {
			t.Fatalf("%v\n%s", err, &f.out)
		}
	}
	exe, _, err := d.remote.Exe(100)
	if err != nil || !strings.HasSuffix(exe, "/source/bin/web-server") {
		t.Errorf("exe %q %v: the test does not show the real path", exe, err)
	}
	if target, err := os.Readlink(f.cfg.Base); err != nil || target != "source" {
		t.Errorf("Base is now %q %v", target, err)
	}
}

// A binary that does not use buildinfo cannot be told apart later: refuse it.
func TestFlowWithoutStamp(t *testing.T) {
	f := newFlow(t, sharedEnv())
	put(t, f.repo, "cmd/web-server/main.go", "package main\n\nfunc main() {}\n", 0o644)
	f.push(t)
	wantErr(t, f.deployer(t).Deploy(), "web-server 編出來的 commit 標記是")
	if f.contacted() {
		t.Error("contacted the server")
	}
}

// The install script runs after the swap: a commit without it is refused long before.
func TestFlowWithoutInstallScript(t *testing.T) {
	f := newFlow(t, sharedEnv())
	if err := os.Remove(filepath.Join(f.repo, installUnits)); err != nil {
		t.Fatal(err)
	}
	f.push(t)
	wantErr(t, f.deployer(t).Deploy(), "沒有 "+installUnits)
	if f.contacted() {
		t.Error("contacted the server")
	}
}

// The migration is built from the commit; its marker proves it.
func TestFlowMigrate(t *testing.T) {
	f := newFlow(t, sharedEnv())
	m := *f.cfg.Migration
	m.Script = "grep -aoE '" + marker + "[0-9a-f]+' $dir/db-migrate"
	f.cfg.Migration = &m
	before := tree(t, f.cfg.Base)
	d := f.deployer(t)
	if err := d.Migrate(nil); err != nil {
		t.Fatalf("%v\n%s", err, &f.out)
	}
	if want := marker + git1(t, f.repo, "rev-parse", "HEAD"); !strings.Contains(f.out.String(), want) {
		t.Errorf("output misses %q:\n%s", want, &f.out)
	}
	if !maps.Equal(before, tree(t, f.cfg.Base)) {
		t.Error("files left behind or changed")
	}
}

// The new version answers 502: the real scripts put the old one back.
func TestFlowRollback(t *testing.T) {
	f := newFlow(t, sharedEnv())
	d := f.deployer(t)
	if err := d.Deploy(); err != nil {
		t.Fatalf("%v\n%s", err, &f.out)
	}
	good := git1(t, f.repo, "rev-parse", "HEAD")
	before := tree(t, f.cfg.Base)
	put(t, f.repo, "nginx/example.com", "unhealthy", 0o644)
	put(t, f.repo, "nginx/added.conf", "added", 0o644)
	f.push(t)
	wantErr(t, d.Deploy(), "已換回前一版，服務正常")
	if !maps.Equal(before, tree(t, f.cfg.Base)) {
		t.Error("files differ from the previous version")
	}
	if _, commit, err := d.remote.Exe(100); err != nil || commit != good {
		t.Errorf("runs %q %v, want %s", commit, err, good)
	}

	// status exits with 1 for a row with "!", with the whole table printed.
	status := func() (int, string) {
		var stdout, stderr bytes.Buffer
		return run(f.cfg, []string{"status"}, &stdout, &stderr), stdout.String()
	}
	if code, out := status(); code != 0 {
		t.Errorf("exit %d:\n%s", code, out)
	}
	put(t, f.cfg.Base, "bin/auth-server", marker+shaC, 0o755)
	if code, out := status(); code != 1 || !strings.Contains(out, "! auth-server ") || !strings.Contains(out, "  web-server ") || !strings.Contains(out, "origin/main=") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

// The connection that holds the lock ends right after it got the lock.
func TestLostLockFlow(t *testing.T) {
	f := newFlow(t, sharedEnv())
	put(t, f.dir, "transport/ssh", `#!/bin/bash
cd '`+f.dir+`'
case "${@: -1}" in *"exec flock "*) rm -f lost; stubs/ssh "$@" </dev/null; touch lost; exit 255;; esac
until test -e lost; do sleep 0.02; done
exec stubs/ssh "$@"
`, 0o755)
	t.Setenv("PATH", filepath.Join(f.dir, "transport")+":"+os.Getenv("PATH"))
	d := f.deployer(t)
	before := tree(t, f.cfg.Base)
	for name, run := range map[string]func() error{"deploy": d.Deploy, "migrate": func() error { return d.Migrate(nil) }} {
		f.out.Reset()
		if err := run(); err == nil || !strings.Contains(f.out.String(), errLockLost.Error()) {
			t.Errorf("%s: %v\n%s", name, err, &f.out)
		}
		if !maps.Equal(before, tree(t, f.cfg.Base)) {
			t.Errorf("%s: files changed", name)
		}
	}
}

// What git status hides counts as not clean, also from a subdirectory.
func TestStatusOfHiddenChanges(t *testing.T) {
	f := newFlow(t, sharedEnv())
	d := f.deployer(t)
	git1(t, f.repo, "update-index", "--assume-unchanged", "app.json")
	put(t, f.repo, "app.json", "changed", 0o644)
	t.Chdir(filepath.Join(f.repo, "cmd"))
	wantErr(t, d.Deploy(), "app.json")
	if f.contacted() {
		t.Error("contacted the server")
	}
}

func TestSymlinkInCommit(t *testing.T) {
	f := newFlow(t, sharedEnv())
	if err := os.Symlink("app.json", filepath.Join(f.repo, "link")); err != nil {
		t.Fatal(err)
	}
	f.push(t)
	wantErr(t, f.deployer(t).Deploy(), "link: 不支援的 git 項目")
}

func TestCommandLine(t *testing.T) {
	bad := sharedEnv().cfg
	bad.SSH = ""
	noMigration := sharedEnv().cfg
	noMigration.Migration = nil
	for _, c := range []struct {
		cfg    Config
		args   string
		code   int
		stderr string
	}{
		{perService().cfg, "", 2, "usage: deploy [--dry-run] deploy | status | migrate <tool>\n"},
		{perService().cfg, "migrate", 2, "migrate <tool>"},
		{noMigration, "migrate", 2, "usage: deploy [--dry-run] deploy | status\n"},
		{perService().cfg, "deploy web", 2, "usage"},
		{perService().cfg, "--nope deploy", 2, "nope"},
		{perService().cfg, "-h", 0, "usage"},
		{bad, "status", 1, "SSH"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(c.cfg, strings.Fields(c.args), &stdout, &stderr); code != c.code || !strings.Contains(stderr.String(), c.stderr) {
			t.Errorf("%q: exit %d, %q", c.args, code, &stderr)
		}
	}
}

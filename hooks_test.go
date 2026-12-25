package deploy

import (
	"bytes"
	"debug/buildinfo"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// upTo runs Deploy until it ends or dies, see fakeRemote.dieAt.
func (w *world) upTo() (dead bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			if _, dead = r.(died); !dead {
				panic(r)
			}
		}
	}()
	return false, w.Deploy()
}

// interrupted are the ways a server can be left by a deploy that was cut off.
func interrupted(t *testing.T) map[string]func(*world) {
	die := func(step int) func(*world) {
		return func(w *world) {
			w.r.dieAt = step
			if dead, err := w.upTo(); !dead {
				t.Fatalf("not interrupted: %v", err)
			}
			w.r.steps = nil
		}
	}
	return map[string]func(*world){
		"clean": func(*world) {}, "uploaded": die(3), "swapped": die(4), "restarted": die(6),
		"half swapped": func(w *world) {
			_, restore := w.cutSwap(3)
			wantErr(t, w.Deploy(), "重跑會接著做完")
			restore()
			w.r.steps = nil
		},
	}
}

// Whatever earlier deploys left, a failing BeforeSwap changes nothing. It runs
// with the lock, for the commit that is deployed, and can read the server.
func TestBeforeSwapFails(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		for name, prepare := range interrupted(t) {
			w := newWorld(t, s)
			w.cfg.NginxReload = "true"
			prepare(w)
			runs := 0
			w.cfg.BeforeSwap = func(src Source, s Server) error {
				runs++
				out, err := s.Read("look", "ls "+deployedList)
				if src.SHA != shaB || len(src.Files) == 0 || !w.r.locked || out != deployedList+"\n" || err != nil {
					t.Errorf("%s: %q, locked %v, read %q %v", name, src.SHA, w.r.locked, out, err)
				}
				return errors.New("assets are not there")
			}
			w.wantRefused(t, "assets are not there", "沒有任何改動")
			if runs != 1 || fmt.Sprint(w.r.steps) != "[nginx]" {
				t.Errorf("%s: ran %d times, steps %v", name, runs, w.r.steps)
			}
			w.cfg.BeforeSwap = nil
			w.mustDeploy(t)
		}
	})
}

// Neither step runs in a dry run or when something before it fails.
func TestStepsThatMustNotRun(t *testing.T) {
	s := sharedEnv()
	s.cfg.Timers = []string{"sitemap"}
	for name, c := range map[string]struct {
		set    func(*world)
		before bool // BeforeSwap runs
	}{
		"dry run":        {func(w *world) { w.dryRun, w.r.dryRun = true, true }, false},
		"tests":          {func(w *world) { w.l.testErr = errors.New("x") }, false},
		"locked":         {func(w *world) { w.r.locked = true }, false},
		"no env file":    {func(w *world) { w.remove(t, w.cfg.EnvFiles[0].Path) }, false},
		"not enabled":    {func(w *world) { w.r.procs[w.cfg.Services[0].Unit].Enabled = "disabled" }, false},
		"timer":          {func(w *world) { w.r.timers[0].Active = "inactive" }, false},
		"Check":          {func(w *world) { w.cfg.Check = func(Server) error { return errors.New("x") } }, false},
		"edited by hand": {func(w *world) { w.put(t, "nginx/example.com", "edited") }, false},
		"nginx": {func(w *world) {
			w.checkOut(shaB, w.configA)
			w.r.nginx = []error{errors.New("x")}
		}, false},
		"upload":     {func(w *world) { w.r.uploadErr = errors.New("x") }, true},
		"nginx file": {func(w *world) { w.r.nginx = []error{nil, errors.New("x")} }, true},
		"restart":    {func(w *world) { w.r.restartErr = errors.New("x") }, true},
		"health":     {func(w *world) { w.r.bad = w.cfg.Services[0].Unit }, true},
		"reload":     {func(w *world) { w.r.reloadErr = errors.New("x") }, true},
	} {
		w := newWorld(t, s)
		w.cfg.NginxReload = "true"
		var before, after bool
		w.cfg.BeforeSwap = func(Source, Server) error { before = true; return nil }
		w.cfg.AfterRestart = func(string, Server) error { after = true; return nil }
		c.set(w)
		if err := w.Deploy(); (err == nil) != (name == "dry run") {
			t.Errorf("%s: %v", name, err)
		}
		if before != c.before || after {
			t.Errorf("%s: BeforeSwap ran: %v, AfterRestart ran: %v", name, before, after)
		}
		if name == "dry run" {
			for _, want := range []string{"會執行專案的 BeforeSwap", "會執行專案的 AfterRestart", "就執行 true"} {
				if !strings.Contains(w.out.String(), want) {
					t.Errorf("dry run misses %q:\n%s", want, w.out)
				}
			}
		}
	}
}

func TestAfterRestartFails(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		w := newWorld(t, s)
		before := w.tree(t)
		var shas []string
		w.cfg.AfterRestart = func(sha string, _ Server) error {
			shas = append(shas, sha)
			if p := w.r.procs[w.cfg.Services[0].Unit]; w.r.running[p.PID] != sha {
				t.Errorf("runs %s", w.r.running[p.PID])
			}
			return errors.New("short url goes nowhere")
		}
		w.wantRolledBack(t, before, "short url goes nowhere")
		if !slices.Equal(shas, []string{shaB}) {
			t.Errorf("ran for %v: not for the previous version", shas)
		}
		wantErr(t, w.Deploy(), "只做了服務檢查，沒有對它執行 AfterRestart")
		w.cfg.AfterRestart = func(string, Server) error { return nil }
		w.mustDeploy(t)
	})
}

// Reload comes after the checks, and only when a file of nginx/ changed.
func TestReload(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		w := newWorld(t, s)
		w.cfg.NginxReload = "true"
		restart := "restart " + strings.Join(w.cfg.units(), ",")
		w.mustDeploy(t)
		if got, want := fmt.Sprint(w.r.steps), "[nginx upload swap nginx "+restart+" nginx reload]"; got != want {
			t.Errorf("steps %s, want %s", got, want)
		}
		for _, change := range []map[string]string{nil, {s.script: "changed"}} {
			w.r.steps = nil
			w.checkOut(shaC, with(s.configB, change))
			w.mustDeploy(t)
			if slices.Contains(w.r.steps, "reload") {
				t.Errorf("reload without a change: %v", w.r.steps)
			}
		}
	})
}

// A reload that fails counts as a failed deploy. When it fails for the old
// files as well, the next deploy makes up for it.
func TestReloadFails(t *testing.T) {
	w := newWorld(t, sharedEnv())
	w.cfg.NginxReload = "true"
	before := w.tree(t)
	w.r.reloadErr = errors.New("nginx is gone")
	w.wantRolledBack(t, before, "nginx is gone")

	w.r.reloadErr, w.r.sticky = errors.New("nginx is gone"), true
	wantErr(t, w.Deploy(), "但它也有問題")
	w.r.reloadErr, w.r.sticky, w.r.steps = nil, false, nil
	w.checkOut(shaC, w.configA)
	w.mustDeploy(t)
	if !slices.Contains(w.r.steps, "reload") {
		t.Errorf("steps %v", w.r.steps)
	}
}

// A deploy, good or rolled back, dies before any of its steps. Whatever the
// next one brings and however it ends, nginx then runs with the files in place.
func TestNginxRunsWithFilesInPlace(t *testing.T) {
	s := sharedEnv()
	after := func(fails bool) func(string, Server) error {
		return func(string, Server) error {
			if fails {
				return errors.New("smoke")
			}
			return nil
		}
	}
	for _, fails := range []bool{false, true} {
		start := func(t *testing.T, dieAt int) (w *world, dead bool, err error) {
			w = newWorld(t, s)
			w.cfg.NginxReload, w.cfg.AfterRestart = "true", after(fails)
			w.r.dieAt = dieAt
			dead, err = w.upTo()
			return w, dead, err
		}
		w, _, err := start(t, 0)
		if (err != nil) != fails {
			t.Fatal(err)
		}
		steps := -w.r.dieAt
		if want := map[bool]int{false: 8, true: 13}[fails]; steps != want {
			t.Errorf("fails %v: %d steps, want %d", fails, steps, want)
		}
		first := 1
		if fails { // what comes before AfterRestart is the same as above
			first = 9
		}
		for step := first; step <= steps+1; step++ { // the last one is not cut off
			for _, next := range []struct {
				name, sha string
				config    map[string]string
				fails     bool
			}{
				{"again", shaB, s.configB, false}, {"back to the old files", shaC, s.configA, false},
				{"again, fails", shaB, s.configB, true}, {"old files, fails", shaC, s.configA, true},
			} {
				t.Run(fmt.Sprintf("fails=%v/step %d/then %s", fails, step, next.name), func(t *testing.T) {
					t.Parallel()
					w, dead, _ := start(t, step)
					if dead != (step <= steps) {
						t.Fatalf("died: %v", dead)
					}
					w.r.dieAt = 0
					w.checkOut(next.sha, next.config)
					w.cfg.AfterRestart = after(next.fails)
					if err := w.Deploy(); (err != nil) != next.fails {
						t.Error(err)
					}
					if !maps.Equal(w.r.loaded, w.r.nginxFiles()) {
						t.Error("nginx runs with other files")
					}
				})
			}
		}
	}
}

// Nothing to go back to: the message says that nginx may not have the new files.
func TestReloadWithoutPreviousVersion(t *testing.T) {
	w := newWorld(t, sharedEnv())
	w.cfg.NginxReload = "true"
	w.remove(t, installUnits)
	w.r.bad = "app-b-web"
	wantErr(t, w.Deploy(), "nginx 可能還沒載入")
	w.r.bad = ""
	w.mustDeploy(t)
	if !maps.Equal(w.r.loaded, w.r.nginxFiles()) {
		t.Error("nginx runs with other files")
	}
}

// The commands run in Base, and any part of the test's output is shown.
func TestNginxCommands(t *testing.T) {
	w := newWorld(t, sharedEnv())
	w.cfg.NginxTest = "cat nginx/example.com; echo bad line >&2; false"
	err := w.r.host.NginxTest()
	wantErr(t, err, "site A")
	wantErr(t, err, "bad line")
	w.cfg.NginxTest = "test -f app.json # a comment"
	if err := w.r.host.NginxTest(); err != nil {
		t.Error(err)
	}
	w.cfg.NginxReload = "false\ntrue"
	w.r.holder = os.Getpid()
	wantErr(t, w.r.host.NginxReload(), "exit 1")
}

// Every timer and service in the way is named, before anything changes. The
// last run of the service does not matter here: the deploy may repair it.
func TestTimersRefused(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		s.cfg.Timers = []string{"good", "disabled", "stopped", "missing"}
		w := newWorld(t, s)
		w.r.timers[0].Triggered.Result = "exit-code"
		w.r.timers[1].Enabled = "disabled"
		w.r.timers[2].Active = "inactive"
		w.r.timers[3] = timer{Name: "missing", Load: "not-found", Active: "inactive"}
		w.r.procs[w.cfg.Services[0].Unit].Enabled = "disabled"
		w.wantRefused(t, w.cfg.Services[0].Unit+"：disabled", "\n  disabled.timer：disabled\n  stopped.timer：沒在執行（inactive）\n  missing.timer：沒有安裝（not-found）\n")
		if len(w.r.steps) != 0 {
			t.Errorf("steps %v", w.r.steps)
		}
		w.r.procs[w.cfg.Services[0].Unit].Enabled = "enabled"
		w.r.timers = w.r.timers[:1]
		w.mustDeploy(t)

		w.r.timersErr = errors.New("timers down")
		w.wantRefused(t, "timers down")
	})
}

func TestTimerStatus(t *testing.T) {
	const last = "Fri 2026-12-25 07:00:00 UTC"
	for name, c := range map[string]struct {
		set func(*timer)
		row string
	}{
		"good":       {func(*timer) {}, "  x.timer enabled active 上次觸發=" + last + " x.service 上次結果=success\n"},
		"running":    {func(t *timer) { t.Triggered.Active = "activating" }, "  x.timer enabled active 上次觸發=" + last + " x.service 上次結果=activating\n"},
		"never":      {func(t *timer) { t.Last, t.Triggered.Started = "", "" }, "  x.timer enabled active 上次觸發=還沒觸發過 x.service 上次結果=開機後還沒跑過\n"},
		"failed":     {func(t *timer) { t.Triggered.Result, t.Triggered.Status = "exit-code", "3" }, "! x.timer enabled active 上次觸發=" + last + " x.service 上次結果=exit-code（status 3）\n"},
		"no service": {func(t *timer) { t.Triggered.Load = "not-found" }, "! x.timer enabled active 上次觸發=" + last + " x.service 上次結果=not-found\n"},
		"disabled":   {func(t *timer) { t.Enabled = "disabled" }, "! x.timer disabled 上次觸發=" + last + " x.service 上次結果=success\n"},
		"missing":    {func(t *timer) { *t = timer{Name: "x", Load: "not-found", Active: "inactive"} }, "! x.timer 沒有安裝（not-found） 上次觸發=還沒觸發過 - 上次結果=-\n"},
	} {
		s := sharedEnv()
		s.cfg.Timers = []string{"x"}
		w := newWorld(t, s)
		c.set(&w.r.timers[0])
		err := w.Status()
		if (err != nil) != strings.HasPrefix(c.row, "!") {
			t.Errorf("%s: %v", name, err)
		}
		if !strings.Contains(w.out.String(), "\n"+c.row) || !strings.Contains(w.out.String(), "origin/main=") {
			t.Errorf("%s: misses %q:\n%s", name, c.row, w.out)
		}
	}

	s := sharedEnv()
	s.cfg.Timers = []string{"x"}
	w := newWorld(t, s)
	w.r.timersErr = errors.New("timers down")
	wantErr(t, w.Status(), "timers down")
	if !strings.Contains(w.out.String(), "! x.timer ?\n") {
		t.Errorf("no row:\n%s", w.out)
	}
}

// The real script with a systemctl that answers like systemd.
func TestTimersScript(t *testing.T) {
	stubs := t.TempDir()
	put(t, stubs, "systemctl", `#!/bin/bash
[ "$1" = show ] && [ "$2" = -p ] || exit 9
case "$3 ${@: -1}" in
*\ sitemap.timer) printf 'Unit=app-b-sitemap.service\nLastTriggerUSec=Fri 2026-12-25 07:00:01 UTC\nLoadState=loaded\nActiveState=active\nUnitFileState=enabled\n';;
*\ gone.timer) printf 'LoadState=not-found\nActiveState=inactive\nUnitFileState=\n';;
*\ app-b-sitemap.service) printf 'Result=exit-code\nExecMainStartTimestamp=n/a\nExecMainStatus=1\nLoadState=loaded\nActiveState=failed\n';;
*) exit 1;;
esac
`, 0o755)
	t.Setenv("PATH", stubs+":"+os.Getenv("PATH"))
	s := sharedEnv()
	s.cfg.Timers = []string{"gone", "sitemap"}
	w := newWorld(t, s)
	got, err := w.r.host.Timers()
	sitemap := goodTimer("sitemap")
	sitemap.Last, sitemap.Triggers = "Fri 2026-12-25 07:00:01 UTC", "app-b-sitemap.service"
	sitemap.Triggered.Active, sitemap.Triggered.Result, sitemap.Triggered.Status, sitemap.Triggered.Started = "failed", "exit-code", "1", ""
	if want := []timer{{Name: "gone", Load: "not-found", Active: "inactive"}, sitemap}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %+v %v\nwant %+v", got, err, want)
	}
	w.cfg.Timers = []string{"sitemap", "unknown"}
	if _, err := w.r.host.Timers(); err == nil {
		t.Error("a failing systemctl is accepted")
	}
	for _, bad := range []string{"", "oops", "Timer=a", "Timer=a\nLoadState=loaded\nActiveState=active\nUnit=a.service", "Timer=b\nLoadState=loaded\nActiveState=active"} {
		if _, err := parseTimers(bad, []string{"a"}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestMigrationWithoutEnv(t *testing.T) {
	s := sharedEnv()
	m := *s.cfg.Migration
	m.Env = EnvFile{}
	s.cfg.Migration, s.cfg.EnvFiles = &m, nil
	w := newWorld(t, s)
	if err := w.Migrate(nil); err != nil || !strings.Contains(w.out.String(), "applied") {
		t.Errorf("%v\n%s", err, w.out)
	}
}

// Every command names a Base that is not there, once, and status prints all rows.
func TestFlowWithoutBase(t *testing.T) {
	s := sharedEnv()
	m := *s.cfg.Migration
	m.Env = EnvFile{}
	s.cfg.Migration = &m
	s.cfg.Timers = []string{"sitemap"}
	f := newFlow(t, s)
	if err := os.Rename(f.cfg.Base, f.cfg.Base+".moved"); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func(*deployer) error{
		"status": (*deployer).Status, "deploy": (*deployer).Deploy, "migrate": func(d *deployer) error { return d.Migrate(nil) },
	} {
		for _, dryRun := range []bool{false, true} {
			d := f.deployer(t)
			d.local = &fakeLocal{} // only the server matters here
			d.dryRun, d.remote.(*host).dryRun = dryRun, dryRun
			err := run(d)
			wantErr(t, err, "伺服器上沒有 Base "+f.cfg.Base)
			if n := strings.Count(fmt.Sprint(err), f.cfg.Base); n != 1 {
				t.Errorf("%s: named %d times: %v", name, n, err)
			}
			for _, row := range []string{"! auth-server ", "! web-server ", "! sitemap.timer ?"} {
				if name == "status" && !strings.Contains(f.out.String(), row) {
					t.Errorf("status misses %q:\n%s", row, &f.out)
				}
			}
		}
	}
}

// A step that fails after the reload: everything goes back, and nginx reads the
// old files again. Both mains are in directories of the same name.
func TestFlowReloadThenAfterRestartFails(t *testing.T) {
	s := sharedEnv()
	s.cfg.Binaries = []string{"web/cmd", "auth/cmd"}
	s.cfg.BinaryNames = map[string]string{"web/cmd": "web-server", "auth/cmd": "auth-server", "cmd/db-migrate": "migrator"}
	f := newFlow(t, s)
	f.cfg.NginxTest = "echo test >>../nginx.log"
	f.cfg.NginxReload = "echo reload $(cat nginx/example.com) >>../nginx.log"
	var ran []string
	fail := false
	f.cfg.AfterRestart = func(sha string, _ Server) error {
		if ran = append(ran, sha); fail {
			return errors.New("redirect is wrong")
		}
		return nil
	}
	log := filepath.Join(filepath.Dir(f.cfg.Base), "nginx.log")
	wantLog := func(want string) {
		t.Helper()
		b, _ := os.ReadFile(log)
		if got := strings.Join(strings.Fields(string(b)), " "); got != want {
			t.Errorf("nginx log %q, want %q", got, want)
		}
		_ = os.Remove(log)
	}

	d := f.deployer(t)
	if err := d.Deploy(); err != nil {
		t.Fatalf("%v\n%s", err, &f.out)
	}
	wantLog("test test test reload site B")
	before := tree(t, f.cfg.Base)
	for name, dir := range map[string]string{"web-server": "web/cmd", "auth-server": "auth/cmd"} {
		if !strings.Contains(before[bin(name)], "example.com/app/"+dir) {
			t.Errorf("%s is not built from %s", name, dir)
		}
	}
	good := git1(t, f.repo, "rev-parse", "HEAD")
	src, err := d.local.Source(good)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := src.Build("cmd/db-migrate", "auth/cmd", "web/cmd")
	if err != nil || len(tools) != 3 || tools[0].Path != "migrator" || tools[1].Path != "auth-server" || !bytes.Contains(tools[2].Data, []byte("example.com/app/web/cmd")) {
		t.Errorf("Source.Build: %d files, %v", len(tools), err)
	}
	_, err = src.Build("web/cmd", "web/cmd")
	wantErr(t, err, "有兩個執行檔叫 web-server")

	put(t, f.repo, "nginx/example.com", "site C", 0o644)
	bad := f.push(t)
	fail = true
	err = d.Deploy()
	wantErr(t, err, "redirect is wrong")
	wantErr(t, err, "已換回前一版，服務正常（只做了服務檢查")
	wantLog("test test test reload site C test test reload site B")
	if !maps.Equal(before, tree(t, f.cfg.Base)) {
		t.Error("files differ from the previous version")
	}
	if _, commit, err := d.remote.Exe(100); err != nil || commit != good {
		t.Errorf("runs %q %v, want %s", commit, err, good)
	}
	if !slices.Equal(ran, []string{good, bad}) {
		t.Errorf("AfterRestart ran for %v", ran)
	}
}

// Some disks, like that of a Mac, take Web and web for one file: a binary is
// never another directory's program. Building nothing is an error.
func TestFlowBinariesOfTheirOwnDirectory(t *testing.T) {
	s := sharedEnv()
	s.cfg.BinaryNames = map[string]string{"web/App": "web", "auth/app": "auth"}
	f := newFlow(t, s)
	main, err := os.ReadFile(filepath.Join(f.repo, "cmd/web-server/main.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"web/App", "auth/app", "a/Tool", "b/tool", "b/V2", "web/v2"} {
		put(t, f.repo, dir+"/main.go", string(main), 0o644)
	}
	put(t, f.repo, "lib/tool/tool.go", "package tool\n", 0o644)
	sha := f.push(t)
	src, err := f.deployer(t).local.Source(sha)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ dirs, want []string }{ // no want: an error
		{[]string{"web/App", "auth/app"}, []string{"web", "auth"}},
		{[]string{"auth/app", "web/App"}, []string{"auth", "web"}},
		{[]string{"a/Tool", "b/tool", "web/App"}, []string{"Tool", "tool", "web"}},
		{[]string{"b/V2", "web/v2"}, nil}, // go names web/v2 "web"
		{[]string{"lib/tool", "a/Tool"}, nil},
	} {
		files, err := src.Build(c.dirs...)
		if (err != nil) != (c.want == nil) || len(files) != len(c.want) {
			t.Errorf("%v: %d files, %v", c.dirs, len(files), err)
			continue
		}
		for i, file := range files {
			info, err := buildinfo.Read(bytes.NewReader(file.Data))
			if err != nil {
				t.Fatal(err)
			}
			if file.Path != c.want[i] || info.Path != "example.com/app/"+c.dirs[i] {
				t.Errorf("%v: %s is built from %s", c.dirs, file.Path, info.Path)
			}
		}
	}
}

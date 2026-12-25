package deploy

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func wantErr(t *testing.T, err error, part string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), part) {
		t.Errorf("err = %v, want %q", err, part)
	}
}

// wantDeployed: the server has exactly the release plus its own files.
func (w *world) wantDeployed(t *testing.T) {
	t.Helper()
	want := maps.Clone(w.own)
	for _, f := range w.l.files {
		want[f.Path] = string(f.Data)
	}
	want[deployedList] = listOf(w.l.files)
	got := w.tree(t)
	for p, data := range want {
		if g, ok := got[p]; !ok || g != data {
			t.Errorf("%s: got %q (exists %v), want %q", p, g, ok, data)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("%s should not be there", p)
		}
	}
}

// wantRefused: Deploy fails with every part and changes nothing on the server.
func (w *world) wantRefused(t *testing.T, parts ...string) {
	t.Helper()
	before := w.tree(t)
	w.r.steps = nil
	err := w.Deploy()
	for _, part := range parts {
		wantErr(t, err, part)
	}
	if !maps.Equal(before, w.tree(t)) {
		t.Errorf("%v: files changed", parts)
	}
	if slices.ContainsFunc(w.r.steps, func(s string) bool { return strings.HasPrefix(s, "restart") }) {
		t.Errorf("%v: steps %v", parts, w.r.steps)
	}
}

func (w *world) mustDeploy(t *testing.T) {
	t.Helper()
	if err := w.Deploy(); err != nil {
		t.Fatalf("%v\n%s", err, w.out)
	}
	w.wantDeployed(t)
}

func TestDeploy(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		w := newWorld(t, s)
		w.mustDeploy(t)
		// Only the services restart: the other binaries would run right away.
		if got, want := fmt.Sprint(w.r.steps), "[nginx upload swap nginx restart "+strings.Join(w.cfg.units(), ",")+"]"; got != want {
			t.Errorf("steps %s, want %s", got, want)
		}
		for p, want := range map[string]os.FileMode{"nginx/example.com": 0o644, "nginx/geo/new.conf": 0o644, "nginx/geo": 0o755, w.script: 0o755,
			bin(w.cfg.Services[0].Bin): 0o755, w.cfg.EnvFiles[0].Path: 0o600} {
			if fi, err := os.Stat(filepath.Join(w.cfg.Base, p)); err != nil || fi.Mode().Perm() != want {
				t.Errorf("%s: %v %v, want %v", p, fi.Mode(), err, want)
			}
		}
		if w.r.locked {
			t.Error("still locked")
		}
		// Again: nothing to replace, still restarts (picks up a changed .env) and checks.
		w.mustDeploy(t)
		if !strings.Contains(w.out.String(), "更新 0 個、刪除 0 個") {
			t.Errorf("second deploy replaced files:\n%s", w.out)
		}
	})
}

func TestExecutableBitAlone(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		w := newWorld(t, s)
		if err := os.Chmod(filepath.Join(w.cfg.Base, w.script), 0o644); err != nil {
			t.Fatal(err)
		}
		s2, err := w.plan(w.l.files)
		if err != nil || !slices.Contains(s2.Put, w.script) {
			t.Errorf("lost executable bit is not repaired: %v %v", s2.Put, err)
		}
	})
}

// Refused here: the server is not even contacted.
func TestLocalRefusals(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		for part, set := range map[string]func(*world){
			"HEAD":   func(w *world) { w.l.head = shaC },
			"工作樹不乾淨": func(w *world) { w.l.status = "?? x" },
			"tests":  func(w *world) { w.l.testErr = errors.New("tests failed") },
		} {
			w := newWorld(t, s)
			set(w)
			w.wantRefused(t, part)
			if w.r.calls != 0 || (w.l.testErr == nil && w.l.builds != 0) {
				t.Errorf("%s: %d calls to the server, %d builds", part, w.r.calls, w.l.builds)
			}
		}
	})
}

// Refused by the checks on the server: no file changes, no restart.
func TestServerRefusals(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		for part, set := range map[string]func(*testing.T, *world){
			"已經前進":  func(_ *testing.T, w *world) { w.l.building = func() { w.l.origin = shaC } },
			"另一次部署": func(_ *testing.T, w *world) { w.r.locked = true },
			"nginx broken": func(_ *testing.T, w *world) {
				w.checkOut(shaB, w.configA) // nothing in nginx/ changes, so this deploy cannot repair it
				w.r.nginx = []error{errors.New("nginx broken")}
			},
			s.cfg.EnvFiles[0].Path: func(t *testing.T, w *world) { w.remove(t, w.cfg.EnvFiles[0].Path) },
			"deployed-files":       func(t *testing.T, w *world) { w.remove(t, deployedList) },
			".env_own":             func(t *testing.T, w *world) { w.put(t, deployedList, "nginx/.env_own\n") },
			"雜湊格式不對":               func(t *testing.T, w *world) { w.put(t, deployedList, "nginx/x $(id)\n") },
			"cut off":              func(_ *testing.T, w *world) { w.r.uploadErr = errors.New("cut off") },
		} {
			w := newWorld(t, s)
			set(t, w)
			w.wantRefused(t, part)
			if slices.Contains(w.r.steps, "swap") {
				t.Errorf("%s: steps %v", part, w.r.steps)
			}
		}
	})
}

func TestProjectCheck(t *testing.T) {
	w := newWorld(t, sharedEnv())
	w.put(t, ".env_local", "jwt_secret=dev\n")
	w.wantRefused(t, ".env_local must not be on the server")
}

// Missing settings are named; no value of the file is ever printed.
func TestMissingKeys(t *testing.T) {
	for name, c := range map[string]struct {
		env     string
		missing []string
	}{
		"all there":         {"db_dsn=s3cret=x\nexport jwt_secret=\"s3cret\"\n", nil},
		"no newline at end": {"db_dsn=s3cret\njwt_secret=s3cret", nil},
		"one missing":       {"db_dsn=s3cret\n", []string{"jwt_secret"}},
		"empty":             {"db_dsn=\njwt_secret=\"\"\n", []string{"db_dsn", "jwt_secret"}},
		"empty quotes":      {"db_dsn=''\njwt_secret=   # s3cret\n", []string{"db_dsn", "jwt_secret"}},
		"commented out":     {"# db_dsn=s3cret\njwt_secret=s3cret\n", []string{"db_dsn"}},
		"longer name":       {"old_db_dsn=s3cret\ndb_dsn_2=s3cret\njwt_secret=s3cret\n", []string{"db_dsn"}},
		"last one counts":   {"db_dsn=s3cret\ndb_dsn=\njwt_secret=s3cret\n", []string{"db_dsn"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, sharedEnv())
			w.put(t, ".env", c.env)
			if c.missing == nil {
				if err := w.Deploy(); err != nil {
					t.Error(err)
				}
				return
			}
			before := w.tree(t)
			err := w.Deploy()
			wantErr(t, err, "\n  .env "+strings.Join(c.missing, "\n  .env ")+"\n見")
			if err != nil && strings.Contains(err.Error()+w.out.String(), "s3cret") {
				t.Errorf("printed a value: %v\n%s", err, w.out)
			}
			if !maps.Equal(before, w.tree(t)) {
				t.Error("files changed")
			}
		})
	}
}

// The values that README names, with and without a comment: missing is what a
// shell reads as empty.
func TestEmptyKeysLikeShell(t *testing.T) {
	var env, ask strings.Builder
	var keys []string
	for _, export := range []string{"", "export ", "export  "} {
		for _, value := range []string{"", `""`, "''", "x", `"x"`, "'x'", `"#"`, "'#'", "#x", `""x`, "''x"} {
			for _, tail := range []string{"", " ", "\t", " # c", " #c", "\t# c", ` # "c"`, " # 'c'"} {
				k := fmt.Sprintf("k%d", len(keys))
				keys = append(keys, k)
				fmt.Fprintf(&env, "%s%s=%s%s\n", export, k, value, tail)
				fmt.Fprintf(&ask, "test -n \"$%s\" || echo .env %[1]s\n", k)
			}
		}
	}
	w := newWorld(t, sharedEnv())
	w.put(t, ".env", env.String())
	want, err := exec.Command("sh", "-c", "cd \"$1\" && . ./.env\n"+ask.String(), "sh", w.cfg.Base).Output()
	if err != nil {
		t.Fatal(err)
	}
	got, err := w.r.EmptyKeys([]EnvFile{{Path: ".env", Keys: keys}})
	if s := strings.Join(got, "\n") + "\n"; err != nil || s != string(want) {
		t.Errorf("err %v, got:\n%s\nwant:\n%s\nof:\n%s", err, s, want, &env)
	}
}

// Only a complete answer counts.
func TestPing(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cut-off":
			w.Header().Set("Content-Length", "2")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		case "/bad":
			w.WriteHeader(502)
		}
	}))
	defer srv.Close()
	w := newWorld(t, sharedEnv())
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	for path, want := range map[string]int{"/ping": 200, "/bad": 502, "/cut-off": 0} {
		if code, err := w.r.host.Ping(port, path); err != nil || code != want {
			t.Errorf("%s: %d %v, want %d", path, code, err, want)
		}
	}
}

func TestUnitNotEnabled(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		unit := s.cfg.Services[1].Unit
		for state, part := range map[string]string{"disabled": "：disabled", "": "：沒有安裝", "enabled-runtime": "：enabled-runtime"} {
			w := newWorld(t, s)
			w.r.procs[unit].Enabled = state
			w.wantRefused(t, unit+part)
			if err := w.Deploy(); strings.Contains(err.Error(), w.cfg.Services[0].Unit) {
				t.Errorf("names a unit that is enabled: %v", err)
			}
		}
	})
}

// wantRolledBack: Deploy fails with part, and the server is as it was before.
func (w *world) wantRolledBack(t *testing.T, before map[string]string, part string) {
	t.Helper()
	err := w.Deploy()
	wantErr(t, err, part)
	wantErr(t, err, "已換回前一版，服務正常")
	if after := w.tree(t); !maps.Equal(before, after) {
		t.Errorf("%s: files differ from the previous version", part)
	}
	for _, svc := range w.cfg.Services {
		if p := w.r.procs[svc.Unit]; w.r.running[p.PID] != shaA {
			t.Errorf("%s: %s runs %s", part, svc.Unit, w.r.running[p.PID])
		}
	}
}

// A failed check after the swap: non-zero, the reason, every service's commit,
// and the previous version is back.
func TestFailedChecks(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		a, b := s.cfg.Services[0].Unit, s.cfg.Services[1].Unit
		for part, set := range map[string]func(*world){
			b + "：" + s.cfg.Services[1].Path + " 回 502": func(w *world) { w.r.bad = b },
			a + "：一直重啟（30 秒內 restart 1→2）":              func(w *world) { w.r.crash = a },
			b + "：正在跑 aaaa":                             func(w *world) { w.r.stuck = b },
			"systemctl failed":                          func(w *world) { w.r.restartErr = errors.New("systemctl failed") },
			a + "：systemd 狀態是 \"auto-restart\"":         func(w *world) { w.r.down = a },
			b + "：systemd 狀態是 \"not-found\"":            func(w *world) { w.r.missing = b },
			"bad new nginx":                             func(w *world) { w.r.nginx = []error{nil, errors.New("bad new nginx")} },
		} {
			w := newWorld(t, s)
			before := w.tree(t)
			set(w)
			w.wantRolledBack(t, before, part)
			restarts := 2
			if part == "bad new nginx" {
				restarts = 1 // the new version never started
			}
			if n := strings.Count(fmt.Sprint(w.r.steps), "restart "); n != restarts {
				t.Errorf("%s: %d restarts", part, n)
			}
			for _, sha := range []string{shaB, shaA} { // when it failed, and after
				if !strings.Contains(w.out.String(), "disk="+sha[:12]+" running=") {
					t.Errorf("%s: no status in the output:\n%s", part, w.out)
				}
			}
			w.mustDeploy(t) // nothing is in the way of the next one
		}
	})
}

// The cause is not in the new version: the old one fails, too, and both are told.
func TestPreviousVersionFailsToo(t *testing.T) {
	w := newWorld(t, sharedEnv())
	before := w.tree(t)
	w.r.bad, w.r.sticky = "app-b-web", true
	err := w.Deploy()
	wantErr(t, err, "已換回前一版，但它也有問題")
	if n := strings.Count(fmt.Sprint(err), "app-b-web：/ping"); n != 2 {
		t.Errorf("the failure is named %d times: %v", n, err)
	}
	if !maps.Equal(before, w.tree(t)) {
		t.Error("files differ from the previous version")
	}
}

// Nothing complete was there before: the new version stays, and the next
// deploy still knows that it has nothing to go back to.
func TestNoPreviousVersion(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		for name, remove := range map[string]func(*world){
			"no binaries": func(w *world) {
				for _, svc := range w.cfg.Services {
					w.remove(t, bin(svc.Bin))
				}
			},
			"no install script": func(w *world) { w.remove(t, installUnits) },
		} {
			w := newWorld(t, s)
			remove(w)
			w.r.bad = w.cfg.Services[0].Unit
			for range 2 {
				wantErr(t, w.Deploy(), "沒有完整的前一版")
				if slices.Contains(w.r.steps, "restore") || !strings.Contains(w.tree(t)[bin(w.cfg.Services[0].Bin)], shaB) {
					t.Errorf("%s: the new version did not stay: %v", name, w.r.steps)
				}
			}
			w.r.bad = ""
			w.mustDeploy(t)
		}
	})
}

// The commit that runs already fails when it is deployed again.
func TestSameCommitFails(t *testing.T) {
	w := newWorld(t, sharedEnv())
	w.mustDeploy(t)
	w.r.bad = "app-b-web"
	wantErr(t, w.Deploy(), "沒有前一版可以換回")
	w.r.bad = ""
	w.mustDeploy(t)
}

// A service that is new in this commit goes away; the others go back.
func TestRollBackNewService(t *testing.T) {
	w := newWorld(t, sharedEnv())
	w.remove(t, "bin/auth-server")
	before := w.tree(t)
	w.r.bad = "app-b-auth"
	wantErr(t, w.Deploy(), "已換回前一版，服務正常")
	if !maps.Equal(before, w.tree(t)) {
		t.Error("files differ from the previous version")
	}
}

// Interrupted deploys never passed the checks: a rollback goes past them.
func TestRollBackPastInterruption(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		for _, cut := range []int{0, 1, 5, lastList} {
			w := newWorld(t, s)
			before := w.tree(t)
			w.checkOut(shaC, with(w.configB, map[string]string{"nginx/example.com": "never good", "nginx/only-in-c": "c"}))
			_, restore := w.cutSwap(cut)
			wantErr(t, w.Deploy(), "重跑會接著做完")
			restore()
			w.checkOut(shaB, w.configB)
			w.r.bad = w.cfg.Services[0].Unit
			w.wantRolledBack(t, before, " 回 502")
		}
	})
}

// An edit made while the new version was being checked is not lost.
func TestEditedBeforeRollback(t *testing.T) {
	w := newWorld(t, sharedEnv())
	w.r.bad = "app-b-web"
	var before map[string]string
	w.r.restoring = func() {
		w.put(t, "nginx/example.com", "edited")
		before = w.tree(t)
	}
	wantErr(t, w.Deploy(), errChanged.Error())
	if !strings.Contains(w.out.String(), "剛被改過： nginx/example.com") || !maps.Equal(before, w.tree(t)) {
		t.Errorf("not named or files changed:\n%s", w.out)
	}
}

// A rollback cut off after any of its lines, while a file becomes a directory
// or the other way round: the next deploy finishes.
func TestInterruptedRollback(t *testing.T) {
	file, dir := map[string]string{"nginx/x": "file"}, map[string]string{"nginx/x/y/z": "dir"}
	for name, c := range map[string]struct{ from, to map[string]string }{
		"file to directory": {file, dir}, "directory to file": {dir, file},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := sharedEnv()
			install := map[string]string{installUnits: "install"}
			s.configA = with(c.from, install)
			for cut, done := 1, false; !done; cut++ {
				w := newWorld(t, s)
				before := w.tree(t)
				w.checkOut(shaB, with(c.to, install))
				w.r.bad = "app-b-web"
				real, seen := w.r.command, false
				w.r.command = func(script string, stdin io.Reader) *exec.Cmd {
					if start := strings.Index(script, "cat "+deployedList+" "+prevDir); start >= 0 {
						seen = true
						lines := strings.Split(script[start:], "\n")
						if done = cut >= len(lines); !done {
							script = script[:start] + strings.Join(lines[:cut], "\n") + "\nexit 1"
						}
					}
					return real(script, stdin)
				}
				err := w.Deploy()
				if !seen {
					t.Fatalf("no rollback: %v", err)
				}
				if done {
					wantErr(t, err, "服務正常")
					if !maps.Equal(before, w.tree(t)) {
						t.Error("files differ from the previous version")
					}
				} else {
					wantErr(t, err, "換回前一版時停下")
				}
				w.r.command = real
				w.r.bad = ""
				interrupted := w.snapshot(t)
				for sha, config := range map[string]map[string]string{shaB: c.to, shaC: c.from} {
					interrupted()
					w.checkOut(sha, with(config, install))
					if err := w.Deploy(); err != nil {
						t.Fatalf("cut after line %d, then %v: %v", cut, config, err)
					}
					w.wantDeployed(t)
				}
			}
		})
	}
}

// The server can have a bad nginx file already, from a person or an older
// tool. The commit that repairs it must still get through.
func TestRepairNginx(t *testing.T) {
	for name, broken := range map[string]map[string]string{
		"file edited":  {"nginx/example.com": "broken"},
		"file removed": {"nginx/extra.conf": "broken"},
	} {
		t.Run(name, func(t *testing.T) {
			forShapes(t, func(t *testing.T, s shape) {
				s.configA = with(s.configA, broken)
				w := newWorld(t, s)
				w.mustDeploy(t)
			})
		})
	}
}

func TestWithoutNginx(t *testing.T) {
	s := sharedEnv()
	s.cfg.NoNginx = true
	w := newWorld(t, s)
	w.mustDeploy(t)
	if slices.Contains(w.r.steps, "nginx") {
		t.Errorf("steps %v", w.r.steps)
	}
}

func TestFailuresAreReportedTogether(t *testing.T) {
	w := newWorld(t, perService())
	w.r.bad, w.r.stuck = "app-a-backend", "app-a-web"
	err := w.Deploy()
	wantErr(t, err, "app-a-backend：/ping")
	wantErr(t, err, "app-a-web：正在跑")
}

// Someone edited files on the server: the deploy stops and names them all.
// Committing the same content, or putting the old one back, resolves it.
func TestEditedOnServer(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		edit := func(t *testing.T) *world {
			w := newWorld(t, s)
			w.put(t, "nginx/example.com", "site edited")
			w.put(t, "nginx/gone.conf", "gone, edited") // configB deletes this one
			w.wantRefused(t, "在伺服器上被改過：\n  nginx/example.com\n  nginx/gone.conf\n")
			if len(w.r.steps) != 0 {
				t.Errorf("steps %v", w.r.steps)
			}
			w.dryRun, w.r.dryRun = true, true
			w.wantRefused(t, "nginx/example.com") // a dry run tells too
			w.dryRun, w.r.dryRun = false, false
			return w
		}
		t.Run("committed", func(t *testing.T) {
			w := edit(t)
			w.checkOut(shaC, with(w.configB, map[string]string{"nginx/example.com": "site edited", "nginx/gone.conf": "gone, edited"}))
			w.mustDeploy(t)
		})
		t.Run("put back", func(t *testing.T) {
			w := edit(t)
			w.put(t, "nginx/example.com", "site A")
			w.remove(t, "nginx/gone.conf")
			w.mustDeploy(t)
		})
	})
}

// A file this deploy would not touch is no reason to stop... unless it differs:
// then the deploy would replace it, also when the commit did not change it.
func TestEditedButUnchangedInCommit(t *testing.T) {
	w := newWorld(t, sharedEnv())
	w.put(t, "app.json", "edited")
	w.wantRefused(t, "在伺服器上被改過：\n  app.json\n")
}

func TestBinariesAreAlwaysReplaced(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		w := newWorld(t, s)
		w.put(t, bin(w.cfg.Services[0].Bin), "built by hand")
		w.mustDeploy(t)
	})
}

// Whatever a person does to any config file, before the checks or during the
// upload: a deploy either stops without a change or leaves exactly the commit.
func TestChangedByHand(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		const missing = "nginx/missing.conf"
		bin := bin(s.cfg.Services[0].Bin)
		oldScript, oldJob := binDir+"/old.sh", binDir+"/jobs/old.sh"
		s.cfg.Retired = append(s.cfg.Retired, oldScript, oldJob)
		s.configA = with(s.configA, map[string]string{missing: "missing", oldScript: "old", oldJob: "old"})

		link := func(t *testing.T, w *world, p string) {
			target := filepath.Join(w.cfg.Base, "logs/linked")
			if err := errors.Join(os.Rename(filepath.Join(w.cfg.Base, p), target), os.Symlink(target, filepath.Join(w.cfg.Base, p))); err != nil {
				t.Fatal(err)
			}
		}
		all := with(s.configA, s.configB)
		all[bin] = "a binary"
		for p := range all {
			exists := (s.configA[p] != "" || p == bin) && p != missing
			linkTo := func(target string) func(*testing.T, *world) {
				return func(t *testing.T, w *world) {
					if exists {
						w.remove(t, p)
					}
					link := filepath.Join(w.cfg.Base, p)
					if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Symlink(filepath.Join(w.cfg.Base, target), link)); err != nil {
						t.Fatal(err)
					}
				}
			}
			for kind, change := range map[string]func(*testing.T, *world){
				"edit": func(t *testing.T, w *world) { w.put(t, p, "by hand") },
				"remove": func(t *testing.T, w *world) {
					if exists {
						w.remove(t, p)
					}
				},
				"link": func(t *testing.T, w *world) {
					if !exists {
						w.put(t, p, all[p])
					}
					link(t, w, p)
				},
				"broken link":         linkTo("nowhere"),
				"link to a directory": linkTo("logs"),
				"link to a new file":  linkTo("nginx/geo/new2.conf"),
				"linked directory": func(t *testing.T, w *world) {
					if dir := filepath.Dir(p); dir != "." {
						w.put(t, dir+"/kept", "")
						link(t, w, dir)
					} else {
						link(t, w, p)
					}
				},
			} {
				for _, during := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/during=%v", p, kind, during), func(t *testing.T) {
						t.Parallel()
						w := newWorld(t, s)
						w.remove(t, missing)
						var before map[string]string
						by := func() {
							change(t, w)
							before = w.tree(t)
							maps.DeleteFunc(before, func(p, _ string) bool { return strings.Contains(p, "/deploy-new/") })
						}
						if during {
							w.r.uploaded = by
						} else {
							by()
						}
						// Removing a file is how to drop an edit; a binary is always replaced.
						ok := kind == "remove" && (!during || !exists || p == bin) || kind == "edit" && p == bin
						err := w.Deploy()
						if ok != (err == nil) {
							t.Fatalf("Deploy: %v\n%s", err, w.out)
						}
						if err != nil {
							name := p
							if dir := filepath.Dir(p); kind == "linked directory" && dir != "." {
								name = dir
							}
							if !slices.Contains(strings.Fields(err.Error()+w.out.String()), name) {
								t.Errorf("not named: %v\n%s", err, w.out)
							}
							after := w.tree(t)
							if kind == "linked directory" && name == binDir { // the upload stays: not even that is touched behind a link
								maps.DeleteFunc(after, func(p, _ string) bool { return strings.Contains(p, "/deploy-new/") })
							}
							if !maps.Equal(before, after) {
								t.Error("files changed")
							}
							if !during && len(w.r.steps) != 0 {
								t.Errorf("found late: steps %v", w.r.steps)
							}
							return
						}
						w.wantDeployed(t)
					})
				}
			}
		}
	})
}

// Nothing changes on the server once the lock is lost, whatever comes next.
func TestLostLock(t *testing.T) {
	w := newWorld(t, perService())
	s, err := w.plan(w.l.files)
	if err != nil {
		t.Fatal(err)
	}
	before := w.tree(t)
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	for _, holder := range []int{0, gone.Process.Pid} {
		w.r.holder = holder
		for name, change := range map[string]func() error{
			"upload":  func() error { return w.r.host.Upload(w.l.files) },
			"swap":    func() error { return w.r.host.Swap(s) },
			"restart": w.r.host.Restart,
			"accept":  w.r.host.Accept,
			"restore": func() error { return w.r.host.Restore(previous{Files: []string{"nginx/gone.conf"}}, s) },
			"migrate": func() error { return w.r.host.Migrate(&Migration{Script: "touch migrated"}, nil) },
		} {
			w.out.Reset()
			err := change()
			if err == nil || !strings.Contains(err.Error()+w.out.String(), errLockLost.Error()) {
				t.Errorf("%s, holder %d: %v\n%s", name, holder, err, w.out)
			}
			if name == "swap" && !errors.Is(err, errLockLost) {
				t.Errorf("swap: %v", err)
			}
			if !maps.Equal(before, w.tree(t)) {
				t.Fatalf("%s, holder %d: files changed", name, holder)
			}
		}
	}
}

// binDir became a link to a place that has files under the tool's own names:
// no step may empty them, not even to clean up.
func TestLinkedBinDir(t *testing.T) {
	w := newWorld(t, sharedEnv())
	plan, err := w.plan(w.l.files)
	if err != nil {
		t.Fatal(err)
	}
	for _, own := range []string{"logs/deploy-new/x", "logs/migrate-tmp/x"} {
		w.put(t, own, "x")
	}
	p := filepath.Join(w.cfg.Base, binDir)
	if err := errors.Join(os.Rename(p, p+".saved"), os.Symlink(filepath.Join(w.cfg.Base, "logs"), p)); err != nil {
		t.Fatal(err)
	}
	before := w.tree(t)
	w.r.holder = os.Getpid()
	for name, change := range map[string]func() error{
		"upload":  func() error { return w.r.host.Upload(w.l.files) },
		"swap":    func() error { return w.r.host.Swap(plan) },
		"restart": w.r.host.Restart,
		"migrate": func() error { return w.Migrate(nil) },
	} {
		w.out.Reset()
		if err := change(); err == nil || !strings.Contains(w.out.String(), "是連結： "+binDir+"\n") {
			t.Errorf("%s: %v\n%s", name, err, w.out)
		}
		w.r.holder = os.Getpid() // Migrate gave it back
		if !maps.Equal(before, w.tree(t)) {
			t.Fatalf("%s: files changed", name)
		}
	}
}

// Linux refuses an argument of 128 KiB: no script may grow into it.
func TestManyFiles(t *testing.T) {
	s := sharedEnv()
	for i := range 700 {
		p := fmt.Sprintf("nginx/a-directory-with-many-files/%04d.conf", i)
		if s.configB[p] = "new"; i%2 == 0 {
			s.configA[p] = "new" // stays as it is
		}
	}
	w := newWorld(t, s)
	real := w.r.command
	w.r.command = func(script string, stdin io.Reader) *exec.Cmd {
		cmd := real(script, stdin)
		for _, arg := range cmd.Args {
			if len(arg) > 4<<10 {
				t.Errorf("an argument of %d bytes: %.80q", len(arg), arg)
			}
		}
		return cmd
	}
	w.mustDeploy(t)
}

// A connection that ends while the script is sent must not run half of it.
func TestCutOffScript(t *testing.T) {
	dir := t.TempDir()
	script := "cd '" + dir + "'\ntouch a\nf() {\ntouch b\n}\nf"
	sent, err := io.ReadAll(shellCommand("bash", "-c")(script, nil).Stdin)
	if err != nil {
		t.Fatal(err)
	}
	last := strings.LastIndex(string(sent), "}")
	for n := range len(sent) + 1 {
		cmd := exec.Command("bash", "--norc")
		cmd.Stdin = strings.NewReader(string(sent[:n]))
		_ = cmd.Run()
		_, err := os.Stat(filepath.Join(dir, "a"))
		if ran := err == nil; ran != (n > last) {
			t.Fatalf("%d of %d bytes sent: ran = %v", n, len(sent), ran)
		}
	}
}

// A list without sums, as an older tool wrote it: files equal to the new
// version are fine, others may have been edited.
func TestOldList(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		w := newWorld(t, s)
		w.put(t, deployedList, oldList(w.release(shaA, w.configA)))
		var differ []string
		for p, data := range w.configA {
			if w.configB[p] != data {
				differ = append(differ, p)
			}
		}
		slices.Sort(differ)
		err := w.Deploy()
		wantErr(t, err, "沒有它的雜湊")
		for _, p := range differ {
			wantErr(t, err, "\n  "+p+"\n")
		}
		if err != nil && (strings.Contains(err.Error(), "install.sh") || strings.Contains(err.Error(), "在伺服器上被改過")) {
			t.Errorf("lists too much: %v", err)
		}

		// The same content as on the server deploys, and brings the sums.
		w.checkOut(shaC, w.configA)
		w.mustDeploy(t)
		w.checkOut(shaB, w.configB)
		w.mustDeploy(t)

		// Or a person looked at the differences and added the sums.
		w = newWorld(t, s)
		w.put(t, deployedList, oldList(w.release(shaA, nil))+listOf(w.release(shaA, w.configA)))
		w.mustDeploy(t)
	})
}

// A file that a person put where the new version has one, too.
func TestUnlistedFile(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		w := newWorld(t, s)
		w.put(t, "nginx/geo/new.conf", "made by hand")
		w.wantRefused(t, "沒有它的雜湊", "\n  nginx/geo/new.conf\n")
		w.put(t, "nginx/geo/new.conf", "new") // the same content
		w.mustDeploy(t)
	})
}

// Something else is where a file goes: found before any file is replaced.
func TestFileInTheWay(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		for name, c := range map[string]struct {
			make   func(*world)
			listed string
		}{
			"directory with a file":    {func(w *world) { w.put(t, "nginx/geo/new.conf/own", "x") }, "nginx/geo/new.conf/own"},
			"file as parent directory": {func(w *world) { w.put(t, "nginx/geo", "x") }, "nginx/geo"},
			"broken link": {func(w *world) {
				w.put(t, "nginx/geo/other", "x")
				if err := os.Symlink("nowhere", filepath.Join(w.cfg.Base, "nginx/geo/new.conf")); err != nil {
					t.Fatal(err)
				}
			}, "nginx/geo/new.conf"},
		} {
			w := newWorld(t, s)
			c.make(w)
			wantErr(t, w.Deploy(), "：\n  "+c.listed+"\n")
			if len(w.r.steps) != 0 {
				t.Errorf("%s: steps %v", name, w.r.steps)
			}

			w = newWorld(t, s) // and when it appears during the upload
			var before map[string]string
			w.r.uploaded = func() {
				c.make(w)
				before = w.tree(t)
				maps.DeleteFunc(before, func(p, _ string) bool { return strings.Contains(p, "/deploy-new/") })
			}
			wantErr(t, w.Deploy(), "沒有任何改動")
			if !slices.Contains(strings.Fields(w.out.String()), c.listed) || !maps.Equal(before, w.tree(t)) {
				t.Errorf("%s: not named or files changed:\n%s", name, w.out)
			}
		}
	})
}

const lastList = -1 // for cutSwap: everything is moved, only the final list is missing

// cutSwap makes the next swaps stop after some lines, counted from the first
// one that changes something: at 0 nothing has changed yet. *complete tells
// whether the last swap was shorter than that.
func (w *world) cutSwap(after int) (complete *bool, restore func()) {
	real, complete := w.r.command, new(bool)
	w.r.command = func(script string, stdin io.Reader) *exec.Cmd {
		if strings.Contains(script, stageDir+"/.list") {
			lines := strings.Split(script, "\n")
			var lists []int
			for i, line := range lines {
				if strings.HasPrefix(line, "printf ") {
					lists = append(lists, i)
				}
			}
			n := lists[0] + after
			if after == lastList {
				n = lists[1]
			}
			if *complete = n >= len(lines); !*complete {
				script = strings.Join(lines[:n], "\n") + "\nexit 1"
			}
		}
		return real(script, stdin)
	}
	return complete, func() { w.r.command = real }
}

// A swap cut off halfway, then a deploy of another commit: files that only
// the interrupted commit had are removed too.
func TestInterruptedSwap(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		w := newWorld(t, s)
		w.checkOut(shaB, with(w.configB, map[string]string{"nginx/only-in-b": "b"}))
		_, restore := w.cutSwap(lastList)
		wantErr(t, w.Deploy(), "重跑會接著做完")
		if _, ok := w.tree(t)["nginx/only-in-b"]; !ok {
			t.Fatal("the test did not interrupt after the files were moved")
		}
		// The next deploy finds these files in place and has nothing to say about them.
		if !strings.Contains(w.out.String(), "👉 reload nginx") {
			t.Errorf("no reminder for the files already moved:\n%s", w.out)
		}

		restore()
		w.checkOut(shaC, w.configA)
		w.mustDeploy(t)
	})
}

// Two different commits, the first cut off after any of its lines, then a
// third, the same again or the old one: what the interrupted ones left is never
// taken for an edit.
func TestInterruptedTwice(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		x := func(data string) map[string]string {
			return with(s.configA, map[string]string{"nginx/example.com": data, "nginx/x": data})
		}
		for cut := range 9 { // two lists, three lines for each of the two files, one to clean up
			t.Run(fmt.Sprint(cut), func(t *testing.T) {
				t.Parallel()
				w := newWorld(t, s)
				w.checkOut(shaA, x("one"))
				complete, restore := w.cutSwap(cut)
				wantErr(t, w.Deploy(), "重跑會接著做完")
				if *complete {
					t.Error("not interrupted")
				}
				restore()
				w.checkOut(shaA, x("two"))
				_, restore = w.cutSwap(lastList)
				wantErr(t, w.Deploy(), "重跑會接著做完")
				restore()
				interrupted := w.snapshot(t)
				for _, last := range []string{"two", "three", "site A"} {
					interrupted()
					w.checkOut(shaA, x(last))
					if err := w.Deploy(); err != nil {
						t.Fatalf("then %q: %v", last, err)
					}
					w.wantDeployed(t)
				}
			})
		}
	})
}

// After an interruption an edit is still an edit.
func TestEditedAfterInterruption(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		w := newWorld(t, s)
		_, restore := w.cutSwap(lastList)
		wantErr(t, w.Deploy(), "重跑會接著做完")
		restore()
		w.put(t, "nginx/example.com", "edited")
		w.checkOut(shaC, w.configA)
		w.wantRefused(t, "在伺服器上被改過：\n  nginx/example.com\n")
	})
}

// A swap cut off after any of its lines, while a file becomes a directory or
// the other way round: both a rerun and going back to the old layout finish.
func TestInterruptedAnywhere(t *testing.T) {
	file, dir := map[string]string{"nginx/x": "file"}, map[string]string{"nginx/x/y/z": "dir"}
	for name, c := range map[string]struct{ from, to map[string]string }{
		"file to directory": {file, dir}, "directory to file": {dir, file},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			forShapes(t, func(t *testing.T, s shape) {
				s.configA = c.from
				for cut, done := 0, false; !done; cut++ {
					w := newWorld(t, s)
					w.checkOut(shaA, c.to)
					complete, restore := w.cutSwap(cut)
					err := w.Deploy()
					if done = *complete; (err == nil) != done {
						t.Fatalf("cut after line %d: %v", cut, err)
					}
					restore()
					interrupted := w.snapshot(t)
					for _, then := range []map[string]string{c.to, c.from} {
						interrupted()
						w.checkOut(shaA, then)
						if err := w.Deploy(); err != nil {
							t.Fatalf("cut after line %d, then %v: %v", cut, then, err)
						}
						w.wantDeployed(t)
					}
				}
			})
		})
	}
}

func TestFileBecomesDirectory(t *testing.T) {
	w := newWorld(t, perService())
	for _, config := range []map[string]string{{"nginx/x": "file"}, {"nginx/x/y/z": "dir"}, {"nginx/x": "file"}} {
		w.checkOut(shaB, config)
		w.mustDeploy(t)
	}
}

func TestDryRun(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		w := newWorld(t, s)
		w.dryRun, w.r.dryRun = true, true
		before := w.tree(t)
		if err := w.Deploy(); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(before, w.tree(t)) {
			t.Error("dry run changed files")
		}
		for _, want := range []string{"刪除 nginx/gone.conf", "刪除 " + w.retired, "換成新版 nginx/example.com", "換成新版 " + bin(w.cfg.Services[0].Bin)} {
			if !strings.Contains(w.out.String(), "[dry-run] "+want) {
				t.Errorf("output misses %q:\n%s", want, w.out)
			}
		}
		if strings.Contains(w.out.String(), w.script) {
			t.Error("lists a file that does not change")
		}
	})
}

func TestReminders(t *testing.T) {
	w := newWorld(t, perService())
	for changed, want := range map[string]string{
		"nginx/example.com": "👉 reload nginx\n",
		"infra/backup.sh":   "👉 see infra/README.md\n",
		"nginx/geo/x":       "",
		"bin/api":           "",
	} {
		w.out.Reset()
		w.remind([]string{changed})
		if w.out.String() != want {
			t.Errorf("%s: %q", changed, w.out)
		}
	}
}

func TestStatus(t *testing.T) {
	w := newWorld(t, perService())
	w.put(t, "bin/web", marker+shaB)
	w.put(t, "bin/report", "no marker")
	w.remove(t, "bin/lists")
	wantErr(t, w.Status(), "有標「!」的項目")
	for _, want := range []string{
		"  api          disk=aaaaaaaaaaaa running=aaaaaaaaaaaa running",
		"! web          disk=bbbbbbbbbbbb running=aaaaaaaaaaaa running",
		"  report       disk=unknown",
		"  lists        disk=missing",
		"origin/master=bbbbbbbbbbbb",
	} {
		if !strings.Contains(w.out.String(), want) {
			t.Errorf("status misses %q:\n%s", want, w.out)
		}
	}
}

func TestManaged(t *testing.T) {
	c, err := perService().cfg.complete()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"bin/api", "bin/lists", "bin/old-job", "infra/.env.example", "infra/db/setup.sh", "nginx/example.com", "public/ads.txt", "scripts/run-lists.sh", "systemd/install.sh", "old_release.json"} {
		if !c.managed(p) {
			t.Errorf("%s should be managed", p)
		}
	}
	refused := []string{
		"", ".", "/etc/passwd", "infra/../.env.api", "infra//x", "infra/", "infra/a b", "infra/$(x)", "infra/x\n", "infra/data/x",
		deployedList, stageDir, prevDir + "/files/bin/api", "bin/deploy-new/api", "bin/api.prev", "migrations/x.sql", "app/web/x.go",
		"tools/lists/main.go", "public/reports", "infra/.env.prod", "nginx/logs/x",
	}
	c.Retired = append(c.Retired, deployedList, stageDir, "bin/deploy-new/api", migrateDir+"/x") // not even when a setting names them
	refused = slices.AppendSeq(refused, maps.Keys(perService().own))
	for _, p := range refused {
		if p != "nginx/hand-made.conf" && c.managed(p) { // may be deployed one day; unlisted, so never deleted
			t.Errorf("%s must not be managed", p)
		}
	}
	w := newWorld(t, perService())
	if err := w.r.host.Swap(swap{Delete: []string{"infra/.env"}}); err == nil {
		t.Error("Swap accepted infra/.env")
	}
}

// What belongs to the server is never managed, wherever it is and whatever names it.
func TestProtected(t *testing.T) {
	forShapes(t, func(t *testing.T, s shape) {
		for _, dir := range []string{"", "nginx/", binDir + "/", binDir + "/jobs/"} {
			for _, name := range []string{".env", ".env.worker", ".env/x", "logs", "logs/x", "a/logs/b", "kept"} {
				p := dir + name
				c := s.cfg
				c.Keep = func(p string) bool { return path.Base(p) == "kept" }
				if _, err := c.complete(); err != nil {
					t.Fatal(err)
				}
				for field, set := range map[string]func(*Config){
					"ConfigFiles": func(c *Config) { c.ConfigFiles = append(slices.Clone(c.ConfigFiles), p) },
					"Retired":     func(c *Config) { c.Retired = append(slices.Clone(c.Retired), p) },
				} {
					c := c
					set(&c)
					if _, err := c.complete(); err == nil {
						t.Errorf("%s accepted in %s", p, field)
					}
					if c.managed(p) {
						t.Errorf("%s in %s is managed", p, field)
					}
				}

				w := newWorld(t, s)
				w.cfg.Keep = c.Keep
				w.cfg.Retired = append(slices.Clone(w.cfg.Retired), p)
				w.put(t, deployedList, p+" "+sum("x")+"\n")
				w.wantRefused(t, p)
			}
		}
	})
}

func TestConfigOf(t *testing.T) {
	c := perService().cfg
	got, err := c.configOf([]File{{Path: "nginx/a"}, {Path: "app/x.go"}, {Path: "migrations/1.sql"}, {Path: ".env.example"}})
	if err != nil || len(got) != 1 || got[0].Path != "nginx/a" {
		t.Errorf("got %v %v", got, err)
	}
	for _, p := range []string{"infra/.env", "public/reports/x", "nginx/a b"} {
		if _, err := c.configOf([]File{{Path: p}}); err == nil {
			t.Errorf("%s accepted", p)
		}
	}
}

// Output of systemctl show on systemd 257: the keys come in systemd's order.
const systemctlShow = `MainPID=7
NRestarts=3
Id=app-a-api.service
LoadState=loaded
SubState=running
UnitFileState=enabled

MainPID=0
NRestarts=0
Id=app-a-backend.service
LoadState=loaded
SubState=auto-restart
UnitFileState=disabled

MainPID=0
NRestarts=0
Id=app-a-web.service
LoadState=not-found
SubState=dead
UnitFileState=
`

func TestParseProcs(t *testing.T) {
	procs, err := parseProcs(systemctlShow)
	want := []proc{
		{Name: "app-a-api", PID: 7, Status: "running", Enabled: "enabled", Restarts: 3},
		{Name: "app-a-backend", Status: "auto-restart", Enabled: "disabled"},
		{Name: "app-a-web", Status: "not-found"},
	}
	if err != nil || !slices.Equal(procs, want) {
		t.Errorf("got %v %v", procs, err)
	}
	for _, bad := range []string{"oops", "", "Id=api.socket\nMainPID=1\nNRestarts=0\nSubState=running", "Id=a.service\nMainPID=x\nNRestarts=0\nSubState=running"} {
		if _, err := parseProcs(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// One failing query leaves "?" in its own place and hides nothing else.
func TestStatusWithFailedQueries(t *testing.T) {
	const a = "aaaaaaaaaaaa"
	type row struct{ mark, disk, running, status string }
	forShapes(t, func(t *testing.T, s shape) {
		all := func(r row) map[string]row {
			m := map[string]row{}
			for _, svc := range s.cfg.Services {
				m[svc.Bin] = r
			}
			return m
		}
		type failure struct {
			set  func(*fakeRemote)
			rows map[string]row
			err  string
		}
		cases := map[string]failure{
			"no systemd": {func(r *fakeRemote) { r.procsErr = errors.New("systemd down") }, all(row{"!", a, "?", "?"}), "systemd down"},
			"no disk":    {func(r *fakeRemote) { r.commitsErr = errors.New("disk down") }, all(row{"!", "?", a, "running"}), "disk down"},
		}
		for _, svc := range s.cfg.Services {
			rows := all(row{" ", a, a, "running"})
			rows[svc.Bin] = row{"!", a, "?", "running"}
			cases[svc.Unit+" gone"] = failure{func(r *fakeRemote) { r.gone = svc.Unit }, rows, svc.Unit + "：no such pid"}
		}
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				w := newWorld(t, s)
				c.set(w.r)
				wantErr(t, w.Status(), c.err)
				for bin, r := range c.rows {
					want := fmt.Sprintf("%s %-12s disk=%-12s running=%-12s %s\n", r.mark, bin, r.disk, r.running, r.status)
					if !strings.Contains(w.out.String(), want) {
						t.Errorf("status misses %q:\n%s", want, w.out)
					}
				}
				if !strings.Contains(w.out.String(), "origin/"+w.cfg.Branch+"=bbbbbbbbbbbb") {
					t.Errorf("status misses the pushed commit:\n%s", w.out)
				}
			})
		}
	})
}

func TestTwoMarkers(t *testing.T) {
	if _, err := commitOf(marker + shaA + marker + shaB); err == nil {
		t.Error("two markers accepted")
	}
}

func TestConfigChecks(t *testing.T) {
	for part, set := range map[string]func(*Config){
		"SSH":                       func(c *Config) { c.SSH = "-oProxyCommand=x" },
		"Base":                      func(c *Config) { c.Base = "srv/app" },
		"Branch":                    func(c *Config) { c.Branch = "a b" },
		"Name \"\"":                 func(c *Config) { c.Name = "" },
		"Name \"a/b\"":              func(c *Config) { c.Name = "a/b" },
		"重疊":                        func(c *Config) { c.ConfigDirs = append(c.ConfigDirs, "bin/") },
		"NginxDir":                  func(c *Config) { c.NginxDir = "nginx" },
		`NginxDir "ngnix/" 不在`:      func(c *Config) { c.NginxDir = "ngnix/" },
		"沒有用 nginx 就設 NoNginx":      func(c *Config) { c.ConfigDirs = []string{"systemd/"} },
		"只能設一個":                     func(c *Config) { c.NoNginx, c.NginxDir = true, "nginx/" },
		"ConfigDirs":                func(c *Config) { c.ConfigDirs = append(c.ConfigDirs, "docs") },
		"不是工具可以管理的路徑":               func(c *Config) { c.ConfigFiles = append(c.ConfigFiles, ".env") },
		"Binaries 有兩個":              func(c *Config) { c.Binaries = append(c.Binaries, "tools/web-server") },
		`"bin/logs" 不是工具`:           func(c *Config) { c.Binaries = append(c.Binaries, "cmd/logs") },
		`"bin/deploy-new" 不是工具`:     func(c *Config) { c.Binaries = append(c.Binaries, "cmd/deploy-new") },
		"Unit":                      func(c *Config) { c.Services = []Service{{Bin: "web-server", Unit: "a;b", Port: 1}} },
		"重複":                        func(c *Config) { c.Services = append(c.Services, c.Services[0]) },
		"Port":                      func(c *Config) { c.Services = []Service{{Bin: "web-server", Unit: "a"}} },
		"的 Path":                    func(c *Config) { c.Services = []Service{{Bin: "web-server", Unit: "a", Port: 1, Path: "/$(x)"}} },
		"不在 Binaries":               func(c *Config) { c.Services = append(c.Services, Service{Bin: "x", Unit: "x", Port: 1}) },
		"env 檔":                     func(c *Config) { c.EnvFiles = []EnvFile{{Path: "../x"}} },
		"會被部署蓋掉":                    func(c *Config) { c.EnvFiles = []EnvFile{{Path: "app.json"}} },
		"key":                       func(c *Config) { c.EnvFiles = []EnvFile{{Path: ".env", Keys: []string{"a b"}}} },
		"Migration":                 func(c *Config) { c.Migration = &Migration{Env: EnvFile{Path: ".env"}} },
		"工具要寫 bin/migrate-tmp":      func(c *Config) { c.Keep = func(p string) bool { return p == "bin/migrate-tmp" } },
		`"bin/deployed-files" 不是工具`: func(c *Config) { c.Retired = []string{"bin/deployed-files"} },
		"systemd/install.sh 要在":     func(c *Config) { c.ConfigDirs = []string{"nginx/"} },
		"NginxTest \"true\"":        func(c *Config) { c.NoNginx, c.NginxTest = true, "true" },
		"NginxReload \"true\"":      func(c *Config) { c.NoNginx, c.NginxReload = true, "true" },
		"Timers \"a.timer\"":        func(c *Config) { c.Timers = []string{"a.timer"} },
		"Timers \"a;b\"":            func(c *Config) { c.Timers = []string{"a;b"} },
		"Timers 有兩個 a":              func(c *Config) { c.Timers = []string{"a", "b", "a"} },
		`env 檔 ""`: func(c *Config) {
			c.Migration = &Migration{Env: EnvFile{Keys: []string{"db_dsn"}}, Files: c.Migration.Files, Script: "true"}
		},
		"Binaries 有兩個 web-server": func(c *Config) { c.BinaryNames = map[string]string{"cmd/auth-server": "web-server"} },
		`名稱 "a/b"`:                func(c *Config) { c.BinaryNames = map[string]string{"cmd/web-server": "a/b"} },
		`名稱 ""`:                   func(c *Config) { c.BinaryNames = map[string]string{"cmd/web-server": ""} },
		`名稱 "$(x)"`:               func(c *Config) { c.BinaryNames = map[string]string{"cmd/web-server": "$(x)"} },
		`名稱 "../x"`:               func(c *Config) { c.BinaryNames = map[string]string{"cmd/web-server": "../x"} },
		`名稱 ".env"`:               func(c *Config) { c.BinaryNames = map[string]string{"cmd/web-server": ".env"} },
		`"bin/deploy-prev" 不是工具`:  func(c *Config) { c.BinaryNames = map[string]string{"cmd/web-server": "deploy-prev"} },
		`"cmd/typo" 不在 Binaries`:  func(c *Config) { c.Migration, c.BinaryNames = nil, map[string]string{"cmd/typo": "x"} },
		"沒有 Services":             func(c *Config) { c.Services = nil },
		"沒有 Binaries":             func(c *Config) { c.Binaries = nil },
		`"/tmp" 不是工具可以`:           func(c *Config) { c.Retired = []string{"/tmp"} },
	} {
		c := sharedEnv().cfg
		set(&c)
		_, err := c.complete()
		wantErr(t, err, part)
	}
}

func TestDefaults(t *testing.T) {
	c, err := Config{Name: "app-a", SSH: "app-a", Binaries: []string{"cmd/web"}, Services: []Service{{Bin: "web", Port: 1}}}.complete()
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(c.Base, c.Branch, c.Doc, c.Test, c.ConfigDirs, c.NginxDir, c.Services)
	want := fmt.Sprint("/srv/app-a", "main", "docs/deploy.md", []string{"go", "test", "./..."}, []string{"nginx/", "systemd/"}, "nginx/", []Service{{"web", "app-a-web", 1, "/ping"}})
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// nginx files may be anywhere a deploy writes: a directory, a part of one, or single files.
func TestNginxDirIsDeployed(t *testing.T) {
	for _, set := range []func(*Config){
		func(c *Config) { c.ConfigDirs, c.NginxDir = []string{"infra/", "systemd/"}, "infra/nginx/" },
		func(c *Config) { c.ConfigDirs, c.NginxDir = []string{"infra/nginx/", "systemd/"}, "infra/" },
		func(c *Config) { c.ConfigDirs, c.ConfigFiles = []string{"systemd/"}, []string{"nginx/site.conf"} },
	} {
		c := sharedEnv().cfg
		set(&c)
		if _, err := c.complete(); err != nil {
			t.Error(err)
		}
	}
}

func TestRetiredBinary(t *testing.T) {
	w := newWorld(t, perService())
	w.put(t, "bin/old-job", "old")
	w.put(t, deployedList, listOf(append(w.release(shaA, w.configA), File{Path: "bin/old-job", Data: []byte("old")})))
	w.mustDeploy(t)
}

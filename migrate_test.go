package deploy

import (
	"maps"
	"path/filepath"
	"strings"
	"testing"
)

// fakeTool checks what it is given, says so, and exits with code.
func fakeTool(t *testing.T, code string) []string {
	t.Helper()
	dir := t.TempDir()
	put(t, dir, "tool", `#!/bin/sh
test "$*" = "apply" && test "$db_dsn" = "postgres://m:p@h/db?a=b" &&
test "$(cat migrations/1.sql)" = "sql" && test ! -e main.go && echo "applied" || exit 9
exit `+code, 0o755)
	return []string{filepath.Join(dir, "tool")}
}

func TestMigrate(t *testing.T) {
	for code, wantOK := range map[string]bool{"0": true, "1": false} {
		w := newWorld(t, perService())
		before := w.tree(t)
		w.put(t, w.cfg.migrateDir()+"/leftover", "from a killed run")
		err := w.Migrate(fakeTool(t, code))
		if (err == nil) != wantOK || !strings.Contains(w.out.String(), "applied") {
			t.Errorf("exit %s: err %v, output %q", code, err, w.out)
		}
		if !maps.Equal(before, w.tree(t)) {
			t.Errorf("exit %s: files left behind or changed", code)
		}
		if strings.Contains(w.out.String(), "m:p@h") {
			t.Error("printed the DSN")
		}
		if w.r.locked {
			t.Error("still locked")
		}
	}
}

// The migration is a binary of the project that reads the shared .env itself.
func TestMigrateWithBuiltBinary(t *testing.T) {
	w := newWorld(t, sharedEnv())
	before := w.tree(t)
	if err := w.Migrate(nil); err != nil || !strings.Contains(w.out.String(), "applied") {
		t.Errorf("%v\n%s", err, w.out)
	}
	if !maps.Equal(before, w.tree(t)) {
		t.Error("files left behind or changed")
	}
}

func TestMigrateRefusals(t *testing.T) {
	for part, set := range map[string]func(*world){
		"HEAD":                func(w *world) { w.l.head = shaC },
		"工作樹不乾淨":              func(w *world) { w.l.status = "?? x" },
		"另一次部署":               func(w *world) { w.r.locked = true },
		"缺少 .env.migrate":     func(w *world) { w.remove(t, ".env.migrate") },
		".env.migrate db_dsn": func(w *world) { w.put(t, ".env.migrate", "x=1\n") },
		"no such file":        func(*world) {},
		"有特殊字元": func(w *world) {
			m := *w.cfg.Migration
			m.Files = func(Source, []string) ([]File, error) { return []File{{Path: "../x"}}, nil }
			w.cfg.Migration = &m
		},
	} {
		w := newWorld(t, perService())
		set(w)
		before := w.tree(t)
		args := fakeTool(t, "0")
		if part == "no such file" {
			args = []string{"/nonexistent"}
		}
		wantErr(t, w.Migrate(args), part)
		if strings.Contains(w.out.String(), "applied") || !maps.Equal(before, w.tree(t)) {
			t.Errorf("%s: the tool ran or files changed", part)
		}
	}
}

func TestMigrateDryRun(t *testing.T) {
	w := newWorld(t, perService())
	w.dryRun, w.r.dryRun = true, true
	before := w.tree(t)
	if err := w.Migrate(fakeTool(t, "0")); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.out.String(), "applied") || !maps.Equal(before, w.tree(t)) {
		t.Error("dry run applied or changed something")
	}
}

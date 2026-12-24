# deploy-tool

A Go package for deploying Go services from your own machine to a server over SSH. It tests and builds one pushed commit, uploads the binaries and config files, restarts the systemd services and checks them. The server needs no git access and no Go toolchain.

A project keeps a small `cmd/deploy` with its settings and its own checks. Messages are in Traditional Chinese.

## Add it to a project

```sh
go get github.com/Genesic/deploy-tool@<version>
```

`cmd/deploy/main.go`:

```go
package main

import (
	"errors"

	deploy "github.com/Genesic/deploy-tool"
)

func main() {
	deploy.Main(deploy.Config{
		SSH:    "deploy@example.com",
		Base:   "/srv/app-a",
		Branch: "main",
		Doc:    "docs/deploy.md",

		Test:     []string{"go", "test", "./..."},
		StampVar: "example.com/app-a/pkg/buildinfo.stamp",
		Marker:   "APP_A_COMMIT:",

		BinDir:   "bin",
		Binaries: []string{"cmd/web", "cmd/worker", "cmd/report"},
		Services: []deploy.Service{
			{Bin: "web", Unit: "app-a-web", Port: 8101},
			{Bin: "worker", Unit: "app-a-worker", Port: 8102, Path: "/health"},
		},

		ConfigFiles:  []string{"app.json"},
		ConfigDirs:   []string{"nginx/", "systemd/"},
		EnvFiles:     []deploy.EnvFile{{Path: ".env", Keys: []string{"db_dsn", "jwt_secret"}}},
		InstallUnits: "systemd/install.sh",
		NginxDir:     "nginx/",
		Reminders: []deploy.Reminder{
			{Prefixes: []string{"nginx/"}, Text: "nginx changed: sudo nginx -t && sudo systemctl reload nginx"},
		},

		Check: func(s deploy.Server) error {
			out, err := s.Read("look for .env_local", "if test -e .env_local; then echo yes; fi")
			if err == nil && out != "" {
				err = errors.New(".env_local must not be on the server")
			}
			return err
		},
		Migration: &deploy.Migration{
			Env:    deploy.EnvFile{Path: ".env", Keys: []string{"db_dsn"}},
			Files:  func(src deploy.Source, _ []string) ([]deploy.File, error) { return src.Build("cmd/db-migrate") },
			Script: `./$dir/db-migrate`,
		},
	})
}
```

The package that `StampVar` names. Every binary must use it, or the build is refused:

```go
package buildinfo

// Set by cmd/deploy to "APP_A_COMMIT:<commit>". The prefix must not be
// written anywhere else in the program: it is how a deploy finds the commit
// of a file or a running process.
var stamp string

func Version() string { return stamp }
```

## Commands

```sh
go run ./cmd/deploy deploy             # the pushed branch → the server
go run ./cmd/deploy --dry-run deploy   # same checks and build; prints the changes instead of making them
go run ./cmd/deploy status             # the commit of every service, running and on disk
go run ./cmd/deploy migrate            # Config.Migration; deploy never runs it
```

In a Makefile that exports `GOOS` or `GOARCH`, add `unexport GOOS GOARCH`: `go run` must build for your machine.

## What a deploy does

1. HEAD must be `origin/<Branch>` and the working tree clean. The commit is exported to a temporary directory; `Test` and the build (linux/amd64, without cgo) run there. The export has no `.git`. If a test fails, the server is not contacted.
2. It locks `Base` on the server with `flock`, then only reads: the settings are there, every unit is `enabled`, `Check` passes, nobody changed a config file by hand, `nginx -t` passes. If not, it stops and the server is unchanged. One exception: when `nginx -t` fails and this commit changes `NginxDir`, it goes on, since that may be the repair.
3. It uploads to `<BinDir>/deploy-new`, then replaces the files that differ, each with one rename, and deletes the ones that are gone from the repository.
4. `nginx -t` again, `InstallUnits`, and a restart of all services.
5. Every service must answer 200, not restart for 30 seconds, and run this commit.

**When a check after the restart fails**, the new version stays. The command says why, lists the running and the on-disk commit of every service, and exits non-zero. Fix or `git revert`, push, and deploy again. After a lost connection, run it again: it finishes the job, with the same commit or another one.

## Files on the server

Only these are ever written or deleted: the `Binaries` in `BinDir`, `ConfigFiles`, everything under `ConfigDirs`, and `Retired`. Never these, wherever they are: `.env*` (except `.env.example`), `logs`, and what `Keep` reports. Any other file is left alone, too. The tool's own directories `<BinDir>/deploy-new` and `<BinDir>/migrate-tmp` are emptied on every run: keep nothing there.

`<BinDir>/deployed-files` lists what deploys have put there: one line for each file, the path and the sha256 of its content. Only a deploy writes it.

### Config files changed by hand

A config file on the server is fine when its content is what a deploy put there, or already what this commit has. Any other content stops the deploy, and it lists the files:

- **To keep the content**, copy it into the repository, commit, push, deploy.
- **To drop it**, put the old content back, or delete the file on the server.
- **No sum in the list** (written by an older tool, or a file no deploy has put there): nobody can tell whether it was changed. Compare it with the repository, then do one of the above, or add the sum to its line.
- **In the way of a file**: move it away.
- **A symbolic link** in place of any file of the commit or of `deployed-files`, or of a directory above it: put the real file or directory there. This includes `BinDir` and the binaries. `Base` itself, and what is above it, may be a link. A deploy could otherwise change a file that is not its own.

The binaries of the commit are always replaced. Any file in `Retired`, a former binary too, is deleted only when nobody changed it. A lost executable bit is repaired.

## Settings

| Field | |
|---|---|
| `SSH`, `Base`, `Branch` | where to connect, the absolute path there, the branch to deploy |
| `Doc` | your own deploy document, named in error messages |
| `Test` | command and arguments; must pass before anything is built |
| `StampVar`, `Marker` | the variable that gets the commit, and the text before it |
| `BinDir`, `Binaries` | directory of the binaries; the main packages. A binary is named after its directory |
| `Services` | `Bin`, `Unit` (without `.service`), `Port`, `Path` (default `/ping`). Binaries that are not a service are replaced, not restarted |
| `ConfigFiles`, `ConfigDirs` | what the server reads from the repository. Directories end with `/` |
| `Retired` | files deployed once that are in neither of these any more, and former binaries (`bin/old`): lets a deploy delete them |
| `Keep` | reports files that belong to the server, also when another setting names them |
| `EnvFiles` | settings that only the server has, and the keys that must have a value |
| `DeployedList` | default `<BinDir>/deployed-files` |
| `InstallUnits` | script that installs the units, see below |
| `NginxDir` | leave empty for a project without nginx |
| `Reminders` | what to tell the person when certain files change. A deploy never reloads nginx |
| `Check` | your own check. It must only read: it runs in a dry run, too |
| `Migration` | `Env`, `Args`, `Files`, `Script`, see below |

**Env files**: a key counts when a line starts with `KEY=` or `export KEY=` and the value is not empty (`""` and `''` are, also with a comment after a space). The last such line counts. The text is read as it is: nothing is expanded. Error messages name keys, never values.

**Migration**: `Files` returns what the script needs: files of the commit, a tool given as an argument, or a binary from `src.Build`. They are sent to a temporary directory on the server, `$dir`, which is deleted afterwards. `Script` runs in `Base`. Its output is printed, so it must not print a password. `migrate` checks the commit and takes the lock like a deploy, but does not run `Test`.

Scripts in `Check` and `Migration` are sent as they are. Other settings are checked before anything runs.

## What the server needs

- Linux on amd64 with systemd, `bash`, `flock`, `curl`, GNU coreutils, `grep`, `sed`, `tar`, `find`.
- SSH with a key that needs no prompt.
- `sudo` without a password for `nginx -t`, `bash <InstallUnits>` and `systemctl restart`.
- The user of `SSH` can write to `Base` and run as the user of the services: reading `/proc/<pid>/exe` needs that.

**`InstallUnits`** runs as root on every deploy, after the files are replaced. It copies units to `/etc/systemd/system` and runs `systemctl daemon-reload` if one changed. It must not start or restart a service, and should do nothing when nothing changed.

**Services** should restart by themselves (`Restart=`) and answer their health path once they are ready.

## First deploy

1. On the server: create the env files. Install the units and `systemctl enable` each service. The tool never enables or disables a unit, and refuses to deploy while one is not enabled.
2. Create `<BinDir>/deployed-files`:
   - Nothing there yet: an empty file.
   - Files from another tool or a checkout: compare the config files with the repository first. When they are as they should be, write one line for each, in `Base`:

     ```sh
     for p in app.json $(find nginx systemd -type f); do
       echo "$p $(sha256sum <"$p" | cut -d' ' -f1)"
     done >bin/deployed-files
     ```

     Leave out files that are not in the repository: a listed file that the commit does not have gets deleted.
3. Run `status`, then `--dry-run deploy`, then `deploy`.

**A new service** needs its unit installed and enabled by a person before the deploy that brings it.

**Going back to a tool that knows a list without sums**: `cut -d' ' -f1 bin/deployed-files >bin/list.tmp && mv bin/list.tmp bin/deployed-files`

## Work on this package

```sh
go test ./... && go vet ./... && gofmt -l .
```

The tests use a temporary directory and a local shell as the server.

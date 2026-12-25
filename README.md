# deploy-tool

A Go package for deploying Go services from your own machine to a server over SSH. It tests and builds one pushed commit, uploads the binaries and config files, restarts the systemd services and checks them. The server needs no git access and no Go toolchain.

A project keeps a small `cmd/deploy` with its settings and its own checks. What can be the same in every project is fixed or has a default. Messages are in Traditional Chinese.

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
		Name:     "app-a",
		SSH:      "deploy@example.com",
		Binaries: []string{"cmd/web", "cmd/worker", "cmd/report"},
		Services: []deploy.Service{
			{Bin: "web", Port: 8101},
			{Bin: "worker", Port: 8102},
		},

		ConfigFiles: []string{"app.json"},
		EnvFiles:    []deploy.EnvFile{{Path: ".env", Keys: []string{"db_dsn", "jwt_secret"}}},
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

Every binary must use the `buildinfo` package, or the build is refused. It is how a deploy finds the commit of a file or a running process:

```go
import "github.com/Genesic/deploy-tool/buildinfo"

log.Printf("commit %s", buildinfo.Commit())
```

The files a project needs:

```
cmd/deploy/main.go           the settings above
cmd/web/main.go              one directory for each of Binaries
systemd/install.sh           required
systemd/app-a-web.service    one for each service: <Name>-<Bin>, or its Unit
nginx/                       or set NoNginx
docs/deploy.md               your own deploy document
```

`systemd/install.sh`, the same for every project. It installs every `.service` and `.timer` file beside it:

```sh
#!/bin/bash
# Runs as root on every deploy. It must not start or restart a service.
set -euo pipefail
cd "$(dirname "$0")"
shopt -s nullglob

changed=
for unit in *.service *.timer; do
  if ! cmp -s "$unit" "/etc/systemd/system/$unit"; then
    install -m 0644 "$unit" "/etc/systemd/system/$unit"
    changed=1
  fi
done
if [ -n "$changed" ]; then
  systemctl daemon-reload
fi
```

It never removes a unit. When one is gone from the repository, a person runs `sudo systemctl disable --now <unit>` on the server, deletes the file in `/etc/systemd/system` and runs `sudo systemctl daemon-reload`.

`systemd/app-a-web.service`:

```ini
[Unit]
Description=app-a web
After=network.target
# Never give up, for example while the database is still starting.
StartLimitIntervalSec=0

[Service]
# The user of SSH, or a deploy cannot see which commit runs.
User=deploy
WorkingDirectory=/srv/app-a
ExecStart=/srv/app-a/bin/web
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
```

The program must answer 200 on `http://127.0.0.1:<Port><Path>`, here `http://127.0.0.1:8101/ping`.

## The same in every project

These cannot be set:

| | |
|---|---|
| `bin/` | the binaries on the server |
| `bin/deployed-files` | the list of what deploys have put there |
| `systemd/install.sh` | script of the repository that installs the units, see below. A commit without it is not deployed |
| `DEPLOY_COMMIT:<commit>` | the stamp in every binary, set in this module's `buildinfo` package |

## Commands

```sh
go run ./cmd/deploy deploy             # the pushed branch → the server
go run ./cmd/deploy --dry-run deploy   # same checks and build; prints the changes instead of making them
go run ./cmd/deploy status             # the commit of every service, running and on disk
go run ./cmd/deploy migrate            # Config.Migration; deploy never runs it
```

`go run` must build for your machine. In a Makefile that exports `GOOS` or `GOARCH`, take them away for this command: `env -u GOOS -u GOARCH go run ./cmd/deploy deploy`.

## What a deploy does

1. HEAD must be `origin/<Branch>` and the working tree clean. The commit is exported to a temporary directory; `Test` and the build (linux/amd64, without cgo) run there. The export has no `.git`. If a test fails, the server is not contacted.
2. It locks `Base` on the server with `flock`, then only reads: the settings are there, every unit is `enabled`, `Check` passes, nobody changed a config file by hand, `nginx -t` passes. If not, it stops and the server is unchanged. One exception: when `nginx -t` fails and this commit changes `NginxDir`, it goes on, since that may be the repair.
3. It uploads to `bin/deploy-new`, keeps the files it is about to change in `bin/deploy-prev`, then replaces the files that differ, each with one rename, and deletes the ones that are gone from the repository.
4. `nginx -t` again, `systemd/install.sh`, and a restart of all services.
5. Every service must answer 200, not restart for 30 seconds, and run this commit.

**When a check after the files were replaced fails**, the last good version comes back: `nginx -t`, the install script, the restart and the checks of step 5 all count. The deploy puts the old files and the old list back, runs the old `systemd/install.sh`, restarts the services and checks them like in step 5. It says why it failed, shows the commit of every service before and after, and exits non-zero. Fix or `git revert`, push, and deploy again.

- **The database does not go back.** A migration must also work with the version before it.
- **What the deploy did not put there does not go back**, like env files. If nginx was reloaded by hand meanwhile, reload it again.
- **The new version stays** when there is nothing complete to go back to: on the first deploy, when no service had its binary in `bin/`, when there was no `systemd/install.sh`, or when the deploy changed no file.
- **Nothing is replaced** when someone edited one of the files in between. The command names it, and the new version stays.
- **If the old version fails, too**, its files stay in place and the command shows both reasons.

**After a lost connection**, run it again: it finishes the job, with the same commit or another one. If that one fails its checks, the version from before the interrupted deploy comes back.

## Files on the server

Only these are ever written or deleted: the `Binaries` in `bin/`, `ConfigFiles`, everything under `ConfigDirs`, and `Retired`. Never these, wherever they are: `.env*` (except `.env.example`), `logs`, and what `Keep` reports. Any other file is left alone, too. The tool's own directories `bin/deploy-new`, `bin/deploy-prev` and `bin/migrate-tmp` are emptied: keep nothing there. `bin/deploy-prev` is there only while a deploy is not finished. Do not delete it: it is the way back.

`bin/deployed-files` lists what deploys have put there: one line for each file, the path and the sha256 of its content. Only a deploy writes it.

### Config files changed by hand

A config file on the server is fine when its content is what a deploy put there, or already what this commit has. Any other content stops the deploy, and it lists the files:

- **To keep the content**, copy it into the repository, commit, push, deploy.
- **To drop it**, put the old content back, or delete the file on the server.
- **No sum in the list** (written by an older tool, or a file no deploy has put there): nobody can tell whether it was changed. Compare it with the repository, then do one of the above, or add the sum to its line.
- **In the way of a file**: move it away.
- **A symbolic link** in place of any file of the commit or of `deployed-files`, or of a directory above it: put the real file or directory there. This includes `bin` and the binaries. `Base` itself, and what is above it, may be a link. A deploy could otherwise change a file that is not its own.

The binaries of the commit are always replaced. Any file in `Retired`, a former binary too, is deleted only when nobody changed it. A lost executable bit is repaired.

## Settings

| Field | |
|---|---|
| `Name` | the project, like `app-a`. Required, like `SSH`, `Binaries` and `Services` |
| `SSH` | where to connect |
| `Base` | the absolute path there; default `/srv/<Name>` |
| `Branch` | the branch to deploy; default `main` |
| `Doc` | your own deploy document, named in error messages; default `docs/deploy.md` |
| `Test` | command and arguments; must pass before anything is built; default `go test ./...` |
| `Binaries` | the main packages. A binary is named after its directory |
| `Services` | `Bin`, `Unit` (without `.service`, default `<Name>-<Bin>`), `Port`, `Path` (default `/ping`). Binaries that are not a service are replaced, not restarted |
| `ConfigFiles`, `ConfigDirs` | what the server reads from the repository. Directories end with `/`; default `nginx/` and `systemd/`. Your own list replaces the default |
| `Retired` | files deployed once that are in neither of these any more, and former binaries (`bin/old`): lets a deploy delete them |
| `Keep` | reports files that belong to the server, also when another setting names them |
| `EnvFiles` | settings that only the server has, and the keys that must have a value |
| `NginxDir` | the nginx files; default `nginx/`. Must be in `ConfigFiles` or `ConfigDirs` |
| `NoNginx` | true for a project without nginx |
| `Reminders` | what to tell the person when certain files change. A deploy never reloads nginx |
| `Check` | your own check. It must only read: it runs in a dry run, too |
| `Migration` | `Env`, `Args`, `Files`, `Script`, see below |

**Env files**: a key counts when a line starts with `KEY=` or `export KEY=` and the value is not empty (`""` and `''` are, also with a comment after a space). The last such line counts. The text is read as it is: nothing is expanded. Error messages name keys, never values.

**Migration**: `Files` returns what the script needs: files of the commit, a tool given as an argument, or a binary from `src.Build`. They are sent to a temporary directory on the server, `$dir`, which is deleted afterwards. `Script` runs in `Base`. Its output is printed, so it must not print a password. `migrate` checks the commit and takes the lock like a deploy, but does not run `Test`.

Scripts in `Check` and `Migration` are sent as they are. Other settings are checked before anything runs.

## What the server needs

- Linux on amd64 with systemd, `bash`, `flock`, `curl`, GNU coreutils, `grep`, `sed`, `tar`, `find`.
- SSH with a key that needs no prompt.
- `sudo` without a password for `nginx -t`, `bash systemd/install.sh` and `systemctl restart`.
- The user of `SSH` can write to `Base` and run as the user of the services: reading `/proc/<pid>/exe` needs that.

**`systemd/install.sh`** runs as root on every deploy, after the files are replaced. It copies units to `/etc/systemd/system` and runs `systemctl daemon-reload` if one changed. It must not start or restart a service, and should do nothing when nothing changed.

**Services** should restart by themselves (`Restart=`) and answer their health path once they are ready.

## First deploy

1. On the server: create `Base`, owned by the user of `SSH`, and the env files in it. Copy each unit to `/etc/systemd/system`, then `sudo systemctl daemon-reload` and `sudo systemctl enable app-a-web`: without `--now`, since the binary is not there yet. The tool never enables or disables a unit, and refuses to deploy while one is not enabled.
2. Create `bin/deployed-files`:
   - Nothing there yet: an empty file.
   - Files from another tool or a checkout: compare the config files with the repository first. When they are as they should be, write one line for each, in `Base`. Put your own `ConfigFiles` and `ConfigDirs` in place of `app.json`, `nginx` and `systemd`:

     ```sh
     for p in app.json $(find nginx systemd -type f); do
       echo "$p $(sha256sum <"$p" | cut -d' ' -f1)"
     done >bin/deployed-files
     ```

     Leave out files that are not in the repository: a listed file that the commit does not have gets deleted.
3. Run `status`, then `--dry-run deploy`, then `deploy`.

**Services that already run under something else**, like pm2, hold the ports until they are stopped. Do steps 1 to 3 up to the dry run while they run. Then stop them, make sure they do not come back at boot, and run `deploy` right away: the services are down until it is done, tests and build included. Remove the old deploy command in the same commit, or make it call this one: it does not know the lock, and two deploys at once can overwrite each other.

**A new service** needs its unit installed and enabled by a person before the deploy that brings it.

**Going back to a tool that knows a list without sums**: `cut -d' ' -f1 bin/deployed-files >bin/list.tmp && mv bin/list.tmp bin/deployed-files`

## Moving from settings that are gone

`StampVar`, `Marker`, `BinDir`, `DeployedList` and `InstallUnits` no longer exist. For a project that set them:

- Use this module's `buildinfo` package in every binary, `Migration` tools too, and remove your own. Until the next deploy, `status` shows `unknown` for the running version.
- If the install script was elsewhere, move it to `systemd/install.sh`.
- If the list was elsewhere, copy it to `bin/deployed-files` on the server before the deploy.
- If the binaries were elsewhere, put the old paths in `Retired`, and `bin/` in the `ExecStart` of the units. The old files are deleted by the deploy.
- If you set no `ConfigDirs`, everything under `nginx/` and `systemd/` is deployed now, not only your `ConfigFiles`. To keep the old behavior, set `ConfigDirs: []string{}`.
- Without nginx, set `NoNginx`: an empty `NginxDir` now means `nginx/`.

## Work on this package

```sh
go test ./... && go vet ./... && gofmt -l .
```

The tests use a temporary directory and a local shell as the server.

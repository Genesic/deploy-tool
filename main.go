package deploy

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"
)

// Main runs the command line of a project's cmd/deploy and exits:
//
//	[--dry-run] deploy    test, build, upload, restart, check
//	status                the commit of every service, running and on disk
//	[--dry-run] migrate   Config.Migration
func Main(cfg Config) {
	os.Exit(run(cfg, os.Args[1:], os.Stdout, os.Stderr))
}

func run(cfg Config, args []string, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		_, _ = fmt.Fprintln(stderr, "❌", err)
		return 1
	}
	c, err := cfg.complete()
	if err != nil {
		return fail(err)
	}

	flags := flag.NewFlagSet("deploy", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dryRun := flags.Bool("dry-run", false, "print every change on the server instead of making it")
	flags.Usage = func() {
		usage := "usage: deploy [--dry-run] deploy | status"
		if c.Migration != nil {
			usage += " | migrate"
			for _, a := range c.Migration.Args {
				usage += " <" + a + ">"
			}
		}
		_, _ = fmt.Fprintln(stderr, usage)
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}

	d := newDeployer(c, *dryRun, stdout)
	switch cmd, rest := flags.Arg(0), flags.Args(); {
	case cmd == "deploy" && len(rest) == 1:
		err = d.Deploy()
	case cmd == "status" && len(rest) == 1:
		err = d.Status()
	case cmd == "migrate" && c.Migration != nil && len(rest) == 1+len(c.Migration.Args):
		err = d.Migrate(rest[1:])
	default:
		flags.Usage()
		return 2
	}
	if err != nil {
		return fail(err)
	}
	return 0
}

func newDeployer(c *Config, dryRun bool, out io.Writer) *deployer {
	return &deployer{
		cfg:    c,
		local:  git{cfg: c, out: out},
		remote: &host{cfg: c, command: sshCommand(c.SSH), dryRun: dryRun, out: out},
		out:    out,
		dryRun: dryRun,
		sleep:  time.Sleep,
	}
}

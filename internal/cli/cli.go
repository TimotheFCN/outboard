// Package cli is outboard's command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"outboard/internal/client"
	"outboard/internal/mac"
	"outboard/internal/proto"
	"outboard/internal/setup"
)

const usage = `outboard: use the Mac from anywhere, without getting in each other's way.

  outboard run [flags] -- CMD ARGS...   run a command on the Mac, in a copy of this worktree
  outboard run [flags] 'SCRIPT'         the same for a bash script
      -d            don't wait: print the job's id
      -i            pass stdin on
      -e NAME[=V]   set an environment variable, or pass this one on (repeatable)
      --screen      hold the screen: for tests that need the mouse, the keyboard or the front window
      --no-sync     don't copy the worktree first
  outboard logs [JOB] [--tail N]        follow a job to its end, or show its last lines
  outboard cancel [JOB]                 stop a job
  outboard pull PATH... [-o DIR]        bring files the Mac made back, to the same place in this worktree
  outboard forward PORT[:MACPORT]...    make a port of this machine localhost on the Mac
  outboard safari URL [flags]           open a page in the Mac's Safari and take a screenshot
      -o FILE  --size 1280x850 (of the page)  --wait SELECTOR (up to 15 s)  --js 'return document.title'
  outboard status [--json]              is the Mac well, and what is running on it
  outboard setup [USER@MAC] [--check]   prepare, repair or update the Mac
      --password-file FILE   the Mac user's password, which a new Mac needs once

JOB is the id that run printed; without it, the job that runs from this worktree, or the last one.
run and logs exit with the command's own exit code, and 255 when outboard itself failed.
On the Mac itself, run needs no copy: it runs the command where you are.
`

// Main runs outboard and returns the process's exit code.
func Main(args []string) int {
	if mac.IsGuarded(args[0]) {
		return mac.Guard(args)
	}
	args = args[1:]
	if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
		args = args[1:]
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(usage)
		return 0
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Println(proto.Version)
		return 0
	}
	if args[0] == "mac" { // the Mac's end; see package proto
		return macMain(args[1:])
	}
	ctx, stop := client.Interruptible()
	defer stop()
	code, err := command(ctx, args[0], args[1:])
	if err != nil && ctx.Err() != nil {
		fmt.Fprintln(os.Stderr, "outboard: interrupted; `outboard status` shows what runs on the Mac")
		return 130
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "outboard:", proto.AsError(err))
		return 255
	}
	return code
}

func macMain(args []string) int {
	switch {
	case len(args) == 2 && args[0] == "exec":
		return mac.ExecJob(args[1])
	case len(args) == 1 && args[0] == "safari":
		return mac.SafariMain()
	case len(args) == 1 && args[0] == "service":
		r, err := mac.Open()
		if err == nil {
			err = r.Service()
		}
		fmt.Fprintln(os.Stderr, "outboard:", err)
		return 1
	case len(args) == 1:
		return mac.Serve(args[0], os.Stdin, os.Stdout)
	}
	return 255
}

func command(ctx context.Context, name string, args []string) (int, error) {
	bad := func(format string, a ...any) (int, error) {
		return 0, &proto.Error{Code: proto.Usage, Message: fmt.Sprintf(format, a...), Hint: "`outboard help` shows how"}
	}
	if name == "setup" {
		return 0, setup.Client(ctx, args)
	}
	f, err := parse(args, flagsOf[name])
	if err != nil {
		return bad("%s: %v", name, err)
	}
	if _, known := flagsOf[name]; !known {
		return bad("unknown command %q", name)
	}
	cfg, err := client.LoadConfig()
	if err != nil {
		return 0, err
	}
	c, err := client.New(cfg)
	if err != nil {
		return 0, err
	}
	job := func() string {
		if len(f.rest) > 0 {
			return f.rest[0]
		}
		return ""
	}
	switch name {
	case "run":
		if len(f.rest) == 0 {
			return bad("run: no command")
		}
		o := client.RunOptions{Argv: f.rest, Env: map[string]string{}, Screen: f.on["--screen"], Detach: f.on["-d"], NoSync: f.on["--no-sync"]}
		for _, e := range f.all["-e"] {
			k, v, ok := strings.Cut(e, "=")
			if !ok {
				if v, ok = os.LookupEnv(k); !ok {
					return bad("run: -e %s: not set here", k)
				}
			}
			o.Env[k] = v
		}
		if f.on["-i"] {
			if o.Stdin, err = io.ReadAll(os.Stdin); err != nil {
				return 0, err
			}
		}
		return c.Run(ctx, o)
	case "logs":
		tail := 0
		if v := f.last("--tail"); v != "" {
			if tail, err = strconv.Atoi(v); err != nil || tail < 1 {
				return bad("logs: --tail needs a number")
			}
		}
		return c.Logs(ctx, job(), tail)
	case "cancel":
		return 0, c.Cancel(ctx, job())
	case "pull":
		if len(f.rest) == 0 {
			return bad("pull: no path")
		}
		return 0, c.Pull(ctx, f.rest, f.last("-o"))
	case "forward":
		var fs []client.Forward
		for _, a := range f.rest {
			here, there, two := strings.Cut(a, ":")
			if !two {
				there = here
			}
			h, err1 := strconv.Atoi(here)
			m, err2 := strconv.Atoi(there)
			if err1 != nil || err2 != nil {
				return bad("forward: not a port: %s", a)
			}
			fs = append(fs, client.Forward{Mac: m, Here: h})
		}
		if len(fs) == 0 {
			return bad("forward: no port")
		}
		return 0, c.Forward(ctx, fs)
	case "safari":
		if len(f.rest) != 1 {
			return bad("safari: one URL")
		}
		q := mac.SafariRequest{URL: f.rest[0], Width: 1280, Height: 850, Wait: f.last("--wait"), JS: f.last("--js")}
		if s := f.last("--size"); s != "" {
			if n, _ := fmt.Sscanf(s, "%dx%d", &q.Width, &q.Height); n != 2 {
				return bad("safari: --size looks like 1280x850")
			}
		}
		out := f.last("-o")
		if out == "" {
			out = filepath.Join(os.TempDir(), fmt.Sprintf("safari-%d.png", time.Now().UnixMilli()))
		}
		p, err := c.Safari(ctx, q, out)
		if err != nil {
			return 0, err
		}
		b, _ := json.Marshal(struct {
			*mac.SafariPage
			Screenshot string `json:"screenshot"`
		}{p, out})
		fmt.Println(string(b))
		if p.Error != "" {
			return 1, nil
		}
		return 0, nil
	case "status":
		s, err := c.Status(ctx)
		if err != nil {
			return 0, err
		}
		if f.on["--json"] {
			b, _ := json.MarshalIndent(s, "", "  ")
			fmt.Println(string(b))
		} else {
			fmt.Println(s)
		}
		return 0, nil
	}
	return bad("unknown command %q", name)
}

// ---- flags ----

// Each command's flags; a trailing "=" means it takes a value. They may come
// before or after the arguments, but for run everything from the command on
// belongs to the command.
var flagsOf = map[string][]string{
	"run":     {"-d", "-i", "-e=", "--screen", "--no-sync"},
	"logs":    {"--tail="},
	"cancel":  {},
	"pull":    {"-o="},
	"forward": {},
	"safari":  {"-o=", "--size=", "--wait=", "--js="},
	"status":  {"--json"},
}

type flags struct {
	on   map[string]bool
	all  map[string][]string
	rest []string
}

func (f *flags) last(name string) string {
	if v := f.all[name]; len(v) > 0 {
		return v[len(v)-1]
	}
	return ""
}

func parse(args, known []string) (*flags, error) {
	f := &flags{on: map[string]bool{}, all: map[string][]string{}}
	takes := map[string]bool{}
	for _, k := range known {
		name, value := strings.CutSuffix(k, "=")
		takes[name] = value
	}
	own := len(known) > 0 && known[0] == "-d" // run
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			f.rest = append(f.rest, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			if own {
				f.rest = args[i:]
				break
			}
			f.rest = append(f.rest, a)
			continue
		}
		name, value, given := strings.Cut(a, "=")
		if !strings.HasPrefix(a, "--") && !given && len(a) > 2 { // -eNAME=V would be ambiguous: not supported
			name = a
		}
		needs, ok := takes[name]
		switch {
		case !ok:
			return nil, fmt.Errorf("unknown flag %s", name)
		case !needs && given:
			return nil, fmt.Errorf("%s takes no value", name)
		case !needs:
			f.on[name] = true
		case given:
			f.all[name] = append(f.all[name], value)
		case i+1 < len(args):
			i++
			f.all[name] = append(f.all[name], args[i])
		default:
			return nil, errors.New(name + " needs a value")
		}
	}
	return f, nil
}

package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/renjiegod/godbot/internal/cluster"
)

const clusterUsage = `Usage: godbot cluster join [--home DIR] [--name NAME] [--offer-file FILE]
       godbot cluster run [--home DIR] [--profiles FILE]
       godbot cluster status|leave [--home DIR]

Generate a worker invitation in the coordinator workbench. Join reads the
invitation from standard input or --offer-file. Enable this worker and its
capabilities in the workbench, then run it to receive jobs.
A profiles file maps capability names to local commands, for example
{"repo.test":{"argv":["/usr/local/go/bin/go","test","./..."],"workdir":"/work/repo","timeoutSeconds":600}}.
The built-in system.info capability needs no profile. To delegate text to a
local Bot, configure {"code.review":{"botId":"LOCAL_BOT_ID"}} and launch
godbot serve --writable --cluster-worker-profiles FILE on the enrolled worker.`

func clusterMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(stdout, clusterUsage)
		return 0
	}
	cmd := args[0]
	flags := flag.NewFlagSet("godbot cluster "+cmd, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, clusterUsage) }
	var home, name, offerPath, profilePath string
	flags.StringVar(&home, "home", os.Getenv("GODBOT_HOME"), "Godbot workspace directory")
	switch cmd {
	case "join":
		flags.StringVar(&name, "name", "", "Worker display name")
		flags.StringVar(&offerPath, "offer-file", "", "Read invitation from this file")
	case "run":
		flags.StringVar(&profilePath, "profiles", "", "JSON file containing approved local command profiles")
	case "status", "leave":
	default:
		flags.Usage()
		return 2
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		home = filepath.Join(user, ".godbot")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var err error
	if cmd != "status" {
		dir := filepath.Join(home, "cluster", "worker")
		if err = os.MkdirAll(dir, 0700); err == nil {
			lock, lockErr := lockFile(dir, "worker.lock", errors.New("stop the running worker before changing its enrollment"))
			err = lockErr
			if lock != nil {
				defer lock.Close()
			}
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	switch cmd {
	case "join":
		if offerPath != "" {
			file, openErr := os.Open(offerPath)
			if openErr != nil {
				fmt.Fprintln(stderr, openErr)
				return 1
			}
			defer file.Close()
			stdin = file
		}
		// A pasted invitation ends at the first newline. Bound the reader
		// before allocating so malformed input cannot consume unbounded memory.
		raw, readErr := bufio.NewReader(io.LimitReader(stdin, 8194)).ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			err = readErr
		}
		if len(raw) > 8192 {
			err = errors.New("cluster invitation is too long")
		}
		if err == nil {
			var id string
			id, err = cluster.Join(ctx, home, name, raw)
			if err == nil {
				fmt.Fprintln(stdout, id)
			}
		}
	case "run":
		var profiles cluster.Profiles
		profiles, err = cluster.ReadProfiles(profilePath)
		if err == nil {
			err = cluster.Run(ctx, home, profiles, func(s string) { fmt.Fprintln(stderr, s) })
		}
	case "status":
		var status map[string]any
		status, err = cluster.Status(home)
		if err == nil {
			err = json.NewEncoder(stdout).Encode(status)
		}
	case "leave":
		err = cluster.Leave(home)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func startClusterWorker(ctx context.Context, cfg *serveConfig, runBot cluster.RunBot, log func(string)) (func(), error) {
	if cfg.clusterProfiles == "" {
		return func() {}, nil
	}
	profiles, err := cluster.ReadProfiles(cfg.clusterProfiles)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(cfg.home, "cluster", "worker")
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("join a coordinator with godbot cluster join before enabling hosted execution")
	}
	lock, err := lockFile(dir, "worker.lock", errors.New("a cluster worker is already running for this workspace"))
	if err != nil {
		return nil, err
	}
	state, err := cluster.Status(cfg.home)
	if err == nil && state["enrolled"] != true {
		err = errors.New("join a coordinator with godbot cluster join before enabling hosted execution")
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	worker, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer lock.Close()
		if err := cluster.RunHosted(worker, cfg.home, profiles, runBot, log); err != nil && log != nil {
			log(err.Error())
		}
	}()
	return func() { cancel(); <-done }, nil
}

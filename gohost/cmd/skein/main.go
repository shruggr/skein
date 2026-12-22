// Command skein: the skein host as one program.
//
//	skein run [-home DIR] [-listen ADDR] [-network N] [-headers URL] [flags]
//	                                                                  serve (-headers follows a chaintracks service)
//	skein update -new IMAGE [-old IMAGE] -out DIR                      the requests that update an instance to an image
//	skein version                                                     what this binary is
//
// The run flags are gohost/hostflags (shared with every product binary). SKEIN_HOME names the home
// (store/, master.key); -home overrides it; the default is ~/.skein. A new home's first start names
// its network (-network: its chain's block 0; none is refused). Instances are made, stopped, started
// and removed by signed requests to the host instance (design section 8: POST /@host/host/create
// {handle, image}, …, with a wallet: `1sat authfetch`), which a new home's first start boots; its
// first claimant is its root.
//
// update (gohost/update) writes the bodies of the requests that update a running instance to the image
// folder IMAGE, and prints the command that sends each one: root's wallet signs them. It opens no home
// and no key and contacts nothing. -old, the image the instance runs now, adds the removals of what
// that image had and the new one does not.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/shruggr/skein/gohost/engine/wazero"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/hostflags"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/update"
)

// stopGrace: how long a stop lets requests in flight finish before their connections are closed.
const stopGrace = 10 * time.Second

const usage = `usage:
  skein run [-home DIR] [flags]           serve this home (skein run -h for the flags)
  skein update -new IMAGE [-old IMAGE] -out DIR
                                          write the requests that update an instance to an image
  skein version                           print what this binary is
`

func main() { os.Exit(cli(os.Args[1:], os.Stdout, os.Stderr)) }

func cli(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "run":
		return run(args[1:], stderr)
	case "update":
		return updateTo(args[1:], stdout, stderr)
	case "version":
		return version(stdout)
	case "-h", "-help", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	}
	fmt.Fprintf(stderr, "skein: unknown command %q\n%s", args[0], usage)
	return 2
}

// defaultHome: SKEIN_HOME, else ~/.skein.
func defaultHome() string { return hostflags.DefaultHome(".skein") }

func run(args []string, stderr io.Writer) int {
	fl := flag.NewFlagSet("run", flag.ContinueOnError)
	fl.SetOutput(stderr)
	r := hostflags.Register(fl, defaultHome())
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() > 0 {
		fmt.Fprintf(stderr, "skein run: unexpected %q\n", fl.Arg(0))
		return 2
	}
	if err := r.Check(); err != nil {
		fmt.Fprintf(stderr, "skein run: %v\n", err)
		return 2
	}
	log, err := r.Logger(stderr)
	if err != nil {
		fmt.Fprintf(stderr, "skein run: %v\n", err)
		return 2
	}

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	starting := make(chan struct{})
	go func() { // a signal during the start ends it
		select {
		case <-sig:
			log.Info("a signal during the start: stopping it")
			cancel()
		case <-starting:
		}
	}()
	bc, err := r.Broadcast(log)
	if err != nil {
		log.Error("not started: the broadcaster", "error", err)
		return 1
	}
	peers, err := r.P2P(log)
	if err != nil {
		log.Error("not started: libp2p", "error", err)
		return 1
	}
	cfg := r.Config(log)
	if bc != nil {
		cfg.Services = append(cfg.Services, bc.Service())
	}
	h, err := host.Start(ctx, cfg)
	close(starting)
	if err != nil {
		log.Error("not started", "error", err)
		return 1
	}
	if bc != nil {
		if err := bc.Start(h); err != nil {
			log.Error("not started: the broadcaster", "error", err)
			stopHost(h, log)
			return 1
		}
		log.Info("broadcast: sending to " + r.Arc + ", status from " + r.ArcEvents)
	}
	if peers != nil {
		if err := peers.Start(h); err != nil {
			log.Error("not started: libp2p", "error", err)
			if bc != nil {
				bc.Close()
			}
			stopHost(h, log)
			return 1
		}
	}
	follower, err := r.StartHeaders(ctx, h, log)
	if err != nil {
		log.Error("not started: the header follower", "error", err)
		if peers != nil {
			peers.Close()
		}
		if bc != nil {
			bc.Close()
		}
		stopHost(h, log)
		return 1
	}
	<-sig
	log.Info("stopping (a second signal exits at once)")
	go func() {
		<-sig
		log.Warn("second signal: exiting now; the next start finishes what was half-done")
		os.Exit(1)
	}()
	if follower != nil {
		follower.Close()
	}
	if peers != nil {
		peers.Close()
	}
	if bc != nil {
		bc.Close()
	}
	if code := stopHost(h, log); code != 0 {
		return code
	}
	return 0
}

func updateTo(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("update", flag.ContinueOnError)
	fl.SetOutput(stderr)
	is := fl.String("new", "", "the image folder to update the instance to")
	was := fl.String("old", "", "the image folder the instance runs now: the rows and grants it has and -new does not are removed")
	out := fl.String("out", "", "the folder the request bodies are written to")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() > 0 || *is == "" || *out == "" {
		fmt.Fprint(stderr, "skein update: want -new IMAGE [-old IMAGE] -out DIR\n")
		return 2
	}
	u, err := update.Of(context.Background(), *is, *was)
	if err == nil {
		err = u.Write(*out, stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "skein update: %v\n", err)
		return 1
	}
	return 0
}

// stopHost: Stop with the grace; 1 when it ended with an error.
func stopHost(h *host.Host, log *slog.Logger) int {
	sctx, scancel := context.WithTimeout(context.Background(), stopGrace)
	defer scancel()
	if err := h.Stop(sctx); err != nil {
		log.Error("stopped with an error", "error", err)
		return 1
	}
	return 0
}

func version(stdout io.Writer) int {
	rev, modified := "(devel)", ""
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				if s.Value == "true" {
					modified = " (modified)"
				}
			}
		}
	}
	rt := wazero.New(wazero.Options{})
	name := rt.Name()
	rt.Close()
	fmt.Fprintf(stdout, "skein %s%s\nkernel sha256 %s\nengine %s\n%s %s/%s\n", rev, modified, kernelwasm.SHA256(), name, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return 0
}

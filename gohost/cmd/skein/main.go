// Command skein: the skein host as one program.
//
//	skein run [-home DIR] [-listen ADDR] [-node-image DIR] [-network N] [-headers URL] [flags]
//	                                                                  serve (-node-image makes the chain node;
//	                                                                  -headers follows a chaintracks service)
//	skein create [-home DIR] <handle> <image>                         make an instance on the running host
//	skein stop [-home DIR] <handle>                                   stop an instance on the running host
//	skein start [-home DIR] <handle>                                  start a stopped instance again
//	skein version                                                     what this binary is
//
// The run flags are gohost/hostflags (shared with every product binary). SKEIN_HOME names the home
// (store/, master.key, network, host.sock); -home overrides it; the default is
// ~/.skein.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/shruggr/skein/gohost/engine/wazero"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/hostflags"
	"github.com/shruggr/skein/gohost/kernelwasm"
)

// stopGrace: how long a stop lets requests in flight finish before their connections are closed.
const stopGrace = 10 * time.Second

const usage = `usage:
  skein run [-home DIR] [flags]           serve this home (skein run -h for the flags)
  skein create [-home DIR] <handle> <image>
                                          make an instance on the running host (its admin socket)
  skein stop [-home DIR] <handle>         stop an instance: not served, not woken, off the network; kept
  skein start [-home DIR] <handle>        start a stopped instance again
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
	case "create":
		return create(args[1:], stdout, stderr)
	case "stop", "start":
		return state(args[0], args[1:], stdout, stderr)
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
		cfg.Broadcaster = bc
	}
	if peers != nil {
		cfg.Notices = peers.Notices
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
		log.Info("broadcast: sending to "+r.Arc+", status from "+r.ArcEvents, "node", h.Chain().Node())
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

func create(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("create", flag.ContinueOnError)
	fl.SetOutput(stderr)
	home := fl.String("home", defaultHome(), "the home of the running host (SKEIN_HOME)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() != 2 {
		fmt.Fprint(stderr, "usage: skein create [-home DIR] <handle> <image>\n")
		return 2
	}
	handle, image := fl.Arg(0), fl.Arg(1)
	abs, err := filepath.Abs(image)
	if err != nil {
		fmt.Fprintf(stderr, "skein create: %v\n", err)
		return 1
	}
	return adminPost("create", *home, "/instances", map[string]string{"handle": handle, "image": abs}, http.StatusCreated, stdout, stderr)
}

// state: `skein stop|start [-home DIR] <handle>` over the admin socket (BUILD-host H5).
func state(cmd string, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fl.SetOutput(stderr)
	home := fl.String("home", defaultHome(), "the home of the running host (SKEIN_HOME)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() != 1 {
		fmt.Fprintf(stderr, "usage: skein %s [-home DIR] <handle>\n", cmd)
		return 2
	}
	return adminPost(cmd, *home, "/instances/"+cmd, map[string]string{"handle": fl.Arg(0)}, http.StatusOK, stdout, stderr)
}

// adminPost: one POST to the running host's admin socket; its answer printed; 0 when it is want.
func adminPost(cmd, home, path string, body any, want int, stdout, stderr io.Writer) int {
	sock := filepath.Join(home, host.SocketName)
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	b, _ := json.Marshal(body)
	resp, err := client.Post("http://skein"+path, "application/json", bytes.NewReader(b))
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			fmt.Fprintf(stderr, "skein %s: no host is running on %s (start it with `skein run`)\n", cmd, home)
			return 1
		}
		fmt.Fprintf(stderr, "skein %s: %v\n", cmd, err)
		return 1
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	stdout.Write(out)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		fmt.Fprintln(stdout)
	}
	if resp.StatusCode != want {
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

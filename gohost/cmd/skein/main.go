// Command skein: the skein host as one program.
//
//	skein run [-home DIR] [-listen ADDR] [-node-image DIR] [flags]   serve (-node-image makes the chain node)
//	skein create [-home DIR] <handle> <image>                         make an instance on the running host
//	skein version                                                     what this binary is
//
// SKEIN_HOME names the home (store/, master.key, host.sock); -home overrides it; the default is
// ~/.skein-next (never ~/.skein, the released host's home).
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
	"strings"
	"syscall"
	"time"

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/engine/wazero"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
)

// stopGrace: how long a stop lets requests in flight finish before their connections are closed.
const stopGrace = 10 * time.Second

const usage = `usage:
  skein run [-home DIR] [flags]           serve this home (skein run -h for the flags)
  skein create [-home DIR] <handle> <image>
                                          make an instance on the running host (its admin socket)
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
	case "version":
		return version(stdout)
	case "-h", "-help", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	}
	fmt.Fprintf(stderr, "skein: unknown command %q\n%s", args[0], usage)
	return 2
}

// hostNamesFlag: -host-name name=handle, repeatable (host.Config.HostNames, H2).
type hostNamesFlag map[string]string

func (f hostNamesFlag) String() string { return "" }

func (f hostNamesFlag) Set(v string) error {
	name, handle, ok := strings.Cut(v, "=")
	if !ok || name == "" || handle == "" {
		return fmt.Errorf("want <host name>=<handle>, got %q", v)
	}
	if _, dup := f[name]; dup {
		return fmt.Errorf("the host name %q is given twice", name)
	}
	f[name] = handle
	return nil
}

// defaultHome: SKEIN_HOME, else ~/.skein-next.
func defaultHome() string {
	if h := os.Getenv("SKEIN_HOME"); h != "" {
		return h
	}
	d, err := os.UserHomeDir()
	if err != nil {
		return ".skein-next"
	}
	return filepath.Join(d, ".skein-next")
}

func run(args []string, stderr io.Writer) int {
	fl := flag.NewFlagSet("run", flag.ContinueOnError)
	fl.SetOutput(stderr)
	home := fl.String("home", defaultHome(), "the home: store/, master.key, host.sock (SKEIN_HOME)")
	listen := fl.String("listen", "127.0.0.1:8080", "the HTTP address")
	node := fl.String("node", boot.DefaultNode, "the chain node's handle")
	nodeImage := fl.String("node-image", "", "on a home with no node: the image it is made from (etc/apps.json installs the chain app); none: the host runs no chain node")
	domain := fl.String("domain", "localhost", "the domain written into every new instance's genesis")
	kernels := fl.Int("kernels", runtime.GOMAXPROCS(0), "kernels running at once (the pool's size)")
	kernelMemory := fl.Int("kernel-memory", pool.DefaultMaxMemory, "bytes of wasm memory past which a kernel is not reused")
	cache := fl.Int64("cache", host.DefaultCache, "bytes of the store's block cache")
	maxBody := fl.Int64("max-body", front.DefaultMaxBody, "the largest request body, bytes")
	answerWait := fl.Duration("answer-wait", front.DefaultAnswerWait, "how long a request waits for its answer after the commit, then 202")
	requestTimeout := fl.Duration("request-timeout", front.DefaultRequestTimeout, "the whole request")
	maxSessions := fl.Int("max-sessions", auth.DefaultMaxSessions, "BRC-103 sessions kept over the host; past it the least recently used goes")
	maxPerInstance := fl.Int("max-sessions-per-instance", auth.DefaultMaxPerInstance, "BRC-103 sessions kept per instance")
	sessionIdle := fl.Duration("session-idle", auth.DefaultSessionIdle, "a BRC-103 session not used for this long is forgotten")
	hostNames := hostNamesFlag{}
	fl.Var(hostNames, "host-name", "`name=handle`: this exact host name names that instance (repeatable)")
	level := fl.String("log-level", "info", "debug, info, warn or error")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() > 0 {
		fmt.Fprintf(stderr, "skein run: unexpected %q\n", fl.Arg(0))
		return 2
	}
	var lv slog.Level
	if err := lv.UnmarshalText([]byte(*level)); err != nil {
		fmt.Fprintf(stderr, "skein run: -log-level: %v\n", err)
		return 2
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: lv}))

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
	h, err := host.Start(ctx, host.Config{Home: *home, Listen: *listen, Node: *node, NodeImage: *nodeImage, Domain: *domain,
		Kernels: *kernels, KernelMemory: *kernelMemory, Cache: *cache, MaxBody: *maxBody,
		AnswerWait: *answerWait, RequestTimeout: *requestTimeout, Log: log,
		MaxSessions: *maxSessions, MaxSessionsPerInstance: *maxPerInstance, SessionIdle: *sessionIdle,
		HostNames: hostNames})
	close(starting)
	if err != nil {
		log.Error("not started", "error", err)
		return 1
	}
	<-sig
	log.Info("stopping (a second signal exits at once)")
	go func() {
		<-sig
		log.Warn("second signal: exiting now; the next start finishes what was half-done")
		os.Exit(1)
	}()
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
	sock := filepath.Join(*home, host.SocketName)
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	body, _ := json.Marshal(map[string]string{"handle": handle, "image": abs})
	resp, err := client.Post("http://skein/instances", "application/json", bytes.NewReader(body))
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			fmt.Fprintf(stderr, "skein create: no host is running on %s (start it with `skein run`)\n", *home)
			return 1
		}
		fmt.Fprintf(stderr, "skein create: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	stdout.Write(out)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		fmt.Fprintln(stdout)
	}
	if resp.StatusCode != http.StatusCreated {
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

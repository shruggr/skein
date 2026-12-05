// Package admin is the host's own administration surface (step1-plan.md WP-H5): net/http on a unix
// socket, $SKEIN_HOME/host.sock, mode 0600. Whoever can open that file may call it; its file
// permission is the only authorisation (no token, no peer-credential check). Four requests: create an
// instance, list instances, stop and start one (BUILD-host H5). These are host operations, never kernel
// requests.
//
//	POST /instances        {"handle": "<text>", "image": "<absolute folder>", "facts"?: "<handle>"}
//	                       → 201 {"handle", "entry", "genesis", "tree", "apps", "own_chain", "stopped", "facts"?}
//	GET  /instances        → 200 {"instances": [<the same shape>, …]}  (handle byte order)
//	POST /instances/stop   {"handle": "<text>"} → 200 {"handle", "stopped": true}
//	POST /instances/start  {"handle": "<text>"} → 200 {"handle", "stopped": false}
//
// Stop and start: 404 {"error"} no such instance; 422 {"error"} the chain node (never stopped).
//
// "facts" (BUILD-pool-services S1): the instance whose facts the new one reads through the kernel's
// `facts` service, written in the host's own record of it at its making (host.CreateReading); "" is
// 400. Shown as "facts" wherever an instance is.
//
// Errors are JSON: 400 {"error"} a malformed request; 409 {"error"} the instance exists or is being
// created; 422 {"refused"} the kernel's refusal, its text exactly as given; 422 {"error"} a folder
// the host could not take, a handle the store or the keys refuse, a node image with no chain app;
// 500 {"error"} anything else.
package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// MaxBody: the largest create request body accepted.
const MaxBody = 64 << 10

// Listen: a unix socket at path, mode 0600 before it is returned. A file already at path: not a
// socket → refused; a socket another process answers on → refused; a socket nobody answers on (left
// by a host that was killed) → removed. Closing the listener removes the file.
func Listen(path string) (net.Listener, error) {
	if st, err := os.Lstat(path); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("admin: %s exists and is not a socket", path)
		}
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, fmt.Errorf("admin: %s: another host is listening", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("admin: removing the stale %s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Instance: the JSON shape of an instance (CIDs in their string form).
type Instance struct {
	Handle   string   `json:"handle"`
	Entry    string   `json:"entry"`
	Genesis  string   `json:"genesis"`
	Tree     string   `json:"tree"`
	Apps     []string `json:"apps"`
	OwnChain bool     `json:"own_chain"`
	Stopped  bool     `json:"stopped"`
	Facts    string   `json:"facts,omitempty"`
}

func shape(in boot.Instance, stopped bool, facts string) Instance {
	return Instance{Handle: in.Handle, Entry: in.Entry.String(), Genesis: in.Genesis.String(), Tree: in.Tree.String(), Apps: in.Apps, OwnChain: in.OwnChain, Stopped: stopped, Facts: facts}
}

// States: the host's stop and start of an instance, and its facts wiring (host.Host). Nil: the stop
// and start requests are answered 404, and a create naming "facts" is 422.
type States interface {
	Stopped(handle string) bool
	StopInstance(ctx context.Context, handle string) error
	StartInstance(ctx context.Context, handle string) error
	CreateReading(ctx context.Context, handle, image, facts string) (boot.Instance, error)
	FactsOf(handle string) (string, bool, error)
}

// HandleRequest: the body of POST /instances/stop and /instances/start.
type HandleRequest struct {
	Handle *string `json:"handle"`
}

// CreateRequest: the body of POST /instances.
type CreateRequest struct {
	Handle *string `json:"handle"`
	Image  *string `json:"image"`
	Facts  *string `json:"facts"`
}

// Handler: the admin requests over m and the host's states st.
func Handler(m *boot.Maker, st States) http.Handler {
	stopped := func(h string) bool { return st != nil && st.Stopped(h) }
	factsOf := func(h string) string {
		if st == nil {
			return ""
		}
		t, _, _ := st.FactsOf(h)
		return t
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /instances", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
		if err != nil {
			reply(w, http.StatusBadRequest, map[string]any{"error": "the body: " + err.Error()})
			return
		}
		var req CreateRequest
		d := json.NewDecoder(bytes.NewReader(body))
		d.DisallowUnknownFields()
		if err := d.Decode(&req); err != nil {
			reply(w, http.StatusBadRequest, map[string]any{"error": "the body is not {\"handle\", \"image\"}: " + err.Error()})
			return
		}
		if d.More() {
			reply(w, http.StatusBadRequest, map[string]any{"error": "the body holds more than one JSON value"})
			return
		}
		if req.Handle == nil || req.Image == nil {
			reply(w, http.StatusBadRequest, map[string]any{"error": "the body needs both \"handle\" and \"image\""})
			return
		}
		// A creation, once begun, finishes (or clears what it left) even if the caller goes away.
		ctx := context.WithoutCancel(r.Context())
		var in boot.Instance
		switch {
		case req.Facts == nil:
			in, err = m.Create(ctx, *req.Handle, *req.Image)
		case *req.Facts == "":
			reply(w, http.StatusBadRequest, map[string]any{"error": "\"facts\" names no instance"})
			return
		case st == nil:
			reply(w, http.StatusUnprocessableEntity, map[string]any{"error": "this host wires no facts"})
			return
		default:
			in, err = st.CreateReading(ctx, *req.Handle, *req.Image, *req.Facts)
		}
		if err != nil {
			status, body := failure(err)
			reply(w, status, body)
			return
		}
		reply(w, http.StatusCreated, shape(in, stopped(in.Handle), factsOf(in.Handle)))
	})
	mux.HandleFunc("GET /instances", func(w http.ResponseWriter, r *http.Request) {
		l, err := m.List()
		if err != nil {
			reply(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		out := make([]Instance, 0, len(l))
		for _, in := range l {
			out = append(out, shape(in, stopped(in.Handle), factsOf(in.Handle)))
		}
		reply(w, http.StatusOK, map[string]any{"instances": out})
	})
	if st != nil {
		state := func(stop bool) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
				if err != nil {
					reply(w, http.StatusBadRequest, map[string]any{"error": "the body: " + err.Error()})
					return
				}
				var req HandleRequest
				d := json.NewDecoder(bytes.NewReader(body))
				d.DisallowUnknownFields()
				if err := d.Decode(&req); err != nil || d.More() || req.Handle == nil {
					reply(w, http.StatusBadRequest, map[string]any{"error": "the body is not {\"handle\"}"})
					return
				}
				ctx := context.WithoutCancel(r.Context())
				if stop {
					err = st.StopInstance(ctx, *req.Handle)
				} else {
					err = st.StartInstance(ctx, *req.Handle)
				}
				switch {
				case err == nil:
					reply(w, http.StatusOK, map[string]any{"handle": *req.Handle, "stopped": stop})
				case errors.Is(err, boot.ErrNoInstance):
					reply(w, http.StatusNotFound, map[string]any{"error": err.Error()})
				case errors.Is(err, boot.ErrNodeState):
					reply(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error()})
				default:
					reply(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				}
			}
		}
		mux.HandleFunc("POST /instances/stop", state(true))
		mux.HandleFunc("POST /instances/start", state(false))
	}
	return mux
}

// failure: a Create error as status and body.
func failure(err error) (int, any) {
	var ref *kernel.Refusal
	var fe *boot.FolderError
	switch {
	case errors.As(err, &ref):
		return http.StatusUnprocessableEntity, map[string]any{"refused": ref.Text}
	case errors.Is(err, boot.ErrExists), errors.Is(err, boot.ErrCreating):
		return http.StatusConflict, map[string]any{"error": err.Error()}
	case errors.As(err, &fe), errors.Is(err, store.ErrBadName), errors.Is(err, boot.ErrNodeWithoutChain), errors.Is(err, boot.ErrKey):
		return http.StatusUnprocessableEntity, map[string]any{"error": err.Error()}
	default:
		return http.StatusInternalServerError, map[string]any{"error": err.Error()}
	}
}

func reply(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status, b = http.StatusInternalServerError, []byte(`{"error":"the answer could not be written"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(append(b, '\n'))
}

// Package admin is the host's own administration surface (step1-plan.md WP-H5): net/http on a unix
// socket, $SKEIN_HOME/host.sock, mode 0600. Whoever can open that file may call it; its file
// permission is the only authorisation (no token, no peer-credential check). Two requests: create an
// instance, list instances. These are host operations, never kernel requests.
//
//	POST /instances  {"handle": "<text>", "image": "<absolute folder>"}
//	                 → 201 {"handle", "entry", "genesis", "tree", "apps", "own_chain"}
//	GET  /instances  → 200 {"instances": [<the same shape>, …]}  (handle byte order)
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
}

func shape(in boot.Instance) Instance {
	return Instance{Handle: in.Handle, Entry: in.Entry.String(), Genesis: in.Genesis.String(), Tree: in.Tree.String(), Apps: in.Apps, OwnChain: in.OwnChain}
}

// CreateRequest: the body of POST /instances.
type CreateRequest struct {
	Handle *string `json:"handle"`
	Image  *string `json:"image"`
}

// Handler: the admin requests over m.
func Handler(m *boot.Maker) http.Handler {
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
		in, err := m.Create(context.WithoutCancel(r.Context()), *req.Handle, *req.Image)
		if err != nil {
			status, body := failure(err)
			reply(w, status, body)
			return
		}
		reply(w, http.StatusCreated, shape(in))
	})
	mux.HandleFunc("GET /instances", func(w http.ResponseWriter, r *http.Request) {
		l, err := m.List()
		if err != nil {
			reply(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		out := make([]Instance, 0, len(l))
		for _, in := range l {
			out = append(out, shape(in))
		}
		reply(w, http.StatusOK, map[string]any{"instances": out})
	})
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

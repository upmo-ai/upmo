// Package sandboxdfake is sandboxd at its HTTP wire, behind the service HMAC
// for the sandboxd audience, for tests that drive the real sandboxd client.
// internal/sandboxd itself is importable only from cmd/sandboxd.
package sandboxdfake

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/svcsig"
)

// The sandboxd routes the fake answers.
const (
	PathCreate    = "/upmo.sandboxd.v1.Runtime/Create"
	PathDestroy   = "/upmo.sandboxd.v1.Runtime/Destroy"
	PathExec      = "/upmo.sandboxd.v1.Runtime/Exec"
	PathReadFile  = "/upmo.sandboxd.v1.Runtime/ReadFile"
	PathWriteFile = "/upmo.sandboxd.v1.Runtime/WriteFile"
)

// Fake answers Create, Destroy, Exec and the file calls, and records what it
// was asked. Create numbers its sandboxes box-1, box-2 and so on. Every
// command exits 0 unless FailOn names one of its arguments, which then
// exits 128. A call on a sandbox it never created, destroyed or forgot
// answers not_found. The zero value is ready.
type Fake struct {
	// Refuse, when set, is the status every Create answers.
	Refuse int
	// FailOn fails every command that has it as an argument.
	FailOn string
	// Reply, when set, is the stdout of each command.
	Reply func(args []string) string
	// GoneOn, when set, makes every call whose file path or command
	// arguments name it answer not_found, on any sandbox.
	GoneOn string
	// Gate, when set, holds every call to GatePath (Exec when empty) until
	// it is closed, after closing Entered on the first. Hold sets them once
	// the fake is serving.
	Gate     chan struct{}
	Entered  chan struct{}
	GatePath string

	mu       sync.Mutex
	entered  bool
	next     int
	live     map[string]bool
	calls    []string
	created  []map[string]any
	destroys []string
	execs    []Exec
	files    map[string][]byte
}

// Exec is one command the fake ran.
type Exec struct {
	ID      string
	Args    []string
	Dir     string
	Timeout time.Duration
}

// Key is a sandboxd service key of 32 bytes of b.
func Key(b byte) string {
	return svcsig.KeyPrefix + "sandboxd_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

// Serve starts the fake behind the HMAC derived from key and closes it when the test ends.
func (f *Fake) Serve(t testing.TB, key string) *httptest.Server {
	t.Helper()
	derived, err := svcsig.ParseAudienceKey(key, svcsig.AudienceSandboxd)
	if err != nil {
		t.Fatal(err)
	}
	h, err := svcsig.Handler([][]byte{derived}, svcsig.AudienceSandboxd, 1<<20, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serve(t, w, r)
	}))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func (f *Fake) serve(t testing.TB, w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	gate, path := f.Gate, f.GatePath
	if path == "" {
		path = PathExec
	}
	if gate != nil && r.URL.Path == path {
		if !f.entered {
			f.entered = true
			close(f.Entered)
		}
	} else {
		gate = nil
	}
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	var body struct {
		ID        string   `json:"id"`
		Args      []string `json:"args"`
		Dir       string   `json:"dir"`
		TimeoutMS int64    `json:"timeout_ms"`
		Path      string   `json:"path"`
		Data      []byte   `json:"data"`
	}
	var create map[string]any
	var err error
	if r.URL.Path == PathCreate {
		err = json.NewDecoder(r.Body).Decode(&create)
	} else {
		err = json.NewDecoder(r.Body).Decode(&body)
	}
	if err != nil {
		t.Errorf("sandboxdfake %s body: %v", r.URL.Path, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.URL.Path)
	gone := f.GoneOn != "" && (body.Path == f.GoneOn || slices.Contains(body.Args, f.GoneOn))
	if r.URL.Path != PathCreate && (!f.live[body.ID] || gone) {
		w.Header().Set("Upmo-Error", "not_found")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("{}"))
		return
	}
	switch r.URL.Path {
	case PathCreate:
		if f.Refuse != 0 {
			w.WriteHeader(f.Refuse)
			_, _ = w.Write([]byte("{}"))
			return
		}
		f.created = append(f.created, create)
		f.next++
		id := fmt.Sprintf("box-%d", f.next)
		if f.live == nil {
			f.live = map[string]bool{}
		}
		f.live[id] = true
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      id,
			"tier":    "container",
			"shape":   map[string]any{"scratch": "scratch", "cpu": 1, "burst": 2, "pids": 256, "exec_seconds": 900},
			"expires": time.Now().Add(time.Hour).UTC(),
		})
	case PathDestroy:
		f.destroys = append(f.destroys, body.ID)
		delete(f.live, body.ID)
		_, _ = w.Write([]byte("{}"))
	case PathExec:
		f.execs = append(f.execs, Exec{ID: body.ID, Args: body.Args, Dir: body.Dir, Timeout: time.Duration(body.TimeoutMS) * time.Millisecond})
		w.Header().Set("Content-Type", "application/x-ndjson")
		enc := json.NewEncoder(w)
		if f.Reply != nil {
			if out := f.Reply(body.Args); out != "" {
				_ = enc.Encode(map[string]any{"type": "output", "stream": "stdout", "data": []byte(out)})
			}
		}
		code := 0
		if f.FailOn != "" && slices.Contains(body.Args, f.FailOn) {
			code = 128
			_ = enc.Encode(map[string]any{"type": "output", "stream": "stderr", "data": []byte("fatal: no network")})
		}
		_ = enc.Encode(map[string]any{"type": "exit", "code": code})
	case PathWriteFile:
		if f.files == nil {
			f.files = map[string][]byte{}
		}
		f.files[body.ID+":"+body.Path] = body.Data
		_, _ = w.Write([]byte("{}"))
	case PathReadFile:
		data, ok := f.files[body.ID+":"+body.Path]
		if !ok {
			w.Header().Set("Upmo-Error", "no_file")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("{}"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	default:
		http.NotFound(w, r)
	}
}

// Seen returns the paths called, the Create bodies and the destroyed ids, in order.
func (f *Fake) Seen() ([]string, []map[string]any, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls), slices.Clone(f.created), slices.Clone(f.destroys)
}

// Execs returns every command run, in order.
func (f *Fake) Execs() []Exec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.execs)
}

// Hold gates every later call to path until open is closed; entered closes
// when the first arrives.
func (f *Fake) Hold(path string) (entered, open chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Gate, f.Entered, f.GatePath, f.entered = make(chan struct{}), make(chan struct{}), path, false
	return f.Entered, f.Gate
}

// Forget makes every later call on id answer not_found, as when sandboxd
// reclaimed the sandbox at its TTL.
func (f *Fake) Forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, id)
}

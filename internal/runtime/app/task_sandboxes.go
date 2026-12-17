package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/runtime/domain"
)

const (
	// SandboxImage is the image a task sandbox starts from when TaskSandboxes names none.
	// It is the base target of deploy/sandbox/Dockerfile (compose service
	// sandbox-image). UPMO_SANDBOX_IMAGE overrides it.
	SandboxImage = "upmo/sandbox:base"
	// SandboxTTL is how long a task sandbox lives when TaskSandboxes names no TTL.
	// sandboxd reclaims it after that even if no Release arrives.
	SandboxTTL = 30 * time.Minute
	// settleTimeout bounds the done call that settles a task once its
	// provisioning stops in the background.
	settleTimeout = 30 * time.Second
)

var (
	// ErrSandboxdUnset reports a sandbox that is needed while no provider is
	// wired, because UPMO_SANDBOXD_URL is unset.
	ErrSandboxdUnset = errors.New("runtime: sandboxd is not configured")
	// ErrNoTaskSandboxStore reports TaskSandboxes wired to sandboxd with nowhere to record
	// the task sandbox, so a sandbox it created could not be released after a restart.
	ErrNoTaskSandboxStore = errors.New("runtime: task sandboxes have no store")
	// ErrAlreadyHeld reports a task that already holds a sandbox, or has one
	// being created.
	ErrAlreadyHeld = errors.New("runtime: task already holds a sandbox")
	// ErrNoHeldSandbox reports a task with no held sandbox id in the store.
	ErrNoHeldSandbox = errors.New("runtime: task holds no sandbox")
	// ErrReleased reports a task released while its sandbox was being
	// created. The new sandbox is destroyed.
	ErrReleased = errors.New("runtime: task released during create")
)

// TaskSandboxStore is the durable record of which sandbox each task holds, so a
// task sandbox outlives the process that created it. Task ids are canonical uuids.
// A task sandbox with no sandbox id is a Create still in flight.
type TaskSandboxStore interface {
	// Claim records a pending task sandbox for taskID that lapses after ttl,
	// with secretHash, the SHA-256 of the proxy secret Create sends. It
	// answers ErrAlreadyHeld when the task already holds a sandbox.
	Claim(ctx context.Context, taskID string, ttl time.Duration, secretHash []byte) error
	// Fill records sandboxID on taskID's pending task sandbox, and expires when it
	// is not zero, only while the row is the claim secretHash made. It reports
	// false when that pending task sandbox is gone, because a Release dropped it.
	Fill(ctx context.Context, taskID, sandboxID string, expires time.Time, secretHash []byte) (bool, error)
	// Lookup returns the sandbox id taskID holds, empty while pending, and
	// whether the task has a sandbox binding at all.
	Lookup(ctx context.Context, taskID string) (string, bool, error)
	// Drop forgets taskID's task sandbox if it still holds sandboxID. An empty
	// sandboxID drops only a pending task sandbox. A task sandbox that is gone is not an error.
	Drop(ctx context.Context, taskID, sandboxID string) error
	// DropClaim forgets taskID's pending task sandbox only while it is the
	// claim secretHash made.
	DropClaim(ctx context.Context, taskID string, secretHash []byte) error
	// DropHeld forgets taskID's task sandbox only while it holds sandboxID,
	// and reports whether it did.
	DropHeld(ctx context.Context, taskID, sandboxID string) (bool, error)
	// MarkReady records that taskID's task sandbox, holding sandboxID, has
	// passed its provisioning. It reports false when the row holds no such sandbox.
	MarkReady(ctx context.Context, taskID, sandboxID string) (bool, error)
	// State reads taskID's task sandbox and whether it exists.
	State(ctx context.Context, taskID string) (TaskSandboxState, bool, error)
	// DropStale forgets taskID's task sandbox only when it never became ready
	// and its expiry has passed, and returns the sandbox id it held, if any.
	DropStale(ctx context.Context, taskID string) (string, bool, error)
}

// TaskSandboxState is a task sandbox as any process sees it: the sandbox it
// holds (empty while pending), whether its provisioning passed, and whether
// it is stale: never ready and past its expiry, so its creator is gone.
type TaskSandboxState struct {
	SandboxID string
	Ready     bool
	Stale     bool
}

// TaskSandboxes records which sandbox each task holds in its Store and creates and
// destroys it through the provider. Because the Store is durable, a brain
// that restarts can still Release a task sandbox an earlier process created.
//
// A nil Provider means sandboxd is not configured: Start refuses with
// ErrSandboxdUnset and Release leaves any recorded task sandbox for a brain that can
// reach sandboxd. sandboxd still reclaims every sandbox at its TTL.
type TaskSandboxes struct {
	// Provider is the sandboxd client, or nil when UPMO_SANDBOXD_URL is unset.
	Provider SandboxProvider
	// Store records each task sandbox. Production keeps it in the runtime schema.
	Store TaskSandboxStore
	// Image and TTL fill the spec Provision builds. Empty means SandboxImage and SandboxTTL.
	Image string
	TTL   time.Duration
	// Log records a Destroy or a provisioning that failed. Nil logs nothing.
	Log *slog.Logger

	// mu guards progress, the provisioning of each task sandbox in this process.
	mu       sync.Mutex
	progress map[string]*preparing
	// running counts the provisionings still running in the background.
	running sync.WaitGroup
}

// preparing is one task sandbox's provisioning: its record, and the stop that
// cancels its background phases once they have started.
type preparing struct {
	rec  domain.Record
	stop context.CancelFunc
}

// Done receives the outcome of a provisioning that ran in the background:
// nil at PhaseReady, or the PhaseError of the phase that failed. ctx is
// detached from the request that opened the task and bounded, so done can
// fail the task. By the time done gets an error, the failed sandbox is
// already destroyed and its row dropped. The error done returns is logged.
type Done func(ctx context.Context, err error) error

// Ready reports whether TaskSandboxes can create a sandbox.
func (s *TaskSandboxes) Ready() bool {
	return s != nil && s.Provider != nil && s.Store != nil
}

// Provision creates a sandbox for taskID when repo or classes need one
// and reports whether one was needed. When none is needed it
// does not call the provider. A repo CloneURL refuses is refused before
// Create.
//
// Provision returns as soon as the task sandbox holds its sandbox. The
// provisioning phases then run in the background, on a context
// detached from ctx and bounded by the task sandbox's TTL, because the sandbox is
// gone after that anyway. When they stop, done is called once with the
// outcome. A phase that fails drops the task sandbox only while it still
// holds this sandbox, and destroys this sandbox; done then fails the task.
// When another process holds the task by then, done is not called and its
// row and sandbox are left alone. done is not called once a Release has
// stopped the phases, because whoever released the task sandbox has
// already moved the task on. Progress shows the record from the start
// until Release or a failed phase.
func (s *TaskSandboxes) Provision(ctx context.Context, taskID, repo string, classes []domain.Class, done Done) (bool, error) {
	needs, err := domain.NeedsSandbox(repo, classes)
	if err != nil || !needs {
		return false, err
	}
	if _, err := domain.CloneURL(repo); err != nil {
		return true, err
	}
	key, ok := taskKey(taskID)
	if !ok {
		return true, ErrSpec
	}
	// Tracked before Start, so a Release from here on also forgets it.
	mine := s.begin(key)
	spec := s.spec(taskID, repo)
	box, err := s.Start(ctx, taskID, spec)
	if err != nil {
		if mine != nil {
			s.forget(key, mine)
		}
		return true, err
	}

	// The TTL is brain's own clock, so sandboxd's clock cannot cut it short.
	run, stop := context.WithTimeout(context.WithoutCancel(ctx), spec.TTL)
	if mine == nil || !s.arm(key, mine, stop) {
		// A Release came between Start and here, or this call never owned
		// the record; either way the phases are not this call's to run.
		stop()
		return true, ErrReleased
	}
	s.running.Go(func() { s.prepare(run, stop, key, mine, box.ID, repo, done) })
	return true, nil
}

// prepare runs the provisioning phases for key in sandbox id and hands the
// outcome to done, unless a Release stopped them first. It never lets a
// panic out of its goroutine: one in the phases fails the provisioning,
// and one in done is logged.
func (s *TaskSandboxes) prepare(ctx context.Context, stop context.CancelFunc, key string, mine *preparing, id, repo string, done Done) {
	defer stop()
	defer func() {
		if p := recover(); p != nil {
			s.warn("sandbox provisioning settle panicked", "task", key, "sandbox", id, "panic", p)
		}
	}()
	rec, err := s.phases(ctx, key, mine, id, repo)
	if !s.holds(key, mine) {
		return
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	if err == nil {
		// Ready is marked before done runs, and a sandbox that cannot be marked fails closed.
		if ok, merr := s.Store.MarkReady(settle, key, id); merr != nil {
			err = merr
		} else if !ok {
			err = ErrReleased
		}
		if err != nil {
			s.warn("sandbox ready mark failed", "task", key, "sandbox", id, "err", err)
		}
	} else {
		s.warn("sandbox provisioning failed", "task", key, "sandbox", id, "phase", rec.Phase, "err", err)
	}
	if err != nil && !s.dropFailed(settle, key, mine, id) {
		// Another process holds the task now; its outcome is not this provisioning's.
		return
	}
	if done == nil {
		return
	}
	if derr := done(settle, err); derr != nil {
		s.warn("sandbox provisioning settle failed", "task", key, "sandbox", id, "err", derr)
	}
}

// dropFailed cleans up a failed provisioning of sandbox id and nothing
// else: it drops key's row only while the row still holds id, forgets
// mine, and destroys id. It reports whether the row was still this
// provisioning's, so done may settle the task.
func (s *TaskSandboxes) dropFailed(ctx context.Context, key string, mine *preparing, id string) bool {
	dropped, err := s.Store.DropHeld(ctx, key, id)
	if err != nil {
		s.warn("sandbox drop failed", "task", key, "sandbox", id, "err", err)
	}
	s.forget(key, mine)
	// Best effort: a failure is logged and sandboxd reclaims it at its TTL.
	_ = s.destroy(ctx, key, id)
	return err == nil && dropped
}

// phases runs the Provisioner, turning a panic into a failed provisioning.
func (s *TaskSandboxes) phases(ctx context.Context, key string, mine *preparing, id, repo string) (rec domain.Record, err error) {
	defer func() {
		if p := recover(); p != nil {
			rec, err = domain.Record{Phase: domain.PhaseFailed}, fmt.Errorf("%w: panic: %v", ErrProvisionFailed, p)
			s.update(key, mine, rec)
		}
	}()
	prep := Provisioner{Provider: s.Provider, Track: func(rec domain.Record) { s.update(key, mine, rec) }}
	return prep.Run(ctx, id, repo)
}

// Wait blocks until every provisioning running in the background has
// stopped, or ctx ends. brain calls it on shutdown, after the server has
// stopped taking requests, so no new provisioning starts while it waits.
func (s *TaskSandboxes) Wait(ctx context.Context) error {
	if s == nil {
		return nil
	}
	idle := make(chan struct{})
	go func() {
		s.running.Wait()
		close(idle)
	}()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Progress returns the provisioning record of taskID's task sandbox, from the
// moment Provision starts until Release or a failed phase, including while its phases run.
// It lives in this process only; the task sandbox itself is in the Store.
func (s *TaskSandboxes) Progress(taskID string) (domain.Record, bool) {
	key, ok := taskKey(taskID)
	if s == nil || !ok {
		return domain.Record{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.progress[key]
	if !ok {
		return domain.Record{}, false
	}
	return p.rec, true
}

// begin adds a fresh provisioning for key and returns it, or nil when key
// already has one or s is nil.
func (s *TaskSandboxes) begin(key string) *preparing {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.progress[key]; ok {
		return nil
	}
	if s.progress == nil {
		s.progress = map[string]*preparing{}
	}
	p := &preparing{rec: domain.Begin()}
	s.progress[key] = p
	return p
}

// arm gives mine the stop for its background phases, and reports false
// when a Release has already forgotten it.
func (s *TaskSandboxes) arm(key string, mine *preparing, stop context.CancelFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.progress[key] != mine {
		return false
	}
	mine.stop = stop
	return true
}

// update records rec on mine while key still holds it, so phases that
// run on after a Release leave nothing behind.
func (s *TaskSandboxes) update(key string, mine *preparing, rec domain.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.progress[key] == mine {
		mine.rec = rec
	}
}

// holds reports whether key still holds mine, that is, no Release came.
func (s *TaskSandboxes) holds(key string, mine *preparing) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.progress[key] == mine
}

// forget drops key's provisioning, or only mine when mine is not nil, and
// stops its background phases.
func (s *TaskSandboxes) forget(key string, mine *preparing) {
	if s == nil {
		return
	}
	s.mu.Lock()
	var stop context.CancelFunc
	if p, ok := s.progress[key]; ok && (mine == nil || p == mine) {
		delete(s.progress, key)
		stop = p.stop
	}
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (s *TaskSandboxes) warn(msg string, args ...any) {
	if s.Log != nil {
		s.Log.Warn(msg, args...)
	}
}

// spec is the sandbox Provision asks for: the container tier, the task sandbox
// image and TTL, and the clone host on the allow-list when repo has one.
func (s *TaskSandboxes) spec(taskID, repo string) Spec {
	spec := Spec{Task: taskID, Image: SandboxImage, Tier: domain.TierContainer, TTL: SandboxTTL}
	if s != nil && strings.TrimSpace(s.Image) != "" {
		spec.Image = s.Image
	}
	if s != nil && s.TTL > 0 {
		spec.TTL = s.TTL
	}
	if clone, err := domain.CloneURL(repo); err == nil && clone != "" {
		if u, err := url.Parse(clone); err == nil {
			if host := u.Hostname(); host != "" {
				spec.Allow = []string{host}
			}
		}
	}
	return spec
}

// Start admits spec, claims taskID's task sandbox, creates its sandbox and records
// it. A blank spec task takes taskID; a different one is refused with
// ErrSpec. A sandbox that cannot be recorded is destroyed, so no sandbox is
// left that a restarted brain could not release. Start chooses the proxy
// secret itself, whatever spec carries: the claim stores its SHA-256 and
// Create sends the secret.
func (s *TaskSandboxes) Start(ctx context.Context, taskID string, spec Spec) (Sandbox, error) {
	if s == nil || s.Provider == nil {
		return Sandbox{}, ErrSandboxdUnset
	}
	if s.Store == nil {
		return Sandbox{}, ErrNoTaskSandboxStore
	}
	key, ok := taskKey(taskID)
	if !ok {
		return Sandbox{}, ErrSpec
	}
	if strings.TrimSpace(spec.Task) == "" {
		spec.Task = key
	}
	spec, err := CheckSpec(spec)
	if err != nil {
		return Sandbox{}, err
	}
	if spec.Task != key {
		return Sandbox{}, ErrSpec
	}

	spec.ProxySecret = make([]byte, 32)
	if _, err := rand.Read(spec.ProxySecret); err != nil {
		return Sandbox{}, err
	}
	hash := sha256.Sum256(spec.ProxySecret)
	if err := s.Store.Claim(ctx, key, spec.TTL, hash[:]); err != nil {
		return Sandbox{}, err
	}
	box, err := s.Provider.Create(ctx, spec)
	// The caller may have gone; the task sandbox is still settled.
	settle := context.WithoutCancel(ctx)
	if err != nil {
		return Sandbox{}, errors.Join(err, s.Store.DropClaim(settle, key, hash[:]))
	}
	held, err := domain.NewHold(box.ID)
	if err != nil {
		return Sandbox{}, errors.Join(err, s.Store.DropClaim(settle, key, hash[:]))
	}
	filled, err := s.Store.Fill(settle, key, held.Container, box.Expires, hash[:])
	if err != nil || !filled {
		// Best effort: a failure is logged and sandboxd reclaims it at its TTL.
		_ = s.destroy(settle, key, held.Container)
		if err != nil {
			return Sandbox{}, errors.Join(err, s.Store.DropClaim(settle, key, hash[:]))
		}
		return Sandbox{}, ErrReleased
	}
	return box, nil
}

// Release destroys the sandbox taskID holds and forgets it and its
// provisioning record, stopping any phases still running in the
// background. A task that holds none, or a nil TaskSandboxes, is a no-op. A pending task sandbox is dropped, and
// the Start still creating it destroys the sandbox once Create returns; a
// pending task sandbox whose process is gone has no sandbox id to destroy, and
// sandboxd reclaims that sandbox at its TTL. A sandbox sandboxd no longer
// has is forgotten. Any other Destroy failure keeps the task sandbox, so a later
// Release can retry, and sandboxd still reclaims the sandbox at its TTL.
func (s *TaskSandboxes) Release(ctx context.Context, taskID string) error {
	if s == nil {
		return nil
	}
	key, ok := taskKey(taskID)
	if !ok {
		return ErrSpec
	}
	s.forget(key, nil)
	if s.Provider == nil || s.Store == nil {
		return nil
	}
	id, held, err := s.Store.Lookup(ctx, key)
	if err != nil || !held {
		return err
	}
	if id != "" {
		if err := s.destroy(ctx, key, id); err != nil {
			return err
		}
	}
	return s.Store.Drop(ctx, key, id)
}

// Held returns the sandbox id taskID holds, if any. A pending task sandbox holds none.
func (s *TaskSandboxes) Held(ctx context.Context, taskID string) (string, bool, error) {
	key, ok := taskKey(taskID)
	if s == nil || s.Store == nil || !ok {
		return "", false, nil
	}
	id, held, err := s.Store.Lookup(ctx, key)
	if err != nil || !held || id == "" {
		return "", false, err
	}
	return id, true, nil
}

// State reads taskID's task sandbox as any process sees it, and whether it exists.
func (s *TaskSandboxes) State(ctx context.Context, taskID string) (TaskSandboxState, bool, error) {
	if s == nil || s.Store == nil {
		return TaskSandboxState{}, false, ErrNoTaskSandboxStore
	}
	key, ok := taskKey(taskID)
	if !ok {
		return TaskSandboxState{}, false, ErrSpec
	}
	return s.Store.State(ctx, key)
}

// DropStale forgets taskID's task sandbox when it never became ready and its
// expiry has passed, then destroys the sandbox it held, if any. Local
// progress is forgotten as Release does. A sandbox sandboxd no longer has is gone.
func (s *TaskSandboxes) DropStale(ctx context.Context, taskID string) error {
	if !s.Ready() {
		return ErrSandboxdUnset
	}
	key, ok := taskKey(taskID)
	if !ok {
		return ErrSpec
	}
	s.forget(key, nil)
	id, dropped, err := s.Store.DropStale(ctx, key)
	if err != nil || !dropped || id == "" {
		return err
	}
	return s.destroy(ctx, key, id)
}

// StartEditor starts the code editor beside the sandbox taskID holds.
func (s *TaskSandboxes) StartEditor(ctx context.Context, taskID, status string) (Endpoint, error) {
	if s == nil || s.Provider == nil {
		return Endpoint{}, ErrSandboxdUnset
	}
	id, held, err := s.Held(ctx, taskID)
	if err != nil {
		return Endpoint{}, err
	}
	if !held {
		return Endpoint{}, ErrNoHeldSandbox
	}
	return s.Provider.StartEditor(ctx, id, status)
}

// destroy calls the provider and treats a sandbox it no longer has as gone.
func (s *TaskSandboxes) destroy(ctx context.Context, key, id string) error {
	err := s.Provider.Destroy(ctx, id)
	if err == nil || errors.Is(err, ErrNotFound) {
		return nil
	}
	if s.Log != nil {
		s.Log.Warn("sandbox destroy failed", "task", key, "sandbox", id, "err", err)
	}
	return err
}

// taskKey is the canonical task id, so one task has one task sandbox however its
// id is written.
func taskKey(taskID string) (string, bool) {
	id, err := uuid.Parse(strings.TrimSpace(taskID))
	if err != nil || id == uuid.Nil {
		return "", false
	}
	return id.String(), true
}

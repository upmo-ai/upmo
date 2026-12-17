//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/runtime/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const task = "018f3b2c-7a10-7c4a-8e11-111111111111"

// hash is the shape of a stored proxy secret hash: 32 bytes.
var hash = bytes.Repeat([]byte{0x61}, 32)

func TestMigrationRecordsItsVersionInTheRuntimeSchema(t *testing.T) {
	owner := up(t)
	var n int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM runtime.goose_db_version WHERE version_id > 0`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("runtime versions = %d, want 1", n)
	}
	if err := migrate.Down(context.Background(), owner, runtime.Schema, runtime.Migrations()); err != nil {
		t.Fatal(err)
	}
	var gone bool
	if err := owner.QueryRow(context.Background(), `SELECT to_regnamespace('runtime') IS NULL`).Scan(&gone); err != nil {
		t.Fatal(err)
	}
	if !gone {
		t.Fatal("runtime schema left after down")
	}
}

func TestSeatClaimFillAndDrop(t *testing.T) {
	owner := up(t)
	book := postgres.TaskSandboxes{Pool: pgtest.App(t, owner)}
	ctx := context.Background()

	if _, held, err := book.Lookup(ctx, task); err != nil || held {
		t.Fatalf("row before claim = %t %v", held, err)
	}
	if err := book.Claim(ctx, task, 10*time.Minute, hash); err != nil {
		t.Fatal(err)
	}
	if err := book.Claim(ctx, task, 10*time.Minute, hash); !errors.Is(err, runtime.ErrAlreadyHeld) {
		t.Fatalf("second claim = %v", err)
	}
	if id, held, err := book.Lookup(ctx, task); err != nil || !held || id != "" {
		t.Fatalf("pending = %q %t %v", id, held, err)
	}
	var lapse int64
	if err := owner.QueryRow(ctx, `SELECT extract(epoch FROM expires_at - created_at)::bigint FROM runtime.task_sandboxes WHERE task_id = $1`, task).Scan(&lapse); err != nil {
		t.Fatal(err)
	}
	if lapse != 600 {
		t.Fatalf("claim lapses after %d seconds", lapse)
	}

	expires := time.Date(2026, 11, 1, 12, 30, 0, 0, time.UTC)
	if ok, err := book.Fill(ctx, task, "box-1", expires, hash); err != nil || !ok {
		t.Fatalf("fill = %t %v", ok, err)
	}
	if ok, err := book.Fill(ctx, task, "box-2", time.Time{}, hash); err != nil || ok {
		t.Fatalf("fill of a held row = %t %v", ok, err)
	}
	if id, held, err := book.Lookup(ctx, task); err != nil || !held || id != "box-1" {
		t.Fatalf("held = %q %t %v", id, held, err)
	}
	var stored time.Time
	if err := owner.QueryRow(ctx, `SELECT expires_at FROM runtime.task_sandboxes WHERE task_id = $1`, task).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !stored.Equal(expires) {
		t.Fatalf("expires = %v", stored)
	}

	// Dropping a pending id or another sandbox leaves the held row.
	for _, id := range []string{"", "box-2"} {
		if err := book.Drop(ctx, task, id); err != nil {
			t.Fatal(err)
		}
		if _, held, _ := book.Lookup(ctx, task); !held {
			t.Fatalf("drop %q removed the held row", id)
		}
	}
	if err := book.Drop(ctx, task, "box-1"); err != nil {
		t.Fatal(err)
	}
	if _, held, err := book.Lookup(ctx, task); err != nil || held {
		t.Fatalf("row after drop = %t %v", held, err)
	}
	if err := book.Drop(ctx, task, "box-1"); err != nil {
		t.Fatalf("drop of a gone row = %v", err)
	}
}

func TestSeatFillAfterADroppedClaimRecordsNothing(t *testing.T) {
	owner := up(t)
	book := postgres.TaskSandboxes{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	if err := book.Claim(ctx, task, time.Minute, hash); err != nil {
		t.Fatal(err)
	}
	if err := book.Drop(ctx, task, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := book.Fill(ctx, task, "box-1", time.Time{}, hash); err != nil || ok {
		t.Fatalf("fill = %t %v", ok, err)
	}
	if _, held, err := book.Lookup(ctx, task); err != nil || held {
		t.Fatalf("held = %t %v", held, err)
	}
}

// A claim's hash fences Fill and DropClaim: another claim's hash moves nothing.
func TestTaskSandboxHashFence(t *testing.T) {
	owner := up(t)
	book := postgres.TaskSandboxes{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	other := bytes.Repeat([]byte{0x62}, 32)
	if err := book.Claim(ctx, task, time.Minute, hash); err != nil {
		t.Fatal(err)
	}
	if ok, err := book.Fill(ctx, task, "box-1", time.Time{}, other); err != nil || ok {
		t.Fatalf("fill with another hash = %t %v, want false", ok, err)
	}
	if id, held, err := book.Lookup(ctx, task); err != nil || !held || id != "" {
		t.Fatalf("after a foreign fill = %q %t %v, want pending", id, held, err)
	}
	if err := book.DropClaim(ctx, task, other); err != nil {
		t.Fatal(err)
	}
	if _, held, err := book.Lookup(ctx, task); err != nil || !held {
		t.Fatalf("a foreign drop removed the pending row: %t %v", held, err)
	}
	if ok, err := book.Fill(ctx, task, "box-1", time.Time{}, hash); err != nil || !ok {
		t.Fatalf("fill with the claim's hash = %t %v, want true", ok, err)
	}
	if err := book.DropClaim(ctx, task, hash); err != nil {
		t.Fatal(err)
	}
	if id, held, err := book.Lookup(ctx, task); err != nil || !held || id != "box-1" {
		t.Fatalf("DropClaim removed a filled row: %q %t %v", id, held, err)
	}
}

// ready_at is set only through ready_task_sandbox, on the sandbox the row holds.
func TestTaskSandboxReady(t *testing.T) {
	owner := up(t)
	pool := pgtest.App(t, owner)
	book := postgres.TaskSandboxes{Pool: pool}
	ctx := context.Background()
	if err := book.Claim(ctx, task, time.Minute, hash); err != nil {
		t.Fatal(err)
	}
	if ok, err := book.MarkReady(ctx, task, "box-1"); err != nil || ok {
		t.Fatalf("ready on a pending row = %t %v, want false", ok, err)
	}
	if ok, err := book.Fill(ctx, task, "box-1", time.Time{}, hash); err != nil || !ok {
		t.Fatalf("fill = %t %v", ok, err)
	}
	if st, held, err := book.State(ctx, task); err != nil || !held || st != (runtime.TaskSandboxState{SandboxID: "box-1"}) {
		t.Fatalf("state before ready = %+v %t %v", st, held, err)
	}
	if ok, err := book.MarkReady(ctx, task, "box-2"); err != nil || ok {
		t.Fatalf("ready with another sandbox = %t %v, want false", ok, err)
	}
	if ok, err := book.MarkReady(ctx, task, "box-1"); err != nil || !ok {
		t.Fatalf("ready = %t %v, want true", ok, err)
	}
	if st, held, err := book.State(ctx, task); err != nil || !held || st != (runtime.TaskSandboxState{SandboxID: "box-1", Ready: true}) {
		t.Fatalf("state after ready = %+v %t %v", st, held, err)
	}
	_, err := pool.Exec(ctx, `UPDATE runtime.task_sandboxes SET ready_at = now() WHERE task_id = $1`, task)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("upmo_app UPDATE ready_at = %v, want 42501", err)
	}
	var ready bool
	if err := pool.QueryRow(ctx, `SELECT ready_at IS NOT NULL FROM runtime.task_sandboxes WHERE task_id = $1`, task).Scan(&ready); err != nil || !ready {
		t.Fatalf("upmo_app SELECT ready_at = %t %v", ready, err)
	}
}

func TestSeatRefusesABadRow(t *testing.T) {
	owner := up(t)
	book := postgres.TaskSandboxes{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	if err := book.Claim(ctx, "00000000-0000-0000-0000-000000000000", time.Minute, hash); err == nil {
		t.Fatal("claimed a nil task id")
	}
	if err := book.Claim(ctx, task, time.Minute, hash); err != nil {
		t.Fatal(err)
	}
	if _, err := book.Fill(ctx, task, " box-1", time.Time{}, hash); err == nil {
		t.Fatal("filled an untrimmed sandbox id")
	}
}

func TestSeatsReleaseAfterRestart(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	provider := &fakeProvider{}

	before := &runtime.TaskSandboxes{Provider: provider, Store: runtime.NewTaskSandboxStore(pgtest.App(t, owner))}
	if _, err := before.Start(ctx, task, runtime.Spec{Image: "upmo/sandbox:base", Tier: runtime.TierContainer, TTL: time.Minute}); err != nil {
		t.Fatal(err)
	}

	// A new process with a new pool finds the row and releases it.
	after := &runtime.TaskSandboxes{Provider: provider, Store: runtime.NewTaskSandboxStore(pgtest.App(t, owner))}
	if id, ok, err := after.Held(ctx, task); err != nil || !ok || id != "box-1" {
		t.Fatalf("held after restart = %q %t %v", id, ok, err)
	}
	if err := after.Release(ctx, task); err != nil {
		t.Fatal(err)
	}
	if got := provider.destroyedIDs(); !slices.Equal(got, []string{"box-1"}) {
		t.Fatalf("destroyed = %v", got)
	}
	var n int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM runtime.task_sandboxes`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("rows after release = %d", n)
	}
}

func TestSeatsReleaseKeepsTheSeatWhenDestroyFails(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	provider := &fakeProvider{}
	boxes := &runtime.TaskSandboxes{Provider: provider, Store: runtime.NewTaskSandboxStore(pgtest.App(t, owner))}
	if _, err := boxes.Start(ctx, task, runtime.Spec{Image: "upmo/sandbox:base", Tier: runtime.TierContainer, TTL: time.Minute}); err != nil {
		t.Fatal(err)
	}
	provider.fail(errors.New("sandboxd down"))
	if err := boxes.Release(ctx, task); err == nil {
		t.Fatal("release hid the destroy failure")
	}
	if _, ok, err := boxes.Held(ctx, task); err != nil || !ok {
		t.Fatalf("binding forgotten after a failed destroy: %v", err)
	}
	provider.fail(runtime.ErrNotFound)
	if err := boxes.Release(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := boxes.Held(ctx, task); err != nil || ok {
		t.Fatalf("binding kept after sandboxd lost the sandbox: %v", err)
	}
}

// Start chooses the proxy secret: the row upmo_app inserts holds the SHA-256
// of the exact secret Create received, and a second Start picks a new one.
// A stale row is one that never became ready and is past its expiry.
func TestTaskSandboxDropStale(t *testing.T) {
	owner := up(t)
	book := postgres.TaskSandboxes{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	expire := func() {
		t.Helper()
		if _, err := owner.Exec(ctx, `UPDATE runtime.task_sandboxes SET expires_at = now() - interval '1 minute' WHERE task_id = $1`, task); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name          string
		fill, ready   bool
		expired, drop bool
		id            string
	}{
		{name: "expired pending", expired: true, drop: true},
		{name: "expired filled, not ready", fill: true, expired: true, drop: true, id: "box-1"},
		{name: "expired ready", fill: true, ready: true, expired: true},
		{name: "pending, not expired"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := owner.Exec(ctx, `DELETE FROM runtime.task_sandboxes`); err != nil {
				t.Fatal(err)
			}
			if err := book.Claim(ctx, task, time.Minute, hash); err != nil {
				t.Fatal(err)
			}
			if c.fill {
				if ok, err := book.Fill(ctx, task, "box-1", time.Time{}, hash); err != nil || !ok {
					t.Fatalf("fill = %t %v", ok, err)
				}
			}
			if c.ready {
				if ok, err := book.MarkReady(ctx, task, "box-1"); err != nil || !ok {
					t.Fatalf("ready = %t %v", ok, err)
				}
			}
			if c.expired {
				expire()
			}
			id, dropped, err := book.DropStale(ctx, task)
			if err != nil || dropped != c.drop || id != c.id {
				t.Fatalf("DropStale = %q %t %v, want %q %t", id, dropped, err, c.id, c.drop)
			}
			if _, held, err := book.Lookup(ctx, task); err != nil || held == c.drop {
				t.Fatalf("row held = %t %v after DropStale %t", held, err, c.drop)
			}
		})
	}
}

// A Start whose claim a Release dropped can neither fill nor drop the next
// claim's row.
func TestStartFencedByClaimHash(t *testing.T) {
	spec := runtime.Spec{Image: "upmo/sandbox:base", Tier: runtime.TierContainer, TTL: time.Minute}
	type started struct {
		box runtime.Sandbox
		err error
	}
	setup := func(t *testing.T) (*gatedProvider, *postgres.TaskSandboxes, chan started, chan started) {
		t.Helper()
		owner := up(t)
		ctx := context.Background()
		provider := &gatedProvider{fakeProvider: &fakeProvider{}, entered: make(chan struct{}), gate: []chan createAnswer{make(chan createAnswer), make(chan createAnswer)}}
		book := &postgres.TaskSandboxes{Pool: pgtest.App(t, owner)}
		boxes := &runtime.TaskSandboxes{Provider: provider, Store: book}
		a, b := make(chan started, 1), make(chan started, 1)
		go func() {
			box, err := boxes.Start(ctx, task, spec)
			a <- started{box, err}
		}()
		<-provider.entered
		if err := boxes.Release(ctx, task); err != nil {
			t.Fatal(err)
		}
		go func() {
			box, err := boxes.Start(ctx, task, spec)
			b <- started{box, err}
		}()
		<-provider.entered
		return provider, book, a, b
	}

	t.Run("late create", func(t *testing.T) {
		provider, book, a, b := setup(t)
		provider.gate[0] <- createAnswer{id: "box-1"}
		if got := <-a; !errors.Is(got.err, runtime.ErrReleased) {
			t.Fatalf("A = %+v, want ErrReleased", got)
		}
		if got := provider.destroyedIDs(); !slices.Equal(got, []string{"box-1"}) {
			t.Fatalf("destroyed = %v, want [box-1]", got)
		}
		if id, held, err := book.Lookup(context.Background(), task); err != nil || !held || id != "" {
			t.Fatalf("B's row after A's fill = %q %t %v, want pending", id, held, err)
		}
		provider.gate[1] <- createAnswer{id: "box-2"}
		if got := <-b; got.err != nil || got.box.ID != "box-2" {
			t.Fatalf("B = %+v, want box-2", got)
		}
		if id, held, err := book.Lookup(context.Background(), task); err != nil || !held || id != "box-2" {
			t.Fatalf("row = %q %t %v, want box-2", id, held, err)
		}
	})
	t.Run("failed create", func(t *testing.T) {
		provider, book, a, b := setup(t)
		provider.gate[0] <- createAnswer{err: errors.New("create failed")}
		if got := <-a; got.err == nil {
			t.Fatal("A succeeded, want its Create error")
		}
		if id, held, err := book.Lookup(context.Background(), task); err != nil || !held || id != "" {
			t.Fatalf("B's row after A's failure = %q %t %v, want pending", id, held, err)
		}
		provider.gate[1] <- createAnswer{id: "box-2"}
		if got := <-b; got.err != nil || got.box.ID != "box-2" {
			t.Fatalf("B = %+v, want box-2", got)
		}
	})
}

// A slow creator whose row went stale, and was taken over by another
// process, cleans up only its own sandbox when its phases fail late: the
// new row and sandbox stay, and its done is not called.
func TestFailedProvisionDropsOnlyItsOwnSandbox(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	classes := []runtime.Class{runtime.ClassShell}
	provider := &phaseProvider{fakeProvider: &fakeProvider{}, entered: make(chan struct{}), gate: make(chan struct{})}
	a := &runtime.TaskSandboxes{Provider: provider, Store: runtime.NewTaskSandboxStore(pgtest.App(t, owner))}
	b := &runtime.TaskSandboxes{Provider: provider, Store: runtime.NewTaskSandboxStore(pgtest.App(t, owner))}
	settled := make(chan error, 1)
	if _, err := a.Provision(ctx, task, "", classes, func(_ context.Context, err error) error {
		settled <- err
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-provider.entered

	// A looks gone: its row never became ready and is past its expiry.
	if _, err := owner.Exec(ctx, `UPDATE runtime.task_sandboxes SET expires_at = now() - interval '1 minute' WHERE task_id = $1`, task); err != nil {
		t.Fatal(err)
	}
	if err := b.DropStale(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Provision(ctx, task, "", classes, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	want := runtime.TaskSandboxState{SandboxID: "box-2", Ready: true}
	if st, held, err := b.State(ctx, task); err != nil || !held || st != want {
		t.Fatalf("B's row = %+v %t %v, want %+v", st, held, err, want)
	}

	// A's phase now fails.
	close(provider.gate)
	if err := a.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-settled:
		t.Fatalf("A's done ran with %v, want not called", err)
	default:
	}
	if st, held, err := b.State(ctx, task); err != nil || !held || st != want {
		t.Fatalf("B's row after A failed = %+v %t %v, want %+v", st, held, err, want)
	}
	// B's DropStale destroyed box-1, then A destroyed it again; box-2 lives.
	if got := provider.destroyedIDs(); !slices.Equal(got, []string{"box-1", "box-1"}) {
		t.Fatalf("destroyed = %v, want [box-1 box-1]", got)
	}
}

// phaseProvider creates box-1, box-2, ... and runs the provisioning phases
// in memory. Exec on box-1 signals entered, waits for gate, then fails.
type phaseProvider struct {
	*fakeProvider
	entered chan struct{}
	gate    chan struct{}
	once    sync.Once
	n       int
	files   map[string][]byte
}

func (p *phaseProvider) Create(_ context.Context, spec runtime.Spec) (runtime.Sandbox, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n++
	return runtime.Sandbox{ID: fmt.Sprintf("box-%d", p.n), Tier: spec.Tier, Expires: time.Now().Add(spec.TTL)}, nil
}

func (p *phaseProvider) Exec(_ context.Context, id string, _ runtime.Command, _ func(runtime.Output) error) (runtime.Exit, error) {
	if id != "box-1" {
		return runtime.Exit{}, nil
	}
	p.once.Do(func() { close(p.entered) })
	<-p.gate
	return runtime.Exit{}, errors.New("toolchain down")
}

func (p *phaseProvider) WriteFile(_ context.Context, id, path string, data []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.files == nil {
		p.files = map[string][]byte{}
	}
	p.files[id+":"+path] = slices.Clone(data)
	return nil
}

func (p *phaseProvider) ReadFile(_ context.Context, id, path string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.files[id+":"+path]), nil
}

func TestStartStoresTheHashOfTheSecretCreateSent(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	provider := &fakeProvider{}
	boxes := &runtime.TaskSandboxes{Provider: provider, Store: runtime.NewTaskSandboxStore(pgtest.App(t, owner))}
	stored := func() []byte {
		t.Helper()
		var h []byte
		if err := owner.QueryRow(ctx, `SELECT proxy_secret_hash FROM runtime.task_sandboxes WHERE task_id = $1`, task).Scan(&h); err != nil {
			t.Fatal(err)
		}
		return h
	}
	spec := runtime.Spec{Image: "upmo/sandbox:base", Tier: runtime.TierContainer, TTL: time.Minute, ProxySecret: bytes.Repeat([]byte{0x7a}, 32)}
	if _, err := boxes.Start(ctx, task, spec); err != nil {
		t.Fatal(err)
	}
	first := stored()
	provider.mu.Lock()
	sent := slices.Clone(provider.secrets)
	provider.mu.Unlock()
	if len(sent) != 1 || len(sent[0]) != 32 {
		t.Fatalf("secrets sent = %x, want one of 32 bytes", sent)
	}
	if bytes.Equal(sent[0], spec.ProxySecret) {
		t.Fatal("Start sent the caller's secret, want its own")
	}
	if sum := sha256.Sum256(sent[0]); !bytes.Equal(first, sum[:]) {
		t.Fatalf("stored hash = %x, want SHA-256 of the sent secret %x", first, sum)
	}
	if err := boxes.Release(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := boxes.Start(ctx, task, spec); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	second := slices.Clone(provider.secrets[1])
	provider.mu.Unlock()
	if bytes.Equal(second, sent[0]) {
		t.Fatal("second Start reused the secret")
	}
	if sum := sha256.Sum256(second); !bytes.Equal(stored(), sum[:]) {
		t.Fatalf("second stored hash = %x, want %x", stored(), sum)
	}
}

// up migrates identity first, because it creates upmo_app, then runtime.
func up(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := pgtest.New(t)
	ctx := context.Background()
	if err := migrate.Up(ctx, pool, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, pool, runtime.Schema, runtime.Migrations()); err != nil {
		t.Fatal(err)
	}
	return pool
}

// fakeProvider creates "box-1" and records Destroy.
type fakeProvider struct {
	mu         sync.Mutex
	destroyed  []string
	destroyErr error
	secrets    [][]byte
}

var _ runtime.SandboxProvider = (*fakeProvider)(nil)

func (f *fakeProvider) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.destroyErr = err
}

func (f *fakeProvider) destroyedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.destroyed)
}

func (f *fakeProvider) Create(_ context.Context, spec runtime.Spec) (runtime.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secrets = append(f.secrets, slices.Clone(spec.ProxySecret))
	return runtime.Sandbox{ID: "box-1", Tier: spec.Tier, Expires: time.Now().Add(spec.TTL)}, nil
}

// gatedProvider holds the nth Create until the test answers gate[n], after
// signalling entered.
type gatedProvider struct {
	*fakeProvider
	entered chan struct{}
	gate    []chan createAnswer
	n       int
}

type createAnswer struct {
	id  string
	err error
}

func (g *gatedProvider) Create(_ context.Context, spec runtime.Spec) (runtime.Sandbox, error) {
	g.mu.Lock()
	answer := g.gate[g.n]
	g.n++
	g.mu.Unlock()
	g.entered <- struct{}{}
	a := <-answer
	if a.err != nil {
		return runtime.Sandbox{}, a.err
	}
	return runtime.Sandbox{ID: a.id, Tier: spec.Tier, Expires: time.Now().Add(spec.TTL)}, nil
}

func (f *fakeProvider) Destroy(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.destroyErr != nil {
		return f.destroyErr
	}
	f.destroyed = append(f.destroyed, id)
	return nil
}

func (f *fakeProvider) Exec(context.Context, string, runtime.Command, func(runtime.Output) error) (runtime.Exit, error) {
	return runtime.Exit{}, runtime.ErrUnsupported
}

func (f *fakeProvider) PTY(context.Context, string, runtime.Size) (io.ReadWriteCloser, error) {
	return nil, runtime.ErrUnsupported
}

func (f *fakeProvider) ReadFile(context.Context, string, string) ([]byte, error) {
	return nil, runtime.ErrUnsupported
}

func (f *fakeProvider) WriteFile(context.Context, string, string, []byte) error {
	return runtime.ErrUnsupported
}

func (f *fakeProvider) Expose(context.Context, string, int) (runtime.Endpoint, error) {
	return runtime.Endpoint{}, runtime.ErrUnsupported
}

func (f *fakeProvider) Pause(context.Context, string) error { return runtime.ErrUnsupported }

func (f *fakeProvider) StartEditor(context.Context, string, string) (runtime.Endpoint, error) {
	return runtime.Endpoint{}, runtime.ErrUnsupported
}

func (f *fakeProvider) StopEditor(context.Context, string) error { return runtime.ErrUnsupported }

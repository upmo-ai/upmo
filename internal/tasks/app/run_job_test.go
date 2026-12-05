package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/riverqueue/river"
)

type stubTaskRunner struct {
	err error
}

func (s stubTaskRunner) RunTaskTurn(context.Context, *river.Job[RunJobArgs]) error {
	return s.err
}

func TestSnoozeDelaySchedule(t *testing.T) {
	cases := []struct {
		n    int
		want time.Duration
	}{
		{n: 0, want: 30 * time.Second},
		{n: 1, want: 30 * time.Second},
		{n: 2, want: time.Minute},
		{n: 3, want: 2 * time.Minute},
		{n: 4, want: 4 * time.Minute},
		{n: 5, want: 8 * time.Minute},
		{n: 6, want: 15 * time.Minute},
		{n: 64, want: 15 * time.Minute},
		{n: 1 << 30, want: 15 * time.Minute},
	}
	for _, tc := range cases {
		if got := SnoozeDelay(tc.n); got != tc.want {
			t.Fatalf("SnoozeDelay(%d) = %v, want %v", tc.n, got, tc.want)
		}
	}
}

func TestRunWorkerConvertsPlainErrorToSnooze(t *testing.T) {
	ctx := context.Background()
	job := &river.Job[RunJobArgs]{Args: RunJobArgs{TaskID: "t1", RunID: "r1", Seq: 1, UserID: "u1"}}

	t.Run("plain error becomes 30s snooze", func(t *testing.T) {
		w := &runWorker{runner: stubTaskRunner{err: errors.New("boom")}}
		err := w.Work(ctx, job)
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != SnoozeBase {
			t.Fatalf("Work(plain err) = %v, want JobSnooze(%v)", err, SnoozeBase)
		}
	})

	t.Run("JobSnooze passes through unchanged", func(t *testing.T) {
		w := &runWorker{runner: stubTaskRunner{err: river.JobSnooze(2 * time.Minute)}}
		err := w.Work(ctx, job)
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != 2*time.Minute {
			t.Fatalf("Work(JobSnooze) = %v, want 2m snooze", err)
		}
	})

	t.Run("JobCancel passes through unchanged", func(t *testing.T) {
		w := &runWorker{runner: stubTaskRunner{err: river.JobCancel(ErrNotRunnable)}}
		err := w.Work(ctx, job)
		var cancel *river.JobCancelError
		if !errors.As(err, &cancel) || !errors.Is(err, ErrNotRunnable) {
			t.Fatalf("Work(JobCancel) = %v, want JobCancel(ErrNotRunnable)", err)
		}
	})

	t.Run("nil passes through", func(t *testing.T) {
		w := &runWorker{runner: stubTaskRunner{err: nil}}
		if err := w.Work(ctx, job); err != nil {
			t.Fatalf("Work(nil) = %v, want nil", err)
		}
	})
}

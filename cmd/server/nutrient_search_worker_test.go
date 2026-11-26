package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestNutrientSearchWorkerDrainsReadyJobsAndWaits(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "empty queue"},
		{name: "transient error", err: errors.New("synthetic database error")},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			attempts := make(chan int)
			workerDone := make(chan struct{})
			attempt := 0
			go func() {
				defer close(workerDone)
				runNutrientSearchWorker(ctx, func(ctx context.Context) (bool, error) {
					attempt++
					select {
					case attempts <- attempt:
					case <-ctx.Done():
						return false, ctx.Err()
					}
					if attempt <= 2 {
						return true, nil
					}
					return false, test.err
				}, time.Hour)
			}()

			deadline := time.NewTimer(2 * time.Second)
			defer deadline.Stop()
			for want := range 3 {
				select {
				case got := <-attempts:
					if got != want+1 {
						t.Fatalf("attempt = %d, want %d", got, want+1)
					}
				case <-deadline.C:
					t.Fatal("worker waited before processing ready work")
				}
			}
			select {
			case <-attempts:
				t.Fatal("worker attempted the next job without waiting")
			case <-time.After(20 * time.Millisecond):
			}
			cancel()
			select {
			case <-workerDone:
			case <-deadline.C:
				t.Fatal("worker did not exit while waiting for a retry")
			}
		})
	}
}

func TestNutrientSearchWorkerCancelsInFlightJob(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	jobDone := make(chan struct{})
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		runNutrientSearchWorker(ctx, func(jobCtx context.Context) (bool, error) {
			close(started)
			<-jobCtx.Done()
			close(jobDone)
			return false, jobCtx.Err()
		}, time.Hour)
	}()

	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	select {
	case <-started:
	case <-deadline.C:
		t.Fatal("worker did not start the job")
	}
	cancel()
	select {
	case <-workerDone:
	case <-deadline.C:
		t.Fatal("worker did not exit while processing a job")
	}
	select {
	case <-jobDone:
	default:
		t.Fatal("worker exited before the active job completed")
	}
}

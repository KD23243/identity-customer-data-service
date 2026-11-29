/*
 * Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
 *
 * Choreo Labs licenses this file to you under the Apache License,
 * Version 2.0 (the "License"); you may not use this file except
 * in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

package workers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wso2/identity-customer-data-service/internal/system/log"
)

// freshIndexJobs gives the test an index-job lifecycle of its own, so a test that stops it does
// not stop the jobs of another test.
func freshIndexJobs(t *testing.T) {
	t.Helper()
	_ = log.Init("ERROR")
	reset := func() {
		indexJobs.mu.Lock()
		indexJobs.lifecycle = nil
		indexJobs.mu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// Test_start_countsTheJobBeforeItReturns stops the worker right after start returns. The job
// must already count as active, so the stop waits for it instead of closing under it.
func Test_start_countsTheJobBeforeItReturns(t *testing.T) {
	lifecycle := newJobLifecycle()
	release := make(chan struct{})
	finished := make(chan struct{})

	if err := lifecycle.start("test job", func(context.Context) {
		<-release
		close(finished)
	}); err != nil {
		t.Fatalf("start: %v", err)
	}

	stopped := make(chan error, 1)
	go func() { stopped <- lifecycle.stop(context.Background(), func(context.Context) error { return nil }) }()

	select {
	case err := <-stopped:
		t.Fatalf("the stop returned while the job was still at work: %v", err)
	case <-time.After(settleDelay):
	}

	close(release)
	if err := <-stopped; err != nil {
		t.Fatalf("expected a clean stop, got %v", err)
	}
	select {
	case <-finished:
	default:
		t.Fatal("the stop returned before the job finished")
	}
}

// Test_start_runsTheJobUnderTheWorkerContext checks that a started job gets the worker's
// context, which ends only when the worker stops.
func Test_start_runsTheJobUnderTheWorkerContext(t *testing.T) {
	lifecycle := newJobLifecycle()
	got := make(chan context.Context, 1)

	if err := lifecycle.start("test job", func(ctx context.Context) { got <- ctx }); err != nil {
		t.Fatalf("start: %v", err)
	}
	ctx := <-got
	if ctx.Err() != nil {
		t.Fatalf("the job context ended before the worker stopped: %v", ctx.Err())
	}
	if err := lifecycle.stop(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if ctx.Err() == nil {
		t.Error("the job context is still live after the worker stopped")
	}
}

// Test_start_refusesAJobAfterTheWorkerStops covers a rule change that arrives during shutdown.
func Test_start_refusesAJobAfterTheWorkerStops(t *testing.T) {
	lifecycle := newJobLifecycle()
	if err := lifecycle.stop(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("stop: %v", err)
	}

	ran := make(chan struct{}, 1)
	err := lifecycle.start("test job", func(context.Context) { ran <- struct{}{} })

	if !errors.Is(err, ErrWorkerStopping) {
		t.Fatalf("expected ErrWorkerStopping, got %v", err)
	}
	select {
	case <-ran:
		t.Fatal("a refused job ran")
	case <-time.After(settleDelay):
	}
}

// Test_start_releasesAJobThatPanics checks that a panicking job is recovered and still counts
// as finished; otherwise the stop would wait for it until the deadline.
func Test_start_releasesAJobThatPanics(t *testing.T) {
	_ = log.Init("ERROR")
	lifecycle := newJobLifecycle()

	if err := lifecycle.start("panicking job", func(context.Context) { panic("boom") }); err != nil {
		t.Fatalf("start: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := lifecycle.stop(ctx, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("expected a clean stop after the panic, got %v", err)
	}
}

// Test_StopIndexJobs_cancelsARunningJobAtTheDeadline covers a backfill that is still scanning
// when the shutdown deadline passes: the stop reports it and the job's context ends.
func Test_StopIndexJobs_cancelsARunningJobAtTheDeadline(t *testing.T) {
	freshIndexJobs(t)
	jobEnded := make(chan error, 1)

	if !RunIndexJob("test backfill", func(ctx context.Context) {
		<-ctx.Done()
		jobEnded <- ctx.Err()
	}) {
		t.Fatal("RunIndexJob refused a job before shutdown")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*settleDelay)
	defer cancel()
	err := StopIndexJobs(ctx)

	if !errors.Is(err, ErrShutdownIncomplete) {
		t.Fatalf("expected ErrShutdownIncomplete, got %v", err)
	}
	select {
	case jobErr := <-jobEnded:
		if !errors.Is(jobErr, context.Canceled) {
			t.Errorf("expected the job context to be cancelled, got %v", jobErr)
		}
	case <-time.After(time.Second):
		t.Fatal("the job context did not end at the deadline")
	}
}

// Test_RunIndexJob_refusesAJobAfterStopIndexJobs covers a rule change that arrives after the
// index jobs stopped: the job does not run and the caller is told.
func Test_RunIndexJob_refusesAJobAfterStopIndexJobs(t *testing.T) {
	freshIndexJobs(t)
	if err := StopIndexJobs(context.Background()); err != nil {
		t.Fatalf("StopIndexJobs: %v", err)
	}

	ran := make(chan struct{}, 1)
	if RunIndexJob("test backfill", func(context.Context) { ran <- struct{}{} }) {
		t.Fatal("RunIndexJob reported a start after the index jobs stopped")
	}
	select {
	case <-ran:
		t.Fatal("a refused job ran")
	case <-time.After(settleDelay):
	}
}

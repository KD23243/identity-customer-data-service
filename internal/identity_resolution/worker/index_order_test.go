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

package worker

import (
	"context"
	"sync"
	"testing"
	"time"
)

// settle is how long a check waits before it concludes that a job has not started.
const settle = 50 * time.Millisecond

// fakeIndexRunner runs index jobs on plain goroutines under a context the test ends, and can
// refuse them as a stopping server does.
type fakeIndexRunner struct {
	ctx     context.Context
	refuse  bool
	running sync.WaitGroup
}

func useFakeIndexRunner(t *testing.T, ctx context.Context) *fakeIndexRunner {
	t.Helper()
	runner := &fakeIndexRunner{ctx: ctx}
	original := runIndexJob
	runIndexJob = func(_ string, work func(ctx context.Context)) bool {
		if runner.refuse {
			return false
		}
		runner.running.Add(1)
		go func() {
			defer runner.running.Done()
			work(runner.ctx)
		}()
		return true
	}
	t.Cleanup(func() {
		runner.running.Wait()
		runIndexJob = original
	})
	return runner
}

func pendingIndexJobs() int {
	indexOrder.mu.Lock()
	defer indexOrder.mu.Unlock()
	return len(indexOrder.last)
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func notYet(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s happened too early", what)
	case <-time.After(settle):
	}
}

// Test_scheduleIndexJob_runsTheJobsOfOneAttributeInOrder switches a rule off and at once on
// again: the backfill must not start before the removal has finished, or the removal could
// delete the keys the backfill wrote.
func Test_scheduleIndexJob_runsTheJobsOfOneAttributeInOrder(t *testing.T) {
	useFakeIndexRunner(t, context.Background())
	releaseFirst := make(chan struct{})
	firstStarted, secondStarted := make(chan struct{}), make(chan struct{})

	scheduleIndexJob("removal", "org-1", "traits.email", func(context.Context) {
		close(firstStarted)
		<-releaseFirst
	})
	scheduleIndexJob("backfill", "org-1", "traits.email", func(context.Context) { close(secondStarted) })

	waitFor(t, firstStarted, "the first job to start")
	notYet(t, secondStarted, "the second job starting while the first was running")
	close(releaseFirst)
	waitFor(t, secondStarted, "the second job to start after the first finished")

	deadline := time.Now().Add(time.Second)
	for pendingIndexJobs() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := pendingIndexJobs(); n != 0 {
		t.Errorf("expected no pending index jobs, %d remain", n)
	}
}

// Test_scheduleIndexJob_runsOtherAttributesSideBySide checks that the ordering is per
// attribute: a long backfill of one rule does not hold up the index jobs of another.
func Test_scheduleIndexJob_runsOtherAttributesSideBySide(t *testing.T) {
	useFakeIndexRunner(t, context.Background())
	release := make(chan struct{})
	otherStarted := make(chan struct{})

	scheduleIndexJob("backfill", "org-1", "traits.email", func(context.Context) { <-release })
	scheduleIndexJob("backfill", "org-1", "traits.phone", func(context.Context) { close(otherStarted) })
	scheduleIndexJob("backfill", "org-2", "traits.email", func(context.Context) {})

	waitFor(t, otherStarted, "the job of another attribute to start")
	close(release)
}

// Test_scheduleIndexJob_dropsAWaitingJobAtShutdown ends the job context while a job still waits
// for the one before it: the waiting job must give up without running.
func Test_scheduleIndexJob_dropsAWaitingJobAtShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	useFakeIndexRunner(t, ctx)
	firstStarted := make(chan struct{})
	secondRan := make(chan struct{})

	scheduleIndexJob("backfill", "org-1", "traits.email", func(ctx context.Context) {
		close(firstStarted)
		<-ctx.Done()
	})
	scheduleIndexJob("removal", "org-1", "traits.email", func(context.Context) { close(secondRan) })
	waitFor(t, firstStarted, "the first job to start")

	cancel()

	notYet(t, secondRan, "the waiting job running after the shutdown")
	if n := pendingIndexJobs(); n != 0 {
		t.Errorf("expected no pending index jobs after the shutdown, %d remain", n)
	}
}

// Test_scheduleIndexJob_releasesARefusedJob covers a rule change during shutdown: the job is
// refused, and it must not stay in the order as a job that later ones would wait for.
func Test_scheduleIndexJob_releasesARefusedJob(t *testing.T) {
	runner := useFakeIndexRunner(t, context.Background())
	runner.refuse = true
	ran := make(chan struct{})

	scheduleIndexJob("backfill", "org-1", "traits.email", func(context.Context) { close(ran) })

	notYet(t, ran, "a refused job running")
	if n := pendingIndexJobs(); n != 0 {
		t.Errorf("expected the refused job to leave the order, %d remain", n)
	}

	runner.refuse = false
	next := make(chan struct{})
	scheduleIndexJob("backfill", "org-1", "traits.email", func(context.Context) { close(next) })
	waitFor(t, next, "a later job of the same attribute to run")
}

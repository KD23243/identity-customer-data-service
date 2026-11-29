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
	"fmt"
	"sync"

	"github.com/wso2/identity-customer-data-service/internal/system/log"
)

// The index jobs are the background work a unification rule change starts: indexing the
// existing profiles for a rule that becomes active, and removing the index of a rule that
// stops being active. The API answers as soon as the rule is stored, so these jobs outlive
// the request that started them.
//
// They run under the context of this worker, never under the request's. The context of a
// request ends when its handler returns, which cancelled every job at its first query. It
// also carries the request's values, such as a transaction a store would join; a job that
// outlives the request must not see them. Shutdown waits for the jobs that are running and
// cancels them when its deadline passes, as it does for the jobs of the queue workers.
var indexJobs struct {
	mu        sync.Mutex
	lifecycle *jobLifecycle
}

// indexLifecycle returns the lifecycle of the index jobs, creating it on first use.
func indexLifecycle() *jobLifecycle {
	indexJobs.mu.Lock()
	defer indexJobs.mu.Unlock()

	if indexJobs.lifecycle == nil {
		indexJobs.lifecycle = newJobLifecycle()
	}
	return indexJobs.lifecycle
}

// RunIndexJob runs work on a goroutine of its own under the context of the index jobs, and
// reports whether it started. name says what the job is in the logs. Once shutdown has begun
// the job does not run, and a warning says so.
func RunIndexJob(name string, work func(ctx context.Context)) bool {
	if err := indexLifecycle().start(name, work); err != nil {
		log.GetLogger().Warn(fmt.Sprintf("The %s did not run because the server is stopping.", name))
		return false
	}
	return true
}

// StopIndexJobs stops the index jobs: no further job starts, and the jobs that are running
// finish. When ctx expires first, it cancels them and returns ErrShutdownIncomplete.
func StopIndexJobs(ctx context.Context) error {
	return indexLifecycle().stop(ctx, func(context.Context) error { return nil })
}

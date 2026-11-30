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

package cli

import (
	"fmt"
	"net"
	"net/rpc"
	"net/rpc/jsonrpc"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// Delve, headless, keeps running after the program it debugs has exited, and ignores Ctrl+C. So
// cdd runs it as a child and stops it: when CDD has exited, and when this process is told to stop.
const (
	// delvePoll is how often cdd asks Delve whether CDD has exited.
	delvePoll = 500 * time.Millisecond
	// delveStopGrace is how long a stop waits for CDD to exit on its own. A terminal's Ctrl+C
	// reaches CDD too, which shuts down gracefully unless it is paused at a breakpoint.
	delveStopGrace = 5 * time.Second
	// delveKillWait is how long Delve has to exit once asked, before it is killed.
	delveKillWait = 3 * time.Second
	// delveCallTimeout bounds each call to Delve's API. Delve can hold a call while another client
	// has CDD paused, and a held call must not keep cdd from handling Ctrl+C.
	delveCallTimeout = time.Second
)

// runDelve runs Delve until it exits, and returns an error when CDD exited with a failure.
func runDelve(dlv string, args []string, listen string) error {
	// #nosec G204 -- dlv is resolved from PATH or the pack, and the arguments are built here.
	cmd := exec.Command(dlv, args...)
	// No standard input: given the terminal, the debugger hands the terminal to CDD, and Ctrl+C then
	// reaches neither cdd nor Delve.
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr

	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("could not start Delve: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	poll := time.NewTicker(delvePoll)
	defer poll.Stop()
	var grace <-chan time.Time
	var exitErr error
	stopping := false
	stop := func() {
		if !stopping {
			stopping = true
			stopDelve(cmd, listen)
		}
	}

	for {
		select {
		case <-done:
			return exitErr
		case sig := <-signals:
			if sig == syscall.SIGHUP {
				stop() // the terminal is gone
				continue
			}
			if grace == nil {
				grace = time.After(delveStopGrace)
				continue
			}
			stop() // a second Ctrl+C does not wait
		case <-grace:
			stop()
		case <-poll.C:
			if exited, status := programExited(listen); exited {
				if status != 0 && grace == nil {
					exitErr = fmt.Errorf("CDD exited with status %d under Delve; the log above says why", status)
				}
				stop()
			}
		}
	}
}

// delveState is the part of Delve's state that cdd reads.
type delveState struct {
	State struct {
		Exited     bool `json:"exited"`
		ExitStatus int  `json:"exitStatus"`
	}
}

// programExited asks Delve, over its JSON-RPC API, whether CDD has exited.
func programExited(listen string) (bool, int) {
	client, err := dialDelve(listen)
	if err != nil {
		return false, 0
	}
	defer func() { _ = client.Close() }()

	var reply delveState
	err = client.Call("RPCServer.State", map[string]bool{"NonBlocking": true}, &reply)
	if err == nil {
		return reply.State.Exited, reply.State.ExitStatus
	}
	// Delve reports an exited program as an error: "Process <pid> has exited with status <n>".
	var pid, status int
	if _, scanErr := fmt.Sscanf(err.Error(), "Process %d has exited with status %d", &pid, &status); scanErr == nil {
		return true, status
	}
	return false, 0
}

// stopDelve asks Delve to kill CDD and exit, and kills Delve if it does not.
func stopDelve(cmd *exec.Cmd, listen string) {
	if client, err := dialDelve(listen); err == nil {
		go func() {
			defer func() { _ = client.Close() }()
			_ = client.Call("RPCServer.Detach", map[string]bool{"Kill": true}, &struct{}{})
		}()
	}
	time.AfterFunc(delveKillWait, func() { _ = cmd.Process.Kill() })
}

// dialDelve connects to Delve's API for one call, which must finish within delveCallTimeout.
func dialDelve(listen string) (*rpc.Client, error) {
	conn, err := net.DialTimeout("tcp", listen, delveCallTimeout)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(delveCallTimeout)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return jsonrpc.NewClient(conn), nil
}

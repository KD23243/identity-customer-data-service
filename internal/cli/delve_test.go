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
	"net"
	"reflect"
	"strings"
	"testing"
)

// parseStart parses start's options as runStart does.
func parseStart(t *testing.T, args ...string) (*debugOption, []string, error) {
	t.Helper()
	var debug debugOption
	flags := newFlagSet("start")
	flags.Var(&debug, "debug", "")
	err := parse(flags, joinDebugPort(args))
	if err != nil {
		return nil, nil, err
	}
	return &debug, forwardedStartArgs(flags), nil
}

func TestDebugTakesAnOptionalPort(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		on      bool
		port    int
		forward []string
	}{
		{nil, false, 0, []string{"start"}},
		{[]string{"--debug"}, true, 0, []string{"start", "--debug"}},
		{[]string{"-debug"}, true, 0, []string{"start", "--debug"}},
		{[]string{"--debug=false"}, false, 0, []string{"start"}},
		{[]string{"--debug", "2345"}, true, 2345, []string{"start", "--debug"}},
		{[]string{"--debug=2345"}, true, 2345, []string{"start", "--debug"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			debug, forward, err := parseStart(t, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			if debug.on != tc.on || debug.port != tc.port {
				t.Fatalf("on=%v port=%d, want on=%v port=%d", debug.on, debug.port, tc.on, tc.port)
			}
			if !reflect.DeepEqual(forward, tc.forward) {
				t.Fatalf("Delve would run %q, want %q", forward, tc.forward)
			}
		})
	}
}

func TestDebugRefusesWhatIsNotAPort(t *testing.T) {
	for _, args := range [][]string{{"--debug", "70000"}, {"--debug=70000"}, {"--debug=x"}, {"--debug", "x"}} {
		if _, _, err := parseStart(t, args...); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
}

func TestDelveListensOnLoopbackAndRunsStart(t *testing.T) {
	got := delveArgs("/opt/cdd/bin/cdd", "127.0.0.1:2345", []string{"start", "--debug"})
	want := []string{"exec", "/opt/cdd/bin/cdd", "--headless", "--listen=127.0.0.1:2345", "--api-version=2",
		"--accept-multiclient", "--continue", "--", "start", "--debug"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("delve args %q, want %q", got, want)
	}
}

func TestStartUnderDelveRefusesBeforeRunningAnything(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	heldPort := held.Addr().(*net.TCPAddr).Port

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freePort := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()

	t.Setenv("PATH", t.TempDir()) // no dlv

	for _, tc := range []struct {
		name string
		port int
		want string
	}{
		{"port taken", heldPort, "already listening"},
		{"no Delve", freePort, "dlv is not on PATH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := startUnderDelve(newFlagSet("start"), tc.port)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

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
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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

func TestStartUnderDelveRefusesATakenPort(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()

	err = startUnderDelve(newFlagSet("start"), t.TempDir(), held.Addr().(*net.TCPAddr).Port)
	if err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Fatalf("got %v, want an error about the port", err)
	}
}

// writeTool puts an executable shell script on a directory, standing in for a real tool.
func writeTool(t *testing.T, dir, name, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in tools are shell scripts")
	}
	tool := filepath.Join(dir, name)
	// #nosec G306 -- an executable in the test's own directory.
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return tool
}

func TestResolveDelvePrefersPath(t *testing.T) {
	bin := t.TempDir()
	want := writeTool(t, bin, "dlv", "")
	t.Setenv("PATH", bin)

	got, err := resolveDelve(t.TempDir(), 2345)
	if err != nil || got != want {
		t.Fatalf("got %q, %v, want %q", got, err, want)
	}
}

func TestResolveDelveReusesTheOneInstalledInThePack(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "tools"), 0o750); err != nil {
		t.Fatal(err)
	}
	want := writeTool(t, filepath.Join(home, "tools"), "dlv", "")
	t.Setenv("PATH", t.TempDir()) // neither dlv nor go

	got, err := resolveDelve(home, 2345)
	if err != nil || got != want {
		t.Fatalf("got %q, %v, want %q", got, err, want)
	}
}

func TestResolveDelveInstallsThePinnedVersionWithGo(t *testing.T) {
	home := t.TempDir()
	bin := t.TempDir()
	record := filepath.Join(t.TempDir(), "go-args")
	// The stand-in go records its arguments and installs a dlv where GOBIN says.
	writeTool(t, bin, "go", `echo "$@" > `+record+`
/bin/mkdir -p "$GOBIN" && printf '#!/bin/sh\n' > "$GOBIN/dlv" && /bin/chmod 700 "$GOBIN/dlv"
`)
	t.Setenv("PATH", bin)

	got, err := resolveDelve(home, 2345)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "tools", "dlv"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	args, err := os.ReadFile(record) // #nosec G304 -- a file in the test's own directory.
	if err != nil {
		t.Fatal(err)
	}
	if want := "install " + delvePackage + "@" + delveVersion + "\n"; string(args) != want {
		t.Fatalf("go ran with %q, want %q", args, want)
	}
}

func TestResolveDelveWithoutGoSaysWhatToInstall(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	_, err := resolveDelve(t.TempDir(), 2345)
	if err == nil || !strings.Contains(err.Error(), "Go is not installed") {
		t.Fatalf("got %v, want an error naming Go", err)
	}
}

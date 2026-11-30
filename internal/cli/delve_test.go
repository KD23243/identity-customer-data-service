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
	"errors"
	"net"
	"net/rpc"
	"net/rpc/jsonrpc"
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
	// The stand-in go has no dlv in its bin directory, records its install arguments, and installs a
	// dlv where GOBIN says.
	writeTool(t, bin, "go", `if [ "$1" = env ]; then printf '\n%s\n' "`+t.TempDir()+`"; exit 0; fi
echo "$@" > `+record+`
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

func TestResolveDelveUsesTheOneGoInstalled(t *testing.T) {
	for _, tc := range []struct {
		name  string
		goEnv func(gobin, gopath string) string // what `go env GOBIN GOPATH` prints, as printf input
		dir   func(gobin, gopath string) string // where `go install` put dlv
	}{
		{"GOPATH/bin", func(_, gopath string) string { return `\n` + gopath + `\n` },
			func(_, gopath string) string { return filepath.Join(gopath, "bin") }},
		{"GOBIN", func(gobin, gopath string) string { return gobin + `\n` + gopath + `\n` },
			func(gobin, _ string) string { return gobin }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gobin, gopath, bin := t.TempDir(), t.TempDir(), t.TempDir()
			dir := tc.dir(gobin, gopath)
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			want := writeTool(t, dir, "dlv", "")
			// The stand-in go answers `go env` only, and fails an install.
			writeTool(t, bin, "go", `if [ "$1" = env ]; then printf '`+tc.goEnv(gobin, gopath)+`'; exit 0; fi
exit 1
`)
			t.Setenv("PATH", bin)

			got, err := resolveDelve(t.TempDir(), 2345)
			if err != nil || got != want {
				t.Fatalf("got %q, %v, want %q", got, err, want)
			}
		})
	}
}

func TestResolveDelveWithoutGoSaysWhatToInstall(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	_, err := resolveDelve(t.TempDir(), 2345)
	if err == nil || !strings.Contains(err.Error(), "Go is not installed") {
		t.Fatalf("got %v, want an error naming Go", err)
	}
}

// fakeDelve answers RPCServer.State as Delve does, once the program has exited.
type fakeDelve struct{ exitErr string }

// The reply is a map because net/rpc serves only exported or built-in types.
func (f *fakeDelve) State(_ map[string]bool, reply *map[string]any) error {
	if f.exitErr != "" {
		return errors.New(f.exitErr)
	}
	*reply = map[string]any{"State": map[string]any{"exited": false}}
	return nil
}

func serveFakeDelve(t *testing.T, f *fakeDelve) string {
	t.Helper()
	server := rpc.NewServer()
	if err := server.RegisterName("RPCServer", f); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.ServeCodec(jsonrpc.NewServerCodec(conn))
		}
	}()
	return listener.Addr().String()
}

func TestProgramExitedReadsDelvesState(t *testing.T) {
	running := serveFakeDelve(t, &fakeDelve{})
	if exited, _ := programExited(running); exited {
		t.Error("a running program was reported as exited")
	}

	exited := serveFakeDelve(t, &fakeDelve{exitErr: "Process 4242 has exited with status 3"})
	if got, status := programExited(exited); !got || status != 3 {
		t.Errorf("got exited=%v status=%d, want exited with status 3", got, status)
	}

	if got, _ := programExited("127.0.0.1:1"); got {
		t.Error("an unreachable Delve was reported as an exited program")
	}
}

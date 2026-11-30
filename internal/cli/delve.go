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
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// debugOption is --debug. Alone it logs at DEBUG level. With a port, as -debug <port> does for the
// Identity Server, it also runs CDD under Delve, the Go debugger, listening on that port.
type debugOption struct {
	on   bool
	port int
}

// IsBoolFlag keeps a bare --debug valid, as it was before it took a port.
func (d *debugOption) IsBoolFlag() bool { return true }

func (d *debugOption) String() string {
	if d == nil || !d.on {
		return "false"
	}
	if d.port != 0 {
		return strconv.Itoa(d.port)
	}
	return "true"
}

func (d *debugOption) Set(value string) error {
	if on, err := strconv.ParseBool(value); err == nil {
		d.on, d.port = on, 0
		return nil
	}
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("%q is not a port", value)
	}
	d.on, d.port = true, port
	return nil
}

// joinDebugPort turns `--debug 2345` into `--debug=2345`. The flag package reads the value of a
// boolean option only after an equals sign, and would take the port for a stray argument.
func joinDebugPort(args []string) []string {
	joined := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if (args[i] == "--debug" || args[i] == "-debug") && i+1 < len(args) && allDigits(args[i+1]) {
			joined = append(joined, args[i]+"="+args[i+1])
			i++
			continue
		}
		joined = append(joined, args[i])
	}
	return joined
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// delveVersion is the Delve installed on first use. Delve supports the last few Go releases, so it
// moves with the Go version in go.mod.
const delveVersion = "v1.27.2"

const delvePackage = "github.com/go-delve/delve/cmd/dlv"

// startUnderDelve hands this start over to Delve, which runs `cdd start` with the same options,
// logging at DEBUG level, and listens on loopback for a debugger to attach. Whoever reaches the
// port can run code as CDD, so it is never bound beyond loopback.
func startUnderDelve(flags *flag.FlagSet, cdsHome string, port int) error {
	listen := net.JoinHostPort(loopback, strconv.Itoa(port))
	if listening(loopback, port) {
		return fmt.Errorf("something is already listening on %s, so Delve cannot listen there.\n"+
			"Stop it, or pass another port to --debug", listen)
	}
	dlv, err := resolveDelve(cdsHome, port)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("could not locate the cdd executable for Delve to run: %w", err)
	}

	stepf("Starting Customer Data Directory under Delve, listening on %s for a debugger", listen)
	return runDelve(dlv, delveArgs(exe, listen, forwardedStartArgs(flags)), listen)
}

// resolveDelve finds the Delve to run. The pack does not include it: a dlv on PATH comes first,
// then the one an earlier start installed into <CDD_HOME>/tools, then one in Go's bin directory,
// where `go install` puts it and which is often not on PATH. Failing all three, it is built with Go
// when Go is installed, which fetches the source through the Go module proxy and checks it against
// the checksum database.
func resolveDelve(cdsHome string, port int) (string, error) {
	if dlv, err := exec.LookPath("dlv"); err == nil {
		return dlv, nil
	}
	tools := path(cdsHome, "tools")
	installed := filepath.Join(tools, executableName("dlv"))
	if _, err := os.Stat(installed); err == nil {
		return installed, nil
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		return "", fmt.Errorf("--debug %d runs CDD under Delve, which is not installed, and Go is not "+
			"installed to build it.\nInstall Go, or install Delve so that dlv is on PATH, for example "+
			"with brew install delve on macOS", port)
	}
	if dlv := goInstalledDelve(goTool); dlv != "" {
		return dlv, nil
	}

	stepf("Installing Delve for debugging")
	// #nosec G204 -- go is resolved from PATH, and the arguments are fixed.
	cmd := exec.Command(goTool, "install", delvePackage+"@"+delveVersion)
	cmd.Env = append(os.Environ(), "GOBIN="+tools)
	// Go's own output is shown only when the install fails.
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("could not install Delve %s into %s with %s: %w\n%s",
			delveVersion, tools, goTool, err, strings.TrimSpace(string(out)))
	}
	if _, err := os.Stat(installed); err != nil {
		return "", fmt.Errorf("go install reported success, but %s is missing: %w", installed, err)
	}
	return installed, nil
}

// goInstalledDelve returns the dlv in the directory `go install` writes to, GOBIN or else the bin
// directory of the first GOPATH entry, or "" when there is none.
func goInstalledDelve(goTool string) string {
	// #nosec G204 -- go is resolved from PATH, and the arguments are fixed.
	out, err := exec.Command(goTool, "env", "GOBIN", "GOPATH").Output()
	if err != nil {
		return ""
	}
	// One line per variable, in order; an unset GOBIN is an empty first line, so only the end is trimmed.
	lines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	dir := ""
	if len(lines) > 0 {
		dir = strings.TrimSpace(lines[0])
	}
	if dir == "" && len(lines) > 1 {
		if first := filepath.SplitList(strings.TrimSpace(lines[1])); len(first) > 0 && first[0] != "" {
			dir = filepath.Join(first[0], "bin")
		}
	}
	if dir == "" {
		return ""
	}
	dlv := filepath.Join(dir, executableName("dlv"))
	if _, err := os.Stat(dlv); err != nil {
		return ""
	}
	return dlv
}

// executableName adds the extension Windows needs.
func executableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// forwardedStartArgs rebuilds the start command line Delve runs: every option that was set, with
// --debug and no port, so that CDD logs at DEBUG level and does not start Delve again.
func forwardedStartArgs(flags *flag.FlagSet) []string {
	args := []string{"start"}
	flags.Visit(func(f *flag.Flag) {
		if debug, ok := f.Value.(*debugOption); ok {
			if debug.on {
				args = append(args, "--debug")
			}
			return
		}
		args = append(args, "--"+f.Name+"="+f.Value.String())
	})
	return args
}

// delveArgs is the Delve command line: headless, so an IDE attaches over the network, and
// continuing at once, so CDD does not wait for a debugger.
func delveArgs(exe, listen string, startArgs []string) []string {
	args := make([]string, 0, 8+len(startArgs))
	args = append(args, "exec", exe, "--headless", "--listen="+listen, "--api-version=2",
		"--accept-multiclient", "--continue", "--")
	return append(args, startArgs...)
}

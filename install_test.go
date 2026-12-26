//go:build integration

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Exercise a copy of the installer entirely under t.TempDir, with an isolated
// PATH. Only ordinary file operations are real. No system service is touched.
func TestInstallerUpdate(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires Bash and Unix file utilities")
	}
	source, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer(
		"/opt/restartko", "$FIXTURE/installed",
		"/var/log/restartko", "$FIXTURE/state",
		"/etc/systemd/system", "$FIXTURE/units",
		"$EUID", "0",
	).Replace(string(source))
	for _, key := range []string{"INSTALL_DIR", "STATE_DIR", "SERVICE_FILE"} {
		if !strings.Contains(script, key+`="$FIXTURE/`) {
			t.Fatalf("refusing to run without an isolated %s", key)
		}
	}
	for _, tc := range []struct {
		name    string
		active  bool
		fail    string
		partial bool
	}{
		{"active", true, "", false},
		{"inactive", false, "", false},
		{"incomplete installation", false, "", true},
		{"build failure", true, "build", false},
		{"invalid config", true, "config", false},
		{"missing capability", true, "capability", false},
		{"failed stop", true, "stop", false},
		{"startup failure", true, "start", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, dir := range []string{"bin", "installed", "state", "units"} {
				if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			for _, cmd := range []string{"bash", "dirname", "awk", "sed", "sort", "head", "mkdir", "install", "chmod", "mktemp", "cp", "mv", "rm", "cat"} {
				path, err := exec.LookPath(cmd)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path, filepath.Join(root, "bin", cmd)); err != nil {
					t.Fatal(err)
				}
			}
			write := func(file, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, file), []byte(data), 0700); err != nil {
					t.Fatal(err)
				}
			}
			read := func(file string) string {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(root, file))
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			write("install.sh", script)
			write("go.mod", "module example\ngo 1.26.0\n")
			write("go.sum", "")
			write("main.go", "")
			write("config.json", "sample")
			write("installed/config.json", "user-settings")
			write("installed/restartko", "old")
			write("installed/wait-for-network.sh", "old wait")
			write("state/state.json", "history")
			if !tc.partial {
				write("units/restartko.service", "old unit")
			}
			if tc.active {
				write("active", "")
			}
			write("events", "")
			for _, name := range []string{"id", "chown", "sleep"} {
				write("bin/"+name, "#!/bin/bash\nexit 0\n")
			}
			write("bin/go", `#!/bin/bash
case "$1" in
    version) echo "go version go1.26.0 linux/amd64" ;;
    mod) exit 0 ;;
    build) [ "$FAIL" != build ] && cp "$FIXTURE/new" restartko ;;
    *) exit 1 ;;
esac
`)
			write("new", `#!/bin/bash
[ "$1" = -check-config ] && [ -f config.json ] && [ "$FAIL" != config ] || exit 1
echo true
`)
			write("bin/su", "#!/bin/bash\nexec bash -c \"$4\"\n")
			write("bin/setcap", "#!/bin/bash\n[ \"$FAIL\" != capability ]\n")
			write("bin/systemctl", `#!/bin/bash
echo "$1" >> "$FIXTURE/events"
case "$1" in
    is-active) [ -f "$FIXTURE/active" ] || exit 3 ;;
    stop) [ "$FAIL" != stop ] && rm -f "$FIXTURE/active" ;;
    start)
        if [ "$FAIL" = start ] && [ "$(<"$FIXTURE/installed/restartko")" != old ]; then exit 1; fi
        : > "$FIXTURE/active" ;;
    daemon-reload|enable) exit 0 ;;
    *) exit 1 ;;
esac
`)
			cmd := exec.Command(filepath.Join(root, "bin/bash"), filepath.Join(root, "install.sh"))
			cmd.Dir = root
			cmd.Env = []string{"PATH=" + filepath.Join(root, "bin"), "FIXTURE=" + root, "FAIL=" + tc.fail}
			output, err := cmd.CombinedOutput()
			if (err != nil) != (tc.fail != "") {
				t.Fatalf("installer returned %v\n%s", err, output)
			}
			if read("installed/config.json") != "user-settings" || read("state/state.json") != "history" {
				t.Fatal("installer overwrote user settings or history")
			}
			if _, err := os.Stat(filepath.Join(root, "active")); (err == nil) != tc.active {
				t.Fatalf("changed active status\n%s", output)
			}
			events := read("events")
			if tc.fail != "" {
				if read("installed/restartko") != "old" || read("units/restartko.service") != "old unit" || read("installed/wait-for-network.sh") != "old wait" {
					t.Fatalf("failed update left a partial installation\n%s", output)
				}
				if tc.fail != "stop" && tc.fail != "start" && strings.Contains(events, "stop") {
					t.Fatal("stopped running service before preflight checks completed")
				}
			} else if read("installed/restartko") != read("new") || !strings.Contains(read("units/restartko.service"), "NoNewPrivileges=false") {
				t.Fatalf("failed to install the configured binary and unit\n%s", output)
			}
		})
	}
}

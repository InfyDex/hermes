package backup_test

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// TestFakeHermes is not a test: it is a Hermes process that runs a
// receive server until it is killed.
func TestFakeHermes(t *testing.T) {
	bin := os.Getenv("HERMES_FAKE_PARENT_REST")
	if bin == "" {
		return
	}
	db := testutil.TestDB(t)
	addReceiveRepo(t, db, "alpha", "alpha-secret-pw", 0)
	if err := db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	s := newReceiveServer(t, db, backup.ReceiveConfig{Binary: bin, DataDir: os.Getenv("HERMES_FAKE_PARENT_DIR")})
	mustSync(t, s)
	os.Stdout.WriteString("synced\n")
	time.Sleep(time.Minute)
}

// pidsWithArg returns the live processes that have arg on their command line.
func pidsWithArg(t *testing.T, arg string) []int {
	t.Helper()
	files, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil || !bytes.Contains(data, []byte("\x00"+arg+"\x00")) {
			continue // gone, a zombie (empty) or unrelated
		}
		pid, err := strconv.Atoi(strings.Split(f, "/")[2])
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	return pids
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestRestServerDiesWithHermes(t *testing.T) {
	bin, _ := fakeRestServer(t)
	dataDir := t.TempDir()
	peerDir := filepath.Join(dataDir, "alpha") // the child's --path

	parent := exec.Command(os.Args[0], "-test.run=^TestFakeHermes$")
	// TMPDIR keeps what the killed parent cannot clean up inside the test.
	parent.Env = append(os.Environ(), "HERMES_FAKE_PARENT_REST="+bin,
		"HERMES_FAKE_PARENT_DIR="+dataDir, "TMPDIR="+t.TempDir())
	stdout, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = parent.Process.Kill()
		for _, pid := range pidsWithArg(t, peerDir) {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})

	lines := bufio.NewScanner(stdout)
	synced := false
	for !synced && lines.Scan() {
		synced = lines.Text() == "synced"
	}
	if !synced {
		t.Fatal("the parent did not start a receive server")
	}
	waitFor(t, "rest-server to run", func() bool { return len(pidsWithArg(t, peerDir)) == 1 })

	// SIGKILL: the parent gets no chance to stop its children.
	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = parent.Wait()
	waitFor(t, "rest-server to die with its parent", func() bool { return len(pidsWithArg(t, peerDir)) == 0 })
}

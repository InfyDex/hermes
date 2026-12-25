package backup_test

import (
	"bytes"
	"context"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
)

const restLocation = "rest:http://bob:url-pass@backup.example:8000/repo/"

const retryOutput = `Load(<config/0000000000>, 0, 0) returned error, retrying after 552ms: Get "http://bob:url-pass@backup.example:8000/repo/config": dial tcp 10.0.0.9:8000: connect: connection refused
Load(<config/0000000000>, 0, 0) returned error, retrying after 1.08s: Get "http://bob:url-pass@backup.example:8000/repo/config": dial tcp 10.0.0.9:8000: connect: connection refused`

// scriptRestic is a fake restic that prints output on stderr and then
// runs last.
func scriptRestic(t *testing.T, output, last string) backup.Restic {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/out", []byte(output+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return backup.Restic{Bin: writeScript(t, dir, "restic", "#!/bin/sh\ncat \""+dir+"/out\" >&2\n"+last+"\n")}
}

func TestResticTestMessageIsOneCleanLine(t *testing.T) {
	long := "Fatal: " + strings.Repeat("something went badly wrong ", 20)
	for name, tc := range map[string]struct {
		location, output, last, want string
	}{
		"refused": {restLocation, "Fatal: unable to open config file: dial tcp 10.0.0.9:8000: connect: connection refused\n" +
			"Is there a repository at the following location?\n" + restLocation, "exit 1",
			"connection refused: backup.example:8000"},
		"retry spam, killed": {restLocation, retryOutput, "exec sleep 5", "connection refused: backup.example:8000"},
		"silent timeout":     {restLocation, "", "exec sleep 5", "no response within 200ms: backup.example:8000"},
		"wrong password": {restLocation, "Fatal: wrong password or no key found", "exit 12",
			"wrong password or no key found"},
		"not initialised": {restLocation, "Fatal: repository does not exist", "exit 10",
			"no repository at this location yet; initialise it"},
		"s3 denied": {"s3:s3.example/bucket", "Fatal: client.BucketExists: Access Denied.", "exit 1",
			"access denied: s3.example"},
		"local":         {"/srv/repo", "Fatal: open /srv/repo/config: permission denied", "exit 1", "permission denied"},
		"unknown cause": {"/srv/repo", "Fatal: disk on fire\nmore text", "exit 1", "disk on fire"},
		"unknown retry": {"/srv/repo", "Load(<config/0>, 0, 0) returned error, retrying after 1s: strange trouble",
			"exit 1", "strange trouble"},
		"no output": {"/srv/repo", "", "exit 1", "exit status 1"},
		"long":      {"/srv/repo", long, "exit 1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			timeout := 10 * time.Second
			if strings.HasPrefix(tc.last, "exec") {
				timeout = 200 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			got := scriptRestic(t, tc.output, tc.last).Test(ctx, backup.Repo{Location: tc.location})
			if strings.ContainsAny(got.Message, "\n") || strings.Contains(got.Message+got.Detail, "url-pass") {
				t.Fatalf("message = %q, detail = %q", got.Message, got.Detail)
			}
			if tc.want == "" {
				if len(got.Message) > 210 || !strings.HasSuffix(got.Message, " ...") ||
					!strings.HasPrefix(long, "Fatal: "+strings.TrimSuffix(got.Message, " ...")+" ") {
					t.Fatalf("message cut badly: %q", got.Message)
				}
				return
			}
			if got.Message != tc.want {
				t.Fatalf("message = %q, want %q", got.Message, tc.want)
			}
		})
	}
}

func TestServiceTestLogsRedactedOutput(t *testing.T) {
	restic := scriptRestic(t, retryOutput+"\nFatal: bad password="+testPassword, "exit 1")
	svc, _ := newTestService(t, newTestSealer(t, testKey), restic.Bin)
	d, err := svc.Create(validLocalInput())
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	if _, err := svc.Test(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if !strings.Contains(got, "retrying after") || !strings.Contains(got, "[redacted]") ||
		strings.Contains(got, testPassword) || strings.Contains(got, "url-pass") {
		t.Fatalf("log = %s", got)
	}
}

package monitor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSmartctl writes a script printing output and exiting with status.
func fakeSmartctl(t *testing.T, output string, status string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "smartctl")
	script := "#!/bin/sh\ncat <<'EOF'\n" + output + "\nEOF\nexit " + status + "\n"
	if err := os.WriteFile(path, []byte(script), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSmart(t *testing.T) {
	cases := map[string]struct {
		output, status string
		level          Level  // "" means skipped
		text           string // in the message or the skip reason
	}{
		"ok": {`{"smartctl":{"exit_status":0},"smart_status":{"passed":true},
			"ata_smart_attributes":{"table":[{"id":5,"raw":{"value":0}},{"id":9,"raw":{"value":1234}}]}}`,
			"0", OK, "healthy"},
		"failing": {`{"smartctl":{"exit_status":8},"smart_status":{"passed":false}}`, "8", Crit, "failing"},
		"sectors": {`{"smart_status":{"passed":true},
			"ata_smart_attributes":{"table":[{"id":5,"raw":{"value":8}},{"id":197,"raw":{"value":2}}]}}`,
			"0", Warn, "8 reallocated sectors, 2 pending sectors"},
		"nvme": {`{"smart_status":{"passed":true},"nvme_smart_health_information_log":{"media_errors":3}}`,
			"0", Warn, "3 media errors"},
		"permission": {`{"smartctl":{"exit_status":2,"messages":[{"string":"Smartctl open device: /dev/sda failed: Permission denied"}]}}`,
			"2", "", "not permitted"},
		"asleep": {`{"smartctl":{"exit_status":2,"messages":[{"string":"Device is in STANDBY mode, exit(2)"}]}}`,
			"2", "", "asleep"},
		"gone": {`{"smartctl":{"exit_status":2,"messages":[{"string":"Smartctl open device: /dev/sda failed: No such device"}]}}`,
			"2", Warn, "cannot be found"},
		"unsupported": {`{"smartctl":{"exit_status":1,"messages":[{"string":"Unknown USB bridge"}]}}`,
			"1", "", "no health status"},
	}
	for name, c := range cases {
		check := Smart{Devices: []string{"/dev/sda"}, Command: fakeSmartctl(t, c.output, c.status, 0o700)}
		results, skipped, err := check.Inspect(context.Background())
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if c.level == "" {
			if len(results) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, c.text) {
				t.Errorf("%s: results %+v, skipped %+v", name, results, skipped)
			}
			continue
		}
		if len(results) != 1 || len(skipped) != 0 || results[0].Level != c.level ||
			results[0].Key != "smart:/dev/sda" || !strings.Contains(results[0].Message, c.text) {
			t.Errorf("%s: results %+v, skipped %+v", name, results, skipped)
		}
	}
}

func TestSmartToolUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for command, want := range map[string]string{
		"":                                 "not installed",
		filepath.Join(t.TempDir(), "none"): "not installed",
		fakeSmartctl(t, "", "0", 0o600):    "not permitted",
	} {
		check := Smart{Devices: []string{"/dev/sda"}, Command: command}
		_, skipped, err := check.Inspect(context.Background())
		if err != nil || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, want) {
			t.Errorf("%q: skipped %+v, %v, want %q", command, skipped, err, want)
		}
		if results, err := check.Run(context.Background()); err != nil || len(results) != 0 {
			t.Errorf("%q: Run = %+v, %v", command, results, err)
		}
	}
}

func TestSmartErrors(t *testing.T) {
	for _, device := range []string{"sda", "-d", "/dev/sda;reboot"} {
		if _, err := (Smart{Devices: []string{device}}).Run(context.Background()); err == nil {
			t.Errorf("%q: no error", device)
		}
	}
	check := Smart{Devices: []string{"/dev/sda"}, Command: fakeSmartctl(t, "not json", "1", 0o700)}
	if _, err := check.Run(context.Background()); err == nil {
		t.Error("bad output: no error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := check.Run(ctx); err == nil {
		t.Error("canceled: no error")
	}
}

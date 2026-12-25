package backup

import (
	"net/url"
	"strings"
	"time"
)

// defaultConnectTimeout bounds a destination test when neither the
// caller nor Service.TestTimeout set a limit. A test only reads the
// repository config, so a destination that is silent this long is
// reported as unreachable.
const defaultConnectTimeout = 15 * time.Second

// testMessageMax bounds the message of a test, testDetailMax the output
// written to the server log, both in runes.
const (
	testMessageMax = 200
	testDetailMax  = 8000
)

// knownCauses are looked for, in this order, in restic's output. The
// host of the destination is appended to those about the connection.
var knownCauses = []struct {
	match, message string
	withHost       bool
}{
	{"connection refused", "connection refused", true},
	{"no such host", "unknown host", true},
	{"no route to host", "no route to host", true},
	{"network is unreachable", "network is unreachable", true},
	{"i/o timeout", "connection timed out", true},
	{"TLS handshake timeout", "TLS handshake timed out", true},
	{"x509: ", "TLS certificate not accepted", true},
	{"server gave HTTP response to HTTPS client", "server speaks HTTP, not HTTPS", true},
	{"401 Unauthorized", "access denied (401 Unauthorized)", true},
	{"403 Forbidden", "access denied (403 Forbidden)", true},
	{"Access Denied", "access denied", true},
	{"permission denied", "permission denied", false},
}

// testMessage turns the output of a failed test into one line. output
// must already be scrubbed. timedOut is how long the test waited, zero
// if it did not run out of time.
func testMessage(repo Repo, output, fallback string, timedOut time.Duration) string {
	host := repoHost(repo)
	withHost := func(message string) string {
		if host == "" {
			return message
		}
		return message + ": " + host
	}
	for _, c := range knownCauses {
		if strings.Contains(output, c.match) {
			if c.withHost {
				return withHost(c.message)
			}
			return c.message
		}
	}
	if timedOut > 0 {
		return withHost("no response within " + timedOut.String())
	}
	line := causeLine(output)
	if line == "" {
		line = fallback
	}
	return cutAtWord(redactURLCredentials(line), testMessageMax)
}

// causeLine picks the line of restic's output that says what failed:
// the first Fatal line, else the last line that is not a retry, else the
// cause named by the last retry.
func causeLine(output string) string {
	var last, retry string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "Fatal: "):
			return strings.TrimPrefix(line, "Fatal: ")
		case isRetryLine(line):
			_, rest, _ := strings.Cut(line, "retrying after ")
			_, retry, _ = strings.Cut(rest, ": ")
		default:
			last = line
		}
	}
	if last == "" {
		return retry
	}
	return last
}

// cutAtWord shortens s to at most max runes, ending between words.
func cutAtWord(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	cut := string(runes[:max])
	if i := strings.LastIndexByte(cut, ' '); i > 0 {
		cut = cut[:i]
	}
	return cut + " ..."
}

// repoHost is the host and port of a remote repository, without any
// user info, or "" for a local one.
func repoHost(repo Repo) string {
	location, isS3 := strings.CutPrefix(repo.Location, "s3:")
	if !isS3 {
		var isRest bool
		if location, isRest = strings.CutPrefix(repo.Location, "rest:"); !isRest {
			return ""
		}
	}
	if !strings.Contains(location, "://") {
		location = "//" + location
	}
	u, err := url.Parse(location)
	if err != nil {
		return ""
	}
	return u.Host
}

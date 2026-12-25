package backup

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// defaultProbeTimeout is how long a repository may take to answer the
// check made before a run. It bounds only that check, never the backup.
const defaultProbeTimeout = 2 * time.Minute

// retryLogInterval is how often, at most, a restic retry message is
// written to a run log.
const retryLogInterval = 30 * time.Second

// isRetryLine reports whether a line of restic output announces that a
// failed backend operation will be tried again.
func isRetryLine(line string) bool {
	return strings.Contains(line, "returned error, retrying after")
}

// probe checks that the repository answers, so that a run against a
// dead destination fails quickly instead of sitting in restic's
// retries. It reads only the repository config, without locking, so a
// locked repository still answers. It fails only when there is no
// answer within timeout: any other failure is left for the backup
// itself to report.
func (r Restic) probe(ctx context.Context, repo Repo, timeout time.Duration) error {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, stderr, err := r.run(probeCtx, repo, "cat", "--no-lock", "config")
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil || probeCtx.Err() == nil {
		return nil
	}
	message := fmt.Sprintf("destination unreachable: no response within %s", timeout)
	if tail := scrubbedTail(stderr, repo); tail != "" {
		message += ": " + redactURLCredentials(tail)
	}
	return fmt.Errorf("%s", message)
}

var urlCredentials = regexp.MustCompile(`://[^/\s"]+@`)

// redactURLCredentials hides the user info of any URL in s.
func redactURLCredentials(s string) string {
	return urlCredentials.ReplaceAllString(s, "://[redacted]@")
}

// retryLineWriter passes the retry messages in a restic output stream
// to onRetry.
type retryLineWriter struct{ resticStream }

func newRetryLineWriter(onRetry func(string)) *retryLineWriter {
	return &retryLineWriter{resticStream{onRetry: onRetry}}
}

func (w *retryLineWriter) Write(p []byte) (int, error) {
	n, err := w.resticStream.Write(p)
	// Only the retry lines matter here: keep nothing else.
	w.text.Reset()
	w.summary.Reset()
	return n, err
}

// retryLog writes restic retry messages to a run log, redacted and at
// most one per retryLogInterval. It is safe for concurrent use.
type retryLog struct {
	mu         sync.Mutex
	file       *os.File
	repo       Repo
	now        func() time.Time
	loggedAt   time.Time
	suppressed int
	last       string
}

func newRetryLog(file *os.File, repo Repo) *retryLog {
	return &retryLog{file: file, repo: repo, now: time.Now}
}

func (l *retryLog) line(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	line = redactURLCredentials(scrubSecrets(line, l.repo))
	now := l.now()
	if now.Sub(l.loggedAt) < retryLogInterval {
		l.suppressed++
		l.last = line
		return
	}
	if l.suppressed > 0 {
		logRunLine(l.file, "restic (%d similar messages not shown): %s", l.suppressed, line)
	} else {
		logRunLine(l.file, "restic: %s", line)
	}
	l.loggedAt, l.suppressed = now, 0
}

// flush writes the last message held back by the rate limit.
func (l *retryLog) flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.suppressed > 0 {
		logRunLine(l.file, "restic (%d messages not shown, last one): %s", l.suppressed, l.last)
		l.suppressed = 0
	}
}

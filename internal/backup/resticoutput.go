package backup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// ResticStatus is one `restic backup --json` status message.
type ResticStatus struct {
	// PercentDone is 0-1.
	PercentDone float64 `json:"percent_done"`
	TotalFiles  int64   `json:"total_files"`
	FilesDone   int64   `json:"files_done"`
	TotalBytes  int64   `json:"total_bytes"`
	BytesDone   int64   `json:"bytes_done"`
	// SecondsRemaining is nil when restic gives no estimate.
	SecondsRemaining *int64   `json:"seconds_remaining"`
	CurrentFiles     []string `json:"current_files"`
}

// resticMessage holds the fields that tell --json messages apart and
// those of the error messages.
type resticMessage struct {
	MessageType string `json:"message_type"`
	Code        int    `json:"code"`
	Message     string `json:"message"`
	Item        string `json:"item"`
	Error       struct {
		Message string `json:"message"`
	} `json:"error"`
}

// maxResticLine bounds one buffered line of restic output.
const maxResticLine = 1 << 20

// resticStream is an io.Writer splitting one of `restic backup --json`'s
// output streams into lines. Status messages go to onStatus, summary
// messages to summary, and everything else to text as readable lines
// for the run log.
type resticStream struct {
	onStatus func(ResticStatus)
	// onRetry, when set, takes the retry messages instead of text.
	onRetry   func(string)
	summary   bytes.Buffer
	text      bytes.Buffer
	line      []byte
	truncated bool
}

// Write never fails.
func (s *resticStream) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		chunk := p
		if end >= 0 {
			chunk = p[:end]
		}
		if room := maxResticLine - len(s.line); len(chunk) > room {
			chunk = chunk[:room]
			s.truncated = true
		}
		s.line = append(s.line, chunk...)
		if end < 0 {
			break
		}
		s.flush()
		p = p[end+1:]
	}
	return n, nil
}

// flush handles the buffered line; call it once more after the stream
// ends, for a last line without a newline.
func (s *resticStream) flush() {
	line := bytes.TrimSpace(s.line)
	truncated := s.truncated
	s.line, s.truncated = s.line[:0], false
	if len(line) == 0 {
		return
	}
	if truncated {
		// Cut JSON cannot be parsed; a cut status line is still not
		// for the log.
		if !bytes.Contains(line, []byte(`"message_type":"status"`)) {
			fmt.Fprintf(&s.text, "%s [line truncated]\n", line)
		}
		return
	}
	if s.onRetry != nil && line[0] != '{' && isRetryLine(string(line)) {
		s.onRetry(string(line))
		return
	}
	var msg resticMessage
	if line[0] != '{' || json.Unmarshal(line, &msg) != nil {
		fmt.Fprintf(&s.text, "%s\n", line)
		return
	}
	switch msg.MessageType {
	case "status":
		var status ResticStatus
		if s.onStatus != nil && json.Unmarshal(line, &status) == nil {
			s.onStatus(status)
		}
	case "verbose_status":
	case "summary":
		fmt.Fprintf(&s.summary, "%s\n", line)
	case "error":
		text := msg.Error.Message
		if msg.Item != "" && !strings.Contains(text, msg.Item) {
			text = msg.Item + ": " + text
		}
		fmt.Fprintf(&s.text, "error: %s\n", text)
	case "exit_error":
		fmt.Fprintf(&s.text, "restic exit code %d: %s\n", msg.Code, msg.Message)
	default:
		fmt.Fprintf(&s.text, "%s\n", line)
	}
}

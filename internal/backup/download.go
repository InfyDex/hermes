package backup

import (
	"io"
	"path"
)

// DownloadName returns the attachment file name and content type for a
// download of the snapshot path p; directories arrive as tar archives.
func DownloadName(p string, isDir bool) (name, contentType string) {
	name = path.Base(path.Clean(p))
	if name == "/" || name == "." {
		name = "snapshot"
	}
	if isDir {
		return name + ".tar", "application/x-tar"
	}
	return name, "application/octet-stream"
}

// StartWriter calls Start once before the first write to W, so response
// headers can wait until restic produces output and an early failure can
// still be answered with an error page.
type StartWriter struct {
	W       io.Writer
	Start   func()
	Started bool
}

func (s *StartWriter) Write(p []byte) (int, error) {
	if !s.Started {
		s.Started = true
		s.Start()
	}
	return s.W.Write(p)
}

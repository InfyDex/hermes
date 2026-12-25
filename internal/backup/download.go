package backup

import (
	"io"
	"mime"
	"net/http"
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

// ServeDownload answers a download of the snapshot path p with the
// output of dump, sending the attachment headers once output starts.
// Every dump failure is passed to logFail. A failure before the first
// byte is returned so the caller can answer with its own error; a later
// one panics with http.ErrAbortHandler, which drops the connection so a
// truncated file is not saved as a successful download.
func ServeDownload(w http.ResponseWriter, p string, isDir bool, dump func(io.Writer) error, logFail func(error)) error {
	name, ctype := DownloadName(p, isDir)
	out := &StartWriter{W: w, Start: func() {
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		w.Header().Set("X-Content-Type-Options", "nosniff")
	}}
	if err := dump(out); err != nil {
		logFail(err)
		if out.Started {
			panic(http.ErrAbortHandler)
		}
		return err
	}
	if !out.Started { // empty file: still send the headers
		out.Start()
	}
	return nil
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

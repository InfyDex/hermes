package api

import (
	"context"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"path"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/backup"
)

// snapshotRestorer is the part of backup.Service the restore and
// download endpoints use; tests substitute a fake.
type snapshotRestorer interface {
	RestoreSnapshot(ctx context.Context, id int64, snapshotID string, includes []string, target string) (backup.RestoreResult, error)
	StatSnapshotPath(ctx context.Context, id int64, snapshotID, p string) (backup.Entry, error)
	DumpSnapshot(ctx context.Context, id int64, snapshotID, p string, isDir bool, w io.Writer) error
}

type backupRestoreHandlers struct {
	restorer snapshotRestorer
}

// registerBackupRestoreRoutes mounts the restore and download
// endpoints on r; like the other backup routes they rely on the
// caller's auth middleware.
func registerBackupRestoreRoutes(r *mux.Router, restorer snapshotRestorer) {
	h := &backupRestoreHandlers{restorer: restorer}
	r.HandleFunc("/backups/destinations/{id}/snapshots/{snap}/restore", h.restore).Methods("POST")
	r.HandleFunc("/backups/destinations/{id}/snapshots/{snap}/download", h.download).Methods("GET")
}

type restoreRequest struct {
	Includes []string `json:"includes"`
	Target   string   `json:"target"`
}

type restoreResponse struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

func (h *backupRestoreHandlers) restore(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	var in restoreRequest
	if err := decodeBackupBody(w, r, &in); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	snap := mux.Vars(r)["snap"]
	res, err := h.restorer.RestoreSnapshot(r.Context(), id, snap, in.Includes, in.Target)
	if err != nil {
		log.Printf("backup api: restore destination=%d snapshot=%s target=%q failed: %v", id, snap, in.Target, err)
		backupRestoreError(w, err)
		return
	}
	log.Printf("backup api: restore destination=%d snapshot=%s target=%q files=%d bytes=%d", id, snap, in.Target, res.Files, res.Bytes)
	jsonResponse(w, restoreResponse{Files: res.Files, Bytes: res.Bytes}, http.StatusOK)
}

// lazyWriter defers the download headers until restic produces its
// first byte, so an early failure can still answer with a JSON error.
type lazyWriter struct {
	w       http.ResponseWriter
	start   func()
	started bool
}

func (l *lazyWriter) Write(p []byte) (int, error) {
	if !l.started {
		l.started = true
		l.start()
	}
	return l.w.Write(p)
}

func (h *backupRestoreHandlers) download(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	snap := mux.Vars(r)["snap"]
	p := r.URL.Query().Get("path")
	if p == "" {
		jsonError(w, "path is required", http.StatusBadRequest)
		return
	}
	entry, err := h.restorer.StatSnapshotPath(r.Context(), id, snap, p)
	if err != nil {
		backupRestoreError(w, err)
		return
	}
	isDir := entry.Type == "dir"
	name := path.Base(path.Clean(p))
	if name == "/" || name == "." {
		name = "snapshot"
	}
	ctype := "application/octet-stream"
	if isDir {
		name += ".tar"
		ctype = "application/x-tar"
	}
	lw := &lazyWriter{w: w, start: func() {
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		w.Header().Set("X-Content-Type-Options", "nosniff")
	}}
	log.Printf("backup api: download destination=%d snapshot=%s path=%q", id, snap, p)
	if err := h.restorer.DumpSnapshot(r.Context(), id, snap, p, isDir, lw); err != nil {
		log.Printf("backup api: download destination=%d snapshot=%s path=%q failed: %v", id, snap, p, err)
		if !lw.started {
			backupRestoreError(w, err)
		}
		return
	}
	if !lw.started { // empty file: still send the headers
		lw.start()
	}
}

// backupRestoreError adds the restore-specific errors (404 for a path
// missing from the snapshot, 503 for an unconfigured restore root) to
// the browse mapping.
func backupRestoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, backup.ErrPathNotFound):
		jsonError(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, backup.ErrRestoreNotConfigured):
		jsonError(w, err.Error(), http.StatusServiceUnavailable)
	default:
		backupBrowseError(w, err)
	}
}

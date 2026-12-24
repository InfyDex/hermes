package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"mime"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// backupSnapshotsPage lists a destination's snapshots, newest first,
// optionally narrowed by the tag and host query parameters.
func (w *Web) backupSnapshotsPage(wr http.ResponseWriter, r *http.Request) {
	d, data, ok := w.backupBrowsePage(wr, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	filter := backup.SnapshotFilter{Tag: q.Get("tag"), Host: q.Get("host")}
	data["Title"] = "Snapshots of " + d.Name
	data["Filter"] = filter
	// WithoutCancel matches Test and Init; TestTimeout bounds restic.
	snapshots, err := w.backup.ListSnapshots(context.WithoutCancel(r.Context()), d.ID, filter)
	if err != nil {
		w.backupBrowseFailed(wr, r, data, err)
		return
	}
	slices.SortStableFunc(snapshots, func(a, b backup.Snapshot) int { return b.Time.Compare(a.Time) })
	data["Snapshots"] = snapshots
	w.renderPage(wr, r, "backup_restore", data)
}

// backupFilesPage lists one directory level of a snapshot.
func (w *Web) backupFilesPage(wr http.ResponseWriter, r *http.Request) {
	d, data, ok := w.backupBrowsePage(wr, r)
	if !ok {
		return
	}
	w.renderBackupFiles(wr, r, d, data, r.URL.Query().Get("dir"), nil)
}

// renderBackupFiles lists dir of the snapshot in the request. A non-nil
// failed (a restore error) is shown above the listing with its status.
func (w *Web) renderBackupFiles(wr http.ResponseWriter, r *http.Request, d *models.BackupDestination, data map[string]interface{}, dir string, failed error) {
	snap := mux.Vars(r)["snap"]
	if dir == "" {
		dir = "/"
	}
	data["Title"] = "Files in " + d.Name
	data["SnapshotID"] = snap
	data["Dir"] = dir
	if clean := path.Clean(dir); clean != "/" {
		data["Parent"] = path.Dir(clean)
	}
	entries, err := w.backup.BrowseSnapshot(context.WithoutCancel(r.Context()), d.ID, snap, dir)
	if failed == nil {
		failed = err
	}
	// Directories first, then by name.
	slices.SortStableFunc(entries, func(a, b backup.Entry) int {
		if aDir := a.Type == "dir"; aDir != (b.Type == "dir") {
			if aDir {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	data["Entries"] = entries
	data["RestoreConfigured"] = w.backup.RestoreConfigured()
	if failed != nil {
		w.backupBrowseFailed(wr, r, data, failed)
		return
	}
	w.renderPage(wr, r, "backup_restore", data)
}

// backupRestore restores the selected entries (or, with scope=all, the
// whole snapshot) into a subdirectory of the restore root. The service
// validates and confines the input.
func (w *Web) backupRestore(wr http.ResponseWriter, r *http.Request) {
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	d, data, ok := w.backupBrowsePage(wr, r)
	if !ok {
		return
	}
	snap := mux.Vars(r)["snap"]
	dir, target := r.PostFormValue("dir"), r.PostFormValue("target")
	data["Target"] = target
	includes := r.PostForm["include"]
	switch {
	case r.PostFormValue("scope") == "all":
		includes = nil
	case len(includes) == 0:
		w.renderBackupFiles(wr, r, d, data, dir, fmt.Errorf("%w: select at least one entry", backup.ErrInvalidBrowse))
		return
	}
	res, err := w.backup.RestoreSnapshot(r.Context(), d.ID, snap, includes, target)
	if err != nil {
		log.Printf("web: restore destination=%d snapshot=%q target=%q failed: %v", d.ID, snap, target, err)
	} else {
		log.Printf("web: restore destination=%d snapshot=%q target=%q files=%d bytes=%d", d.ID, snap, target, res.Files, res.Bytes)
		data["Restored"] = res
	}
	w.renderBackupFiles(wr, r, d, data, dir, err)
}

// backupDownload streams a file, or a directory as a tar archive.
func (w *Web) backupDownload(wr http.ResponseWriter, r *http.Request) {
	d, data, ok := w.backupBrowsePage(wr, r)
	if !ok {
		return
	}
	snap, p := mux.Vars(r)["snap"], r.URL.Query().Get("path")
	data["Title"] = "Files in " + d.Name
	data["SnapshotID"] = snap
	data["Dir"] = p
	entry, err := w.backup.StatSnapshotPath(r.Context(), d.ID, snap, p)
	if err != nil {
		w.backupBrowseFailed(wr, r, data, err)
		return
	}
	isDir := entry.Type == "dir"
	name, ctype := backup.DownloadName(p, isDir)
	out := &backup.StartWriter{W: wr, Start: func() {
		wr.Header().Set("Content-Type", ctype)
		wr.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		wr.Header().Set("X-Content-Type-Options", "nosniff")
	}}
	log.Printf("web: download destination=%d snapshot=%q path=%q", d.ID, snap, p)
	if err := w.backup.DumpSnapshot(r.Context(), d.ID, snap, p, isDir, out); err != nil {
		log.Printf("web: download destination=%d snapshot=%q path=%q failed: %v", d.ID, snap, p, err)
		if out.Started {
			// Abort the connection so a truncated file is not saved
			// as a successful download.
			panic(http.ErrAbortHandler)
		}
		w.backupBrowseFailed(wr, r, data, err)
		return
	}
	if !out.Started { // empty file: still send the headers
		out.Start()
	}
}

// backupBrowsePage loads the destination both browse pages share. It
// answers the request itself (ok false) for a bad or unknown id and
// when backups are disabled.
func (w *Web) backupBrowsePage(wr http.ResponseWriter, r *http.Request) (*models.BackupDestination, map[string]interface{}, bool) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return nil, nil, false
	}
	d, err := w.backup.Get(id)
	if err != nil {
		backupWebError(wr, r, err)
		return nil, nil, false
	}
	data := map[string]interface{}{"Destination": d, "Title": d.Name}
	if !w.backup.Enabled() {
		data["Disabled"] = true
		w.renderPage(wr, r, "backup_restore", data)
		return nil, nil, false
	}
	return d, data, true
}

// backupBrowseFailed renders the browse page with an error banner: 400
// for a bad snapshot id or directory, 502 for a restic failure (the
// message is already scrubbed of secrets).
func (w *Web) backupBrowseFailed(wr http.ResponseWriter, r *http.Request, data map[string]interface{}, err error) {
	var status int
	switch {
	case errors.Is(err, backup.ErrPathNotFound):
		status = http.StatusNotFound
	case errors.Is(err, backup.ErrRestoreNotConfigured):
		status = http.StatusServiceUnavailable
	case errors.Is(err, backup.ErrInvalidBrowse):
		status = http.StatusBadRequest
	case errors.Is(err, backup.ErrResticFailed):
		log.Printf("web: backup browse: %v", err)
		status = http.StatusBadGateway
	default:
		backupWebError(wr, r, err)
		return
	}
	data["Error"] = err.Error()
	wr.Header().Set("Content-Type", "text/html; charset=utf-8")
	wr.WriteHeader(status)
	w.renderPage(wr, r, "backup_restore", data)
}

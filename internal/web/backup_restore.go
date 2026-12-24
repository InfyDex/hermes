package web

import (
	"context"
	"errors"
	"log"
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
	snap := mux.Vars(r)["snap"]
	dir := r.URL.Query().Get("dir")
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
	if err != nil {
		w.backupBrowseFailed(wr, r, data, err)
		return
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
	w.renderPage(wr, r, "backup_restore", data)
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

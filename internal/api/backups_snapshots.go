package api

import (
	"context"
	"errors"
	"log"
	"net/http"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/backup"
)

// snapshotBrowser is the part of backup.Service the snapshot endpoints
// use; tests substitute a fake.
type snapshotBrowser interface {
	ListSnapshots(ctx context.Context, id int64, filter backup.SnapshotFilter) ([]backup.Snapshot, error)
	BrowseSnapshot(ctx context.Context, id int64, snapshotID, dir string) ([]backup.Entry, error)
}

type backupSnapshotHandlers struct {
	browser snapshotBrowser
}

// registerBackupSnapshotRoutes mounts the snapshot listing and file
// browsing endpoints on r. Like the other backup routes they carry no
// authentication of their own.
func registerBackupSnapshotRoutes(r *mux.Router, browser snapshotBrowser) {
	h := &backupSnapshotHandlers{browser: browser}
	r.HandleFunc("/backups/destinations/{id}/snapshots", h.listSnapshots).Methods("GET")
	r.HandleFunc("/backups/destinations/{id}/snapshots/{snap}/files", h.listFiles).Methods("GET")
}

func (h *backupSnapshotHandlers) listSnapshots(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	snaps, err := h.browser.ListSnapshots(r.Context(), id, backup.SnapshotFilter{Tag: q.Get("tag"), Host: q.Get("host")})
	if err != nil {
		backupBrowseError(w, err)
		return
	}
	if snaps == nil {
		snaps = []backup.Snapshot{}
	}
	jsonResponse(w, snaps, http.StatusOK)
}

func (h *backupSnapshotHandlers) listFiles(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	dir := r.URL.Query().Get("dir")
	if dir == "" {
		dir = "/"
	}
	entries, err := h.browser.BrowseSnapshot(r.Context(), id, mux.Vars(r)["snap"], dir)
	if err != nil {
		backupBrowseError(w, err)
		return
	}
	if entries == nil {
		entries = []backup.Entry{}
	}
	jsonResponse(w, entries, http.StatusOK)
}

// backupBrowseError maps browse errors: 400 for a bad snapshot id or
// directory, 502 for a restic failure (the message is already
// scrubbed), otherwise the destination mapping (404, 503, 500).
func backupBrowseError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, backup.ErrInvalidBrowse):
		jsonError(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, backup.ErrResticFailed):
		log.Printf("backup api: %v", err)
		jsonError(w, err.Error(), http.StatusBadGateway)
	default:
		backupJSONError(w, err)
	}
}

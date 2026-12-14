package web

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
)

func (w *Web) backupsPage(wr http.ResponseWriter, r *http.Request) {
	destinations, err := w.backup.List()
	if err != nil {
		log.Printf("web: list backup destinations: %v", err)
		http.Error(wr, "failed to load backup destinations", http.StatusInternalServerError)
		return
	}
	w.renderPage(wr, r, "backups", map[string]interface{}{
		"Title":        "Backups",
		"Destinations": destinations,
		"Disabled":     !w.backup.Enabled(),
		"Error":        r.URL.Query().Get("error"),
		"Notice":       r.URL.Query().Get("notice"),
	})
}

func (w *Web) backupEditPage(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	d, err := w.backup.Get(id)
	if err != nil {
		backupWebError(wr, r, err)
		return
	}
	destinations, _ := w.backup.List()
	w.renderPage(wr, r, "backups", map[string]interface{}{
		"Title":        "Edit " + d.Name,
		"Destinations": destinations,
		"Disabled":     !w.backup.Enabled(),
		"Edit":         d,
	})
}

func (w *Web) backupCreate(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	if _, err := w.backup.Create(backupDestinationInputFromForm(r)); err != nil {
		backupWebError(wr, r, err)
		return
	}
	http.Redirect(wr, r, "/backups?notice=Destination+created", http.StatusSeeOther)
}

func (w *Web) backupUpdate(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	if _, err := w.backup.Update(id, backupDestinationInputFromForm(r)); err != nil {
		backupWebError(wr, r, err)
		return
	}
	http.Redirect(wr, r, "/backups?notice=Destination+updated", http.StatusSeeOther)
}

func (w *Web) backupDelete(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	if err := w.backup.Delete(id); err != nil {
		backupWebError(wr, r, err)
		return
	}
	http.Redirect(wr, r, "/backups?notice=Destination+removed%2C+repository+data+untouched", http.StatusSeeOther)
}

func (w *Web) backupTest(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	// WithoutCancel keeps the test running when the client
	// disconnects; the service TestTimeout still bounds it.
	result, err := w.backup.Test(context.WithoutCancel(r.Context()), id)
	if err != nil {
		backupWebError(wr, r, err)
		return
	}
	if result.Outcome == backup.OutcomeOK {
		http.Redirect(wr, r, "/backups?notice=Repository+test+passed", http.StatusSeeOther)
		return
	}
	http.Redirect(wr, r, "/backups?error="+url.QueryEscape(string(result.Outcome)+": "+result.Message), http.StatusSeeOther)
}

func (w *Web) backupInit(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	// WithoutCancel keeps the init running when the client
	// disconnects; the service TestTimeout still bounds it.
	if err := w.backup.Init(context.WithoutCancel(r.Context()), id); err != nil {
		if errors.Is(err, backup.ErrDestinationNotFound) {
			http.Error(wr, "not found", http.StatusNotFound)
			return
		}
		// The restic message is scrubbed of secrets, so it is
		// safe to show on the page; log it either way.
		log.Printf("web: backup init destination %d: %v", id, err)
		http.Redirect(wr, r, "/backups?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(wr, r, "/backups?notice=Repository+initialized", http.StatusSeeOther)
}

func (w *Web) validateBackupCSRF(wr http.ResponseWriter, r *http.Request) bool {
	session, ok := auth.SessionFromContext(r.Context())
	if !ok || !auth.ValidateCSRF(session, r.FormValue("csrf_token")) {
		http.Error(wr, "invalid csrf token", http.StatusForbidden)
		return false
	}
	return true
}

func backupDestinationInputFromForm(r *http.Request) backup.DestinationInput {
	return backup.DestinationInput{
		Name:      r.FormValue("name"),
		Type:      r.FormValue("type"),
		Location:  r.FormValue("location"),
		Password:  r.FormValue("password"),
		AccessKey: r.FormValue("access_key"),
		SecretKey: r.FormValue("secret_key"),
		Region:    r.FormValue("region"),
	}
}

// backupWebError maps a backup service error onto an HTTP response.
// Validation and conflict messages are safe to show and go back to
// the list page as an error banner; anything else is a server fault:
// it is logged and answered with a generic 500.
func backupWebError(wr http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, backup.ErrDestinationNotFound):
		http.Error(wr, "not found", http.StatusNotFound)
	case errors.Is(err, backup.ErrBackupsDisabled),
		errors.Is(err, backup.ErrInvalidDestination),
		errors.Is(err, backup.ErrDuplicateName):
		http.Redirect(wr, r, "/backups?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
	default:
		log.Printf("web: backup error: %v", err)
		http.Error(wr, "backup operation failed", http.StatusInternalServerError)
	}
}

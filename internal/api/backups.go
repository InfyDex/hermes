package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

const maxBackupBodyBytes = 16 << 10 // 16 KiB

// backupDestinationResponse is the JSON view of a backup destination.
// Sealed secrets are never part of it; the has_* booleans tell the
// client whether a secret is set without revealing it.
type backupDestinationResponse struct {
	ID              int64      `json:"id"`
	Name            string     `json:"name"`
	Type            string     `json:"type"`
	Location        string     `json:"location"`
	Region          string     `json:"region"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	LastTestAt      *time.Time `json:"last_test_at,omitempty"`
	LastTestOK      bool       `json:"last_test_ok"`
	LastTestMessage string     `json:"last_test_message"`
	HasPassword     bool       `json:"has_password"`
	HasAccessKey    bool       `json:"has_access_key"`
	HasSecretKey    bool       `json:"has_secret_key"`
	PeerID          int64      `json:"peer_id,omitempty"`
	SharePassword   bool       `json:"share_password,omitempty"`
	Prune           bool       `json:"prune"`
}

func backupDestinationResponseFor(d *models.BackupDestination) backupDestinationResponse {
	return backupDestinationResponse{
		ID:              d.ID,
		Name:            d.Name,
		Type:            d.Type,
		Location:        d.Location,
		Region:          d.Region,
		CreatedAt:       d.CreatedAt,
		UpdatedAt:       d.UpdatedAt,
		LastTestAt:      d.LastTestAt,
		LastTestOK:      d.LastTestOK,
		LastTestMessage: d.LastTestMessage,
		HasPassword:     d.SealedPassword != "",
		HasAccessKey:    d.SealedAccessKey != "",
		HasSecretKey:    d.SealedSecretKey != "",
		PeerID:          d.PeerID,
		SharePassword:   d.SharePassword,
		// Fleet rows saved before the flag existed still say true.
		Prune: d.Prune && d.Type != backup.DestinationTypeFleet,
	}
}

// RegisterBackupRoutes mounts the backup destination endpoints on r.
// The routes carry no authentication of their own; the caller is
// expected to wrap them in the admin auth middleware.
func RegisterBackupRoutes(r *mux.Router, svc *backup.Service) {
	h := &backupHandlers{svc: svc}
	r.HandleFunc("/backups/destinations", h.list).Methods("GET")
	r.HandleFunc("/backups/destinations", h.create).Methods("POST")
	r.HandleFunc("/backups/destinations/{id}", h.get).Methods("GET")
	r.HandleFunc("/backups/destinations/{id}", h.update).Methods("PUT")
	r.HandleFunc("/backups/destinations/{id}", h.delete).Methods("DELETE")
	r.HandleFunc("/backups/destinations/{id}/test", h.test).Methods("POST")
	r.HandleFunc("/backups/destinations/{id}/init", h.init).Methods("POST")
	r.HandleFunc("/backups/destinations/{id}/receive-status", h.receiveStatus).Methods("GET")
	registerBackupSnapshotRoutes(r, svc)
	registerBackupRestoreRoutes(r, svc)
}

type backupHandlers struct {
	svc *backup.Service
}

func (h *backupHandlers) receiveStatus(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	status, err := h.svc.ReceiveStatus(r.Context(), id)
	if err != nil {
		backupJSONError(w, err)
		return
	}
	jsonResponse(w, status, http.StatusOK)
}

func (h *backupHandlers) list(w http.ResponseWriter, r *http.Request) {
	destinations, err := h.svc.List()
	if err != nil {
		backupJSONError(w, err)
		return
	}
	resp := make([]backupDestinationResponse, 0, len(destinations))
	for i := range destinations {
		resp = append(resp, backupDestinationResponseFor(&destinations[i]))
	}
	jsonResponse(w, resp, http.StatusOK)
}

func (h *backupHandlers) create(w http.ResponseWriter, r *http.Request) {
	var in backup.DestinationInput
	if err := decodeBackupBody(w, r, &in); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	d, err := h.svc.Create(in)
	if err != nil {
		backupJSONError(w, err)
		return
	}
	jsonResponse(w, backupDestinationResponseFor(d), http.StatusCreated)
}

func (h *backupHandlers) get(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	d, err := h.svc.Get(id)
	if err != nil {
		backupJSONError(w, err)
		return
	}
	jsonResponse(w, backupDestinationResponseFor(d), http.StatusOK)
}

func (h *backupHandlers) update(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	var in backup.DestinationInput
	if err := decodeBackupBody(w, r, &in); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	d, err := h.svc.Update(id, in)
	if err != nil {
		backupJSONError(w, err)
		return
	}
	jsonResponse(w, backupDestinationResponseFor(d), http.StatusOK)
}

// delete removes the destination configuration only. Repository data
// is never touched.
func (h *backupHandlers) delete(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	if err := h.svc.Delete(id); err != nil {
		backupJSONError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *backupHandlers) test(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	// WithoutCancel keeps the test running when the client
	// disconnects; the service TestTimeout still bounds it.
	result, err := h.svc.Test(context.WithoutCancel(r.Context()), id)
	if err != nil {
		backupJSONError(w, err)
		return
	}
	d, err := h.svc.Get(id)
	if err != nil {
		backupJSONError(w, err)
		return
	}
	jsonResponse(w, map[string]interface{}{
		"outcome":     result.Outcome,
		"message":     result.Message,
		"destination": backupDestinationResponseFor(d),
	}, http.StatusOK)
}

func (h *backupHandlers) init(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	// WithoutCancel keeps the init running when the client
	// disconnects; the service TestTimeout still bounds it.
	if err := h.svc.Init(context.WithoutCancel(r.Context()), id); err != nil {
		backupJSONError(w, err)
		return
	}
	jsonResponse(w, map[string]bool{"initialized": true}, http.StatusOK)
}

// backupJSONError writes err using the backup status mapping and logs
// it when the mapping is a server error, so 500s stay traceable. The
// message itself carries no secrets: service errors are scrubbed or
// describe validation only.
func backupJSONError(w http.ResponseWriter, err error) {
	status := backupErrorStatus(err)
	if status >= http.StatusInternalServerError {
		log.Printf("backup api error: %v", err)
	}
	jsonError(w, err.Error(), status)
}

// backupErrorStatus maps service errors onto HTTP status codes:
// 404 for a missing destination, 503 when backups are disabled, 409
// for a duplicate name and 400 for validation failures.
func backupErrorStatus(err error) int {
	switch {
	case errors.Is(err, backup.ErrDestinationNotFound):
		return http.StatusNotFound
	case errors.Is(err, backup.ErrBackupsDisabled):
		return http.StatusServiceUnavailable
	case errors.Is(err, backup.ErrDuplicateName):
		return http.StatusConflict
	case errors.Is(err, backup.ErrInvalidDestination):
		return http.StatusBadRequest
	case errors.Is(err, backup.ErrFleetProvision):
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

func decodeBackupBody(w http.ResponseWriter, r *http.Request, v interface{}) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBackupBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid request body")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("invalid request body")
	}
	return nil
}

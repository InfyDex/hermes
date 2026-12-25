package api

import (
	"errors"
	"log"
	"net/http"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/fleet"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// PeerIdentifier resolves a bearer token to the one peer that holds it.
type PeerIdentifier interface {
	PeerByToken(token string) (*models.Peer, error)
}

// FleetReceiveRepo serves POST /api/fleet/backup/repo: a paired peer
// asks for its receive repository. The peer is identified by its pair key
// alone, so it can only ever get its own. Mount it behind
// auth.PeerHeartbeatMiddleware.
func FleetReceiveRepo(peers PeerIdentifier, provisioner *backup.Provisioner) http.Handler {
	return receiveHandler(peers, func(w http.ResponseWriter, r *http.Request, peer models.Peer) {
		var req struct {
			NodeID string `json:"node_id"`
			// RepoPassword opts in to sharing the restic password so
			// this node can prune and check the repository.
			RepoPassword *string `json:"repo_password"`
		}
		if err := decodeFleetBody(w, r, &req); err != nil {
			jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.NodeID != "" && req.NodeID != peer.NodeID {
			jsonError(w, "node_id mismatch", http.StatusForbidden)
			return
		}
		grant, err := provisioner.Provision(peer, req.RepoPassword)
		if err != nil {
			receiveError(w, peer, err)
			return
		}
		jsonResponse(w, grant, http.StatusOK)
	})
}

// FleetReceiveStatus serves GET /api/fleet/backup/status: a paired peer
// asks about its own receive repository. Identification and mounting are
// as for FleetReceiveRepo.
func FleetReceiveStatus(peers PeerIdentifier, provisioner *backup.Provisioner) http.Handler {
	return receiveHandler(peers, func(w http.ResponseWriter, _ *http.Request, peer models.Peer) {
		status, err := provisioner.Status(peer)
		if err != nil {
			receiveError(w, peer, err)
			return
		}
		jsonResponse(w, status, http.StatusOK)
	})
}

// receiveHandler calls serve with the peer that holds the bearer pair key.
func receiveHandler(peers PeerIdentifier, serve func(http.ResponseWriter, *http.Request, models.Peer)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		peer, err := peers.PeerByToken(auth.BearerToken(r.Header.Get("Authorization")))
		if errors.Is(err, fleet.ErrPeerNotSecured) {
			jsonError(w, err.Error(), http.StatusPreconditionFailed)
			return
		}
		if err != nil {
			log.Printf("Warning: fleet backup: identify peer: %v", err)
			jsonError(w, "internal error", http.StatusInternalServerError)
			return
		}
		if peer == nil {
			jsonError(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		serve(w, r, *peer)
	})
}

func receiveError(w http.ResponseWriter, peer models.Peer, err error) {
	switch {
	case errors.Is(err, backup.ErrReceiveOff):
		jsonError(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, backup.ErrPeerSecretChanged):
		jsonError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, backup.ErrBadRepoPassword):
		jsonError(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, backup.ErrReceiveUnavailable):
		jsonError(w, err.Error(), http.StatusServiceUnavailable)
	default:
		log.Printf("Warning: fleet backup for peer %d: %v", peer.ID, err)
		jsonError(w, "internal error", http.StatusInternalServerError)
	}
}

package api

import (
	"context"
	"errors"
	"log"
	"net/http"

	"github.com/hermes-scheduler/hermes/internal/fleet"
)

// PairKeyHandler acts on pair-key requests from peers.
type PairKeyHandler interface {
	HandlePairKeyOffer(ctx context.Context, offer fleet.PairKeyOffer) error
	HandlePairKeyConfirm(req fleet.PairKeyConfirm) error
}

// FleetPairKeyOffer serves POST /api/fleet/pairkey: a peer offers a pair
// key. Mount it behind auth.PeerAuthMiddleware with this node's secret.
func FleetPairKeyOffer(pairs PairKeyHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var offer fleet.PairKeyOffer
		if err := decodeFleetBody(w, r, &offer); err != nil {
			jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
		pairKeyReply(w, pairs.HandlePairKeyOffer(r.Context(), offer))
	})
}

// FleetPairKeyConfirm serves POST /api/fleet/pairkey/confirm: a peer asks
// whether this node made an offer. Mount it as FleetPairKeyOffer.
func FleetPairKeyConfirm(pairs PairKeyHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req fleet.PairKeyConfirm
		if err := decodeFleetBody(w, r, &req); err != nil {
			jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
		pairKeyReply(w, pairs.HandlePairKeyConfirm(req))
	})
}

// pairKeyReply answers with the statuses fleet.Manager.SecurePeer expects.
// 404 is never used: it tells the caller this node has no pair-key support.
func pairKeyReply(w http.ResponseWriter, err error) {
	var status int
	switch {
	case err == nil:
		w.WriteHeader(http.StatusOK)
		return
	case errors.Is(err, fleet.ErrPairInvalidKey):
		status = http.StatusBadRequest
	case errors.Is(err, fleet.ErrPairUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, fleet.ErrPairBusy):
		status = http.StatusConflict
	case errors.Is(err, fleet.ErrPairUnknownPeer), errors.Is(err, fleet.ErrPairNotConfirmed):
		status = http.StatusForbidden
	default:
		log.Printf("Warning: fleet pair key: %v", err)
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	jsonError(w, err.Error(), status)
}

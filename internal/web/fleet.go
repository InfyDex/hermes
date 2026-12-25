package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// fleetPeer is one peer's row. It deliberately carries no secret.
type fleetPeer struct {
	ID      int64
	Name    string
	NodeID  string
	Address string
	Status  models.PeerStatus
	// Secured is true once the pair has its own key.
	Secured bool
}

// fleetSecurePeer gives the pair its own key, or replaces the one it has.
func (w *Web) fleetSecurePeer(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	session, ok := auth.SessionFromContext(r.Context())
	if !ok || !auth.ValidateCSRF(session, r.FormValue("csrf_token")) {
		http.Error(wr, "invalid csrf token", http.StatusForbidden)
		return
	}
	id, err := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	if err := w.fleet.SecurePeer(r.Context(), id); err != nil {
		http.Redirect(wr, r, "/fleet?error="+url.QueryEscape("Securing failed: "+err.Error()), http.StatusSeeOther)
		return
	}
	notice := "Peer secured. On whichever node backs up to the other, edit the Fleet peer destination, re-enter the repository password, then save, or its backups will fail to authenticate."
	http.Redirect(wr, r, "/fleet?notice="+url.QueryEscape(notice), http.StatusSeeOther)
}

func (w *Web) fleetPage(wr http.ResponseWriter, r *http.Request) {
	settings, err := w.fleet.LocalSettings()
	if err != nil || settings == nil {
		http.Error(wr, "fleet not initialized", http.StatusInternalServerError)
		return
	}
	stored, _ := w.db.ListPeers()
	peers := make([]fleetPeer, 0, len(stored))
	for _, p := range stored {
		peers = append(peers, fleetPeer{ID: p.ID, Name: p.Name, NodeID: p.NodeID,
			Address: p.Address, Status: p.Status, Secured: p.PairKey != ""})
	}
	w.renderPage(wr, r, "fleet", map[string]interface{}{
		"Title":       "Fleet Settings",
		"Node":        settings,
		"LocalAddr":   w.fleet.LocalAddress(),
		"Peers":       peers,
		"DomainURL":   w.serverCfg.DomainURL,
		"FleetError":  r.URL.Query().Get("error"),
		"FleetNotice": r.URL.Query().Get("notice"),
	})
}

func (w *Web) fleetUpdateLocal(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	session, ok := auth.SessionFromContext(r.Context())
	if !ok || !auth.ValidateCSRF(session, r.FormValue("csrf_token")) {
		http.Error(wr, "invalid csrf token", http.StatusForbidden)
		return
	}
	_, err := w.fleet.UpdateLocal(r.FormValue("name"), r.FormValue("regenerate_secret") == "on")
	if err != nil {
		http.Redirect(wr, r, "/fleet?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(wr, r, "/fleet?notice=Node+settings+updated", http.StatusSeeOther)
}

func (w *Web) fleetAddPeer(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	session, ok := auth.SessionFromContext(r.Context())
	if !ok || !auth.ValidateCSRF(session, r.FormValue("csrf_token")) {
		http.Error(wr, "invalid csrf token", http.StatusForbidden)
		return
	}
	_, err := w.fleet.AddPeer(r.FormValue("name"), r.FormValue("address"), r.FormValue("peer_secret"))
	if err != nil {
		http.Redirect(wr, r, "/?fleet_error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(wr, r, "/?fleet_notice=Peer+connected", http.StatusSeeOther)
}

func (w *Web) fleetDeletePeer(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	session, ok := auth.SessionFromContext(r.Context())
	if !ok || !auth.ValidateCSRF(session, r.FormValue("csrf_token")) {
		http.Error(wr, "invalid csrf token", http.StatusForbidden)
		return
	}
	id, err := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	if err := w.fleet.RemovePeer(id); err != nil {
		http.Redirect(wr, r, "/fleet?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(wr, r, "/fleet?notice=Peer+removed", http.StatusSeeOther)
}

func (w *Web) fleetStatusJSON(wr http.ResponseWriter, r *http.Request) {
	resp, err := w.fleet.ListPeersResponse()
	if err != nil {
		http.Error(wr, err.Error(), http.StatusInternalServerError)
		return
	}
	wr.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(wr).Encode(resp)
}

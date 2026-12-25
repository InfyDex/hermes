package web_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/fleet"
	"github.com/hermes-scheduler/hermes/internal/models"
)

func addFleetPeer(t *testing.T, upsert func(*models.Peer) error, address string) *models.Peer {
	t.Helper()
	p := &models.Peer{NodeID: "other", Name: "other", Address: address,
		PeerSecret: "other-node-secret", Status: models.PeerStatusOnline}
	if err := upsert(p); err != nil {
		t.Fatal(err)
	}
	return p
}

// fleetSession renders the fleet page and returns it with a function that
// posts a form in the same session.
func fleetSession(t *testing.T, router http.Handler, getReq *http.Request) (string, func(target, csrf string) *httptest.ResponseRecorder) {
	t.Helper()
	page := httptest.NewRecorder()
	router.ServeHTTP(page, getReq)
	if page.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", page.Code, page.Body.String())
	}
	return page.Body.String(), func(target, csrf string) *httptest.ResponseRecorder {
		form := url.Values{"csrf_token": {csrf}}
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, c := range getReq.Cookies() {
			req.AddCookie(c)
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr
	}
}

func redirectQuery(t *testing.T, rr *httptest.ResponseRecorder, key string) string {
	t.Helper()
	loc, err := url.Parse(rr.Header().Get("Location"))
	if err != nil || rr.Code != http.StatusSeeOther {
		t.Fatalf("status=%d err=%v", rr.Code, err)
	}
	return loc.Query().Get(key)
}

func TestFleetPageSecureState(t *testing.T) {
	var offered fleet.PairKeyOffer
	peerSrv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&offered)
	}))
	defer peerSrv.Close()

	router, store, deps := newTestWeb(t)
	peer := addFleetPeer(t, deps.DB.UpsertPeer, peerSrv.URL)
	action := "/fleet/peers/" + strconv.FormatInt(peer.ID, 10) + "/secure"

	body, post := fleetSession(t, router, authenticatedRequest(t, store, http.MethodGet, "/fleet", ""))
	for _, want := range []string{">legacy<", ">Secure<", action, "<strong>both</strong> nodes"} {
		if !strings.Contains(body, want) {
			t.Fatalf("legacy page lacks %q: %s", want, body)
		}
	}

	rr := post(action, extractCSRFFromBody(t, body))
	if notice := redirectQuery(t, rr, "notice"); !strings.Contains(notice, "re-enter the repository password") {
		t.Fatalf("notice=%q", notice)
	}

	location := rr.Header().Get("Location")
	body, _ = fleetSession(t, router, authenticatedRequest(t, store, http.MethodGet, location, ""))
	for _, want := range []string{">secured<", ">Re-secure<", "Peer secured.", "re-enter the repository password"} {
		if !strings.Contains(body, want) {
			t.Fatalf("secured page lacks %q: %s", want, body)
		}
	}
	if offered.Key == "" || strings.Contains(body, offered.Key) || strings.Contains(location, offered.Key) {
		t.Fatal("pair key missing from the offer or shown to the admin")
	}
}

func TestFleetSecurePeerRejected(t *testing.T) {
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()

	for name, tc := range map[string]struct{ address, want string }{
		"old peer":    {old.URL, "upgrade it"},
		"unreachable": {gone.URL, "is unreachable"},
	} {
		t.Run(name, func(t *testing.T) {
			router, store, deps := newTestWeb(t)
			peer := addFleetPeer(t, deps.DB.UpsertPeer, tc.address)
			action := "/fleet/peers/" + strconv.FormatInt(peer.ID, 10) + "/secure"
			body, post := fleetSession(t, router, authenticatedRequest(t, store, http.MethodGet, "/fleet", ""))
			csrf := extractCSRFFromBody(t, body)

			if rr := post(action, "wrong"); rr.Code != http.StatusForbidden {
				t.Fatalf("bad csrf status=%d", rr.Code)
			}
			if got, err := deps.DB.GetPeer(peer.ID); err != nil || got.PairKeyPending != "" {
				t.Fatalf("bad csrf started securing: %v", err)
			}
			if rr := post("/fleet/peers/x/secure", csrf); rr.Code != http.StatusBadRequest {
				t.Fatalf("bad id status=%d", rr.Code)
			}

			if msg := redirectQuery(t, post(action, csrf), "error"); !strings.Contains(msg, tc.want) {
				t.Fatalf("error=%q want %q", msg, tc.want)
			}
			if got, err := deps.DB.GetPeer(peer.ID); err != nil || got.PairKey != "" {
				t.Fatalf("peer secured despite failure: %v", err)
			}
		})
	}
}

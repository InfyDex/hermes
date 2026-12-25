package backup_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func TestProvision(t *testing.T) {
	db := testutil.TestDB(t)
	sealer, err := backup.NewSealer(strings.Repeat("k", 32))
	if err != nil {
		t.Fatal(err)
	}
	peer := models.Peer{NodeID: "a", Name: "a", Address: "http://a.test", PeerSecret: "s1", PairKey: "k1"}
	if err := db.UpsertPeer(&peer); err != nil {
		t.Fatal(err)
	}
	p := &backup.Provisioner{Store: db, Sealer: sealer, BaseURL: "http://r.test:8000"}
	if _, err := p.Provision(peer, nil); !errors.Is(err, backup.ErrReceiveOff) {
		t.Fatalf("off: %v", err)
	}
	if err := db.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 1025)
	if _, err := p.Provision(peer, &long); !errors.Is(err, backup.ErrBadRepoPassword) {
		t.Fatalf("long password: %v", err)
	}
	pw, empty := "repo-pw", ""
	first, err := p.Provision(peer, &pw)
	if err != nil {
		t.Fatal(err)
	}
	again, err := p.Provision(peer, &empty)
	if err != nil || *again != *first {
		t.Fatalf("not idempotent: %v", err)
	}
	peer.PairKey = ""
	if _, err := p.Provision(peer, nil); !errors.Is(err, backup.ErrPeerSecretChanged) {
		t.Fatalf("not secured: %v", err)
	}
	// A key that cannot open the stored password is an error, not a new
	// password.
	peer.PairKey = "k1"
	if p.Sealer, err = backup.NewSealer(strings.Repeat("z", 32)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Provision(peer, nil); err == nil {
		t.Fatal("wrong key accepted")
	}
	p.Sealer = nil
	if _, err := p.Provision(peer, nil); !errors.Is(err, backup.ErrReceiveUnavailable) {
		t.Fatalf("no key: %v", err)
	}
}

func TestReceiveBaseURL(t *testing.T) {
	for name, tc := range map[string]struct {
		public, domain, listen string
		tls                    bool
		want                   string
	}{
		"public wins":  {"https://b.test/r/", "http://a.test", ":8000", false, "https://b.test/r"},
		"derived":      {"", "https://a.test:443/x", ":8000", false, "http://a.test:8000"},
		"derived tls":  {"", "http://a.test", "0.0.0.0:9000", true, "https://a.test:9000"},
		"ipv6":         {"", "http://[::1]:4376", ":8000", false, "http://[::1]:8000"},
		"no domain":    {"", "", ":8000", false, ""},
		"no port":      {"", "http://a.test", "nonsense", false, ""},
		"port unknown": {"", "http://a.test", ":0", false, ""},
	} {
		if got := backup.ReceiveBaseURL(tc.public, tc.domain, tc.listen, tc.tls); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

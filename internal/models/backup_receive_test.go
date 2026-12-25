package models_test

import (
	"errors"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func TestReceiveRepoValidate(t *testing.T) {
	valid := models.ReceiveRepo{
		PeerID: 1, Username: "alpha", RepoName: "main",
		SealedRestPassword: "v1:x", SealedRepoPassword: "v1:y",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid repo: %v", err)
	}
	if got := valid.RepoPath(); got != "alpha/main" {
		t.Fatalf("RepoPath = %q", got)
	}
	for name, mutate := range map[string]func(*models.ReceiveRepo){
		"peer":      func(r *models.ReceiveRepo) { r.PeerID = 0 },
		"user":      func(r *models.ReceiveRepo) { r.Username = "../x" },
		"repo":      func(r *models.ReceiveRepo) { r.RepoName = "a/b" },
		"quota":     func(r *models.ReceiveRepo) { r.QuotaBytes = -1 },
		"rest pw":   func(r *models.ReceiveRepo) { r.SealedRestPassword = "plain" },
		"repo pw":   func(r *models.ReceiveRepo) { r.SealedRepoPassword = "plain" },
		"retention": func(r *models.ReceiveRepo) { r.Retention.KeepYearly = -1 },
	} {
		r := valid
		mutate(&r)
		if err := r.Validate(); !errors.Is(err, models.ErrInvalidReceiveRepo) {
			t.Errorf("%s: err = %v, want invalid", name, err)
		}
	}
}

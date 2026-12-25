package models

import (
	"database/sql"
	"time"
)

type JobStatus string

const (
	JobStatusEnabled  JobStatus = "enabled"
	JobStatusDisabled JobStatus = "disabled"
)

type RunnerType string

const (
	RunnerTypeShell  RunnerType = "shell"
	RunnerTypeDocker RunnerType = "docker"
)

type Job struct {
	ID              int64      `json:"id"`
	PredefinedJobID string     `json:"predefined_job_id"`
	Name            string     `json:"name"`
	Description     string     `json:"description"`
	CronExpr        string     `json:"cron_expr"`
	RunnerType      RunnerType `json:"runner_type"`
	Command         string     `json:"command"`
	WorkingDir      string     `json:"working_dir"`
	EnvVars         string     `json:"env_vars"`
	Timeout         int        `json:"timeout"`
	AllowParallel   bool       `json:"allow_parallel"`
	Status          JobStatus  `json:"status"`

	// Notification settings
	NotifyOnStart   bool `json:"notify_on_start"`
	NotifyOnSuccess bool `json:"notify_on_success"`
	NotifyOnFailure bool `json:"notify_on_failure"`
	NotifyOnCancel  bool `json:"notify_on_cancel"`
	NotifyWeb       bool `json:"notify_web"`
	NotifyDiscord   bool `json:"notify_discord"`
	NotifyEmail     bool `json:"notify_email"`

	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
	LastRunStatus *string    `json:"last_run_status,omitempty"`
	NextRunAt     *time.Time `json:"next_run_at,omitempty"`
}

type ExecutionStatus string

const (
	ExecStatusRunning  ExecutionStatus = "running"
	ExecStatusSuccess  ExecutionStatus = "success"
	ExecStatusFailed   ExecutionStatus = "failed"
	ExecStatusCanceled ExecutionStatus = "canceled"
	ExecStatusSkipped  ExecutionStatus = "skipped"
)

type Execution struct {
	ID        int64           `json:"id"`
	JobID     int64           `json:"job_id"`
	JobName   string          `json:"job_name,omitempty"`
	StartTime time.Time       `json:"start_time"`
	EndTime   sql.NullTime    `json:"end_time"`
	ExitCode  sql.NullInt64   `json:"exit_code"`
	Status    ExecutionStatus `json:"status"`
	LogPath   string          `json:"log_path"`
	Trigger   string          `json:"trigger"`
}

type Notification struct {
	ID        int64     `json:"id"`
	JobID     int64     `json:"job_id"`
	JobName   string    `json:"job_name"`
	Level     string    `json:"level"` // "info", "success", "error", "warning"
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
	IsRead    bool      `json:"is_read"`
}

type PeerStatus string

const (
	PeerStatusOnline  PeerStatus = "online"
	PeerStatusOffline PeerStatus = "offline"
	PeerStatusUnknown PeerStatus = "unknown"
)

type Peer struct {
	ID         int64      `json:"id"`
	NodeID     string     `json:"node_id"`
	Name       string     `json:"name"`
	Address    string     `json:"address"`
	PeerSecret string     `json:"peer_secret,omitempty"`
	Status     PeerStatus `json:"status"`
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	// PairKey is the secret shared with this peer alone; PairKeyPending
	// is one offered to it and not yet confirmed. Neither is serialized.
	PairKey        string `json:"-"`
	PairKeyPending string `json:"-"`
}

type NodeSettings struct {
	NodeID     string    `json:"node_id"`
	Name       string    `json:"name"`
	PeerSecret string    `json:"peer_secret"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type FleetNodeInfo struct {
	NodeID  string `json:"node_id"`
	Name    string `json:"name"`
	Address string `json:"address"`
}

type FleetPeerPayload struct {
	NodeID     string `json:"node_id"`
	Name       string `json:"name"`
	Address    string `json:"address"`
	PeerSecret string `json:"peer_secret,omitempty"`
}

type FleetPeersResponse struct {
	Local  FleetNodeInfo `json:"local"`
	Peers  []Peer        `json:"peers"`
	Domain string        `json:"domain_url,omitempty"`
}

// BackupDestination is a configured backup target. The sealed fields
// hold SealedPassword/SealedAccessKey/SealedSecretKey ciphertexts
// produced by internal/backup; they are never marshalled to JSON.
type BackupDestination struct {
	ID              int64  `json:"id"`
	Name            string `json:"name"`
	Type            string `json:"type"` // "local", "s3" or "fleet"
	Location        string `json:"location"`
	SealedPassword  string `json:"-"`
	SealedAccessKey string `json:"-"`
	SealedSecretKey string `json:"-"`
	Region          string `json:"region"`
	// PeerID is the Fleet peer holding a "fleet" destination; its
	// rest-server user and password are stored as the access and secret
	// key. SharePassword says the repository password was shared with
	// that peer so it can prune and check the repository.
	PeerID          int64      `json:"peer_id,omitempty"`
	SharePassword   bool       `json:"share_password,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	LastTestAt      *time.Time `json:"last_test_at,omitempty"`
	LastTestOK      bool       `json:"last_test_ok"`
	LastTestMessage string     `json:"last_test_message"`
	// Prune says the sender may run "restic forget --prune" against
	// this destination's repository. It defaults to true; a repository
	// that must not be pruned from the sender — an append-only one,
	// such as a Fleet peer repository (phase 4) — is stored with it
	// false, and a run then only marks snapshots as forgotten, leaving
	// the space they held to whoever is allowed to prune.
	Prune bool `json:"prune"`
}

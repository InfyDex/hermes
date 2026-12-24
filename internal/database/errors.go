package database

import "errors"

var (
	// ErrDestinationNotFound marks an operation on a backup
	// destination id that does not exist.
	ErrDestinationNotFound = errors.New("database: backup destination not found")

	// ErrDestinationInUse marks a backup destination that backup
	// plans still reference; it cannot be deleted until those plans
	// are removed or repointed.
	ErrDestinationInUse = errors.New("database: backup destination in use")

	// ErrPlanNotFound marks an operation on a backup plan id that
	// does not exist.
	ErrPlanNotFound = errors.New("database: backup plan not found")

	// ErrDuplicateName marks a backup plan or destination name that
	// collides with an existing row (UNIQUE constraint).
	ErrDuplicateName = errors.New("database: name already exists")

	// ErrPeerNotFound marks a reference to a peer id that does not
	// exist.
	ErrPeerNotFound = errors.New("database: peer not found")

	// ErrReceiveRepoNotFound marks an operation on a receive
	// repository that does not exist.
	ErrReceiveRepoNotFound = errors.New("database: receive repository not found")
)

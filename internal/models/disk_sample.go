package models

import "time"

// DiskSample is the usage of a filesystem at one moment, in bytes.
type DiskSample struct {
	Path    string
	TakenAt time.Time
	Used    uint64
	Avail   uint64
}

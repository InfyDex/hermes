package backup

import (
	"context"
	"fmt"
	"strings"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// quotaRefusal is how restic reports the answer of a rest-server whose
// repository has no room left.
const quotaRefusal = "507 Insufficient Storage"

// quotaError replaces restic's text with a readable message and keeps
// the original as its cause.
type quotaError struct {
	message string
	cause   error
}

func (e *quotaError) Error() string { return e.message }
func (e *quotaError) Unwrap() error { return e.cause }

// explainQuota turns a failed backup to a Fleet peer into a quotaError
// if the peer refused it for lack of room. A 507 from any other
// destination is not a quota of ours and is left alone. The figures are
// added when the peer can still be asked for them.
func (s *Service) explainQuota(ctx context.Context, d *models.BackupDestination, runErr error) error {
	if d.Type != DestinationTypeFleet || runErr == nil ||
		!strings.HasPrefix(runErr.Error(), "restic backup: ") || !strings.Contains(runErr.Error(), quotaRefusal) {
		return runErr
	}
	message := models.ReceiverQuotaExceeded
	status, err := s.ReceiveStatus(ctx, d.ID)
	if err == nil && status.Provisioned && status.QuotaBytes > 0 && status.UsedBytes >= 0 {
		message += fmt.Sprintf(" (used %s of %s)", FormatBytes(status.UsedBytes), FormatBytes(status.QuotaBytes))
	}
	return &quotaError{message: message, cause: runErr}
}

// FormatBytes formats a size with binary units.
func FormatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
